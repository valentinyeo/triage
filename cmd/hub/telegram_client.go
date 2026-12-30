package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/telegram/message/styling"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type telegramDialogScan struct {
	rows   []map[string]any
	seen   map[string]bool
	folder int
	req    tg.MessagesGetDialogsRequest
}

type telegramReadCache struct {
	state     telegramReadState
	at        time.Time
	membersAt time.Time
}

type telegramChatRefresh struct {
	done chan struct{}
	rows []map[string]any
	err  error
}

type gotdTelegramClient struct {
	client       *telegram.Client
	manager      *updates.Manager
	appID        int
	appHash      string
	mu           sync.Mutex
	readMu       sync.Mutex
	readStates   map[string]telegramReadCache
	chatsMu      sync.Mutex
	chatsFlight  *telegramChatRefresh
	chatsRetryAt time.Time
	chatsScan    *telegramDialogScan
	passwordMu   sync.Mutex
	link         telegramLink
	linkErr      error
	expires      time.Time
	changed      chan struct{}
	passwordOK   chan struct{}
	loginToken   chan struct{}
	self         int64
	peers        map[string]tg.InputPeerClass
	names        map[string]string
	emit         func(telegramEvent)
}

var _ telegramClient = (*gotdTelegramClient)(nil)

func newTelegramProvider(sessionPath, appPath string, events *eventHub) (*telegramProvider, error) {
	f, err := os.Open(appPath)
	if err != nil {
		return nil, errors.New("Telegram app file unavailable")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, errors.New("Telegram app file must be a regular file with mode 0600")
	}
	data, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil || len(data) > 1024 {
		return nil, errors.New("invalid Telegram app file")
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "api_id=") || !strings.HasPrefix(lines[1], "api_hash=") {
		return nil, errors.New("invalid Telegram app file")
	}
	appID, err := strconv.ParseInt(strings.TrimPrefix(lines[0], "api_id="), 10, 32)
	appHash := strings.TrimPrefix(lines[1], "api_hash=")
	hash, hashErr := hex.DecodeString(appHash)
	if err != nil || appID <= 0 || hashErr != nil || len(hash) != 16 {
		return nil, errors.New("invalid Telegram app file")
	}
	if sessionPath == "" || os.MkdirAll(filepath.Dir(sessionPath), 0700) != nil {
		return nil, errors.New("Telegram session unavailable")
	}
	if info, err := os.Lstat(sessionPath); err == nil {
		if !info.Mode().IsRegular() || os.Chmod(sessionPath, 0600) != nil {
			return nil, errors.New("Telegram session must be a private regular file")
		}
	} else if !os.IsNotExist(err) {
		return nil, errors.New("Telegram session unavailable")
	}
	pagesPath := sessionPath + ".link-pages.json"
	var pages []telegramLinkPage
	if data, readErr := os.ReadFile(pagesPath); readErr == nil {
		if json.Unmarshal(data, &pages) != nil {
			pages = nil
		}
	}
	c := &gotdTelegramClient{
		appID: int(appID), appHash: appHash, changed: make(chan struct{}),
		passwordOK: make(chan struct{}, 1), loginToken: make(chan struct{}, 1),
		peers: map[string]tg.InputPeerClass{}, names: map[string]string{},
	}
	dispatcher := tg.NewUpdateDispatcher()
	c.receive(dispatcher)
	c.manager = updates.New(updates.Config{
		Handler:          dispatcher,
		OnTooLong:        func() { c.event(telegramEvent{Kind: "reset"}) },
		OnChannelTooLong: func(id int64) { c.event(telegramEvent{Chat: telegramChat("channel", id), Kind: "reset"}) },
	})
	c.client = telegram.NewClient(c.appID, appHash, telegram.Options{
		SessionStorage: &session.FileStorage{Path: sessionPath},
		UpdateHandler:  c.manager,
		OnDead:         func(error) { c.event(telegramEvent{Kind: "reset"}) },
	})
	t := &telegramProvider{client: c, events: events, linkPages: pages, linkPagesPath: pagesPath}
	t.pruneLinkPages()
	return t, nil
}

func telegramRPCError(err error) error {
	if err == nil {
		return nil
	}
	if wait, ok := tgerr.AsFloodWait(err); ok {
		return &telegramFailure{retry: max(1, int((wait+time.Second-1)/time.Second))}
	}
	return errTelegramUnavailable
}

func (c *gotdTelegramClient) setLink(link telegramLink, expires time.Time) {
	c.mu.Lock()
	c.link, c.expires = link, expires
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

func (c *gotdTelegramClient) Link(ctx context.Context) (telegramLink, error) {
	for {
		c.mu.Lock()
		link, expires, changed, err := c.link, c.expires, c.changed, c.linkErr
		c.mu.Unlock()
		if err != nil {
			return telegramLink{}, err
		}
		if link.Status == "linked" || link.Status == "password" || (link.Status == "unlinked" && time.Until(expires) > time.Second) {
			return link, nil
		}
		select {
		case <-ctx.Done():
			return telegramLink{}, errTelegramUnavailable
		case <-changed:
		}
	}
}

func (c *gotdTelegramClient) Password(ctx context.Context, password string) error {
	c.passwordMu.Lock()
	defer c.passwordMu.Unlock()
	c.mu.Lock()
	status := c.link.Status
	c.mu.Unlock()
	if status != "password" {
		return errTelegramPassword
	}
	authorized, err := c.client.Auth().Password(ctx, password)
	if errors.Is(err, auth.ErrPasswordInvalid) || tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		return errTelegramPassword
	}
	if err != nil {
		return telegramRPCError(err)
	}
	self, ok := authorized.User.(*tg.User)
	if !ok {
		return errTelegramUnavailable
	}
	c.identity(self)
	c.setLink(telegramLink{Status: "linked"}, time.Time{})
	select {
	case c.passwordOK <- struct{}{}:
	default:
	}
	return nil
}

func (c *gotdTelegramClient) identity(self *tg.User) {
	c.mu.Lock()
	c.self = self.ID
	c.mu.Unlock()
	c.remember([]tg.UserClass{self}, nil)
}

func telegramRetry(ctx context.Context, f func() error) error {
	b := backoff.NewExponentialBackOff()
	b.MaxElapsedTime = 0
	return backoff.Retry(func() error {
		if err := ctx.Err(); err != nil {
			return backoff.Permanent(err)
		}
		err := f()
		if _, flood := tgerr.AsFloodWait(err); !flood {
			if rpc, ok := tgerr.As(err); ok && rpc.Code < 500 {
				return backoff.Permanent(err)
			}
		}
		_, err = tgerr.FloodWait(ctx, err)
		return err
	}, backoff.WithContext(b, ctx))
}

func (c *gotdTelegramClient) authenticate(ctx context.Context) error {
	return telegramRetry(ctx, func() error { return c.authenticateOnce(ctx) })
}

func (c *gotdTelegramClient) authenticateOnce(ctx context.Context) error {
	status, err := c.client.Auth().Status(ctx)
	if err != nil {
		return err
	}
	if status.Authorized {
		c.identity(status.User)
		c.setLink(telegramLink{Status: "linked"}, time.Time{})
		return nil
	}
	q := qrlogin.NewQR(c.client.API(), c.appID, c.appHash, qrlogin.Options{Migrate: c.client.MigrateTo})
	for {
		token, err := q.Export(ctx)
		var migration *qrlogin.MigrationNeededError
		if (err == nil && token.Empty()) || errors.As(err, &migration) {
			_, err = q.Import(ctx)
		} else if err == nil {
			c.setLink(telegramLink{Status: "unlinked", URI: token.URL()}, token.Expires())
			timer := time.NewTimer(max(time.Millisecond, time.Until(token.Expires())-5*time.Second))
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
				continue
			case <-c.loginToken:
				timer.Stop()
				_, err = q.Import(ctx)
			}
		}
		if tgerr.Is(err, "SESSION_PASSWORD_NEEDED") || errors.Is(err, auth.ErrPasswordAuthNeeded) {
			c.setLink(telegramLink{Status: "password"}, time.Time{})
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-c.passwordOK:
				return nil
			}
		}
		if err != nil {
			return err
		}
		self, err := c.client.Self(ctx)
		if err != nil {
			return err
		}
		c.identity(self)
		c.setLink(telegramLink{Status: "linked"}, time.Time{})
		return nil
	}
}

func (c *gotdTelegramClient) Run(ctx context.Context, emit func(telegramEvent)) error {
	c.mu.Lock()
	c.emit = emit
	c.mu.Unlock()
	err := c.client.Run(ctx, func(ctx context.Context) error {
		if err := c.authenticate(ctx); err != nil {
			return err
		}
		c.mu.Lock()
		self := c.self
		c.mu.Unlock()
		return telegramRetry(ctx, func() error {
			c.event(telegramEvent{Kind: "reset"})
			defer c.manager.Reset()
			return c.manager.Run(ctx, c.client.API(), self, updates.AuthOptions{})
		})
	})
	c.mu.Lock()
	c.link, c.expires, c.linkErr = telegramLink{}, time.Time{}, telegramRPCError(err)
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
	return err
}

func (c *gotdTelegramClient) remember(users []tg.UserClass, chats []tg.ChatClass) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, raw := range users {
		u, ok := raw.(*tg.User)
		if !ok {
			continue
		}
		id := telegramChat("user", u.ID)
		if u.Self {
			c.peers[id] = &tg.InputPeerSelf{}
		} else if !u.Min {
			c.peers[id] = &tg.InputPeerUser{UserID: u.ID, AccessHash: u.AccessHash}
		}
		c.names[id] = strings.TrimSpace(u.FirstName + " " + u.LastName)
	}
	for _, raw := range chats {
		switch chat := raw.(type) {
		case *tg.Chat:
			id := telegramChat("chat", chat.ID)
			c.peers[id], c.names[id] = &tg.InputPeerChat{ChatID: chat.ID}, chat.Title
		case *tg.Channel:
			id := telegramChat("channel", chat.ID)
			if !chat.Min {
				c.peers[id] = &tg.InputPeerChannel{ChannelID: chat.ID, AccessHash: chat.AccessHash}
			}
			c.names[id] = chat.Title
		}
	}
}

func (c *gotdTelegramClient) peer(ctx context.Context, chat string) (tg.InputPeerClass, error) {
	c.mu.Lock()
	linked, peer := c.link.Status == "linked", c.peers[chat]
	c.mu.Unlock()
	if !linked {
		return nil, errTelegramUnavailable
	}
	if peer == nil {
		if _, err := c.Chats(ctx); err != nil {
			return nil, err
		}
		c.mu.Lock()
		peer = c.peers[chat]
		c.mu.Unlock()
	}
	if peer == nil {
		return nil, errTelegramUnavailable
	}
	return peer, nil
}

func telegramPeer(peer tg.PeerClass) string {
	switch p := peer.(type) {
	case *tg.PeerUser:
		return telegramChat("user", p.UserID)
	case *tg.PeerChat:
		return telegramChat("chat", p.ChatID)
	case *tg.PeerChannel:
		return telegramChat("channel", p.ChannelID)
	default:
		return ""
	}
}

func telegramTime(date int) string { return time.Unix(int64(date), 0).UTC().Format(time.RFC3339Nano) }

func (c *gotdTelegramClient) Chats(ctx context.Context) ([]map[string]any, error) {
	c.chatsMu.Lock()
	if err := ctx.Err(); err != nil {
		c.chatsMu.Unlock()
		return nil, err
	}
	if flight := c.chatsFlight; flight != nil {
		c.chatsMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-flight.done:
			return flight.rows, flight.err
		}
	}
	flight := &telegramChatRefresh{done: make(chan struct{})}
	c.chatsFlight = flight
	c.chatsMu.Unlock()
	flight.rows, flight.err = c.scanChats(ctx)
	c.chatsMu.Lock()
	c.chatsFlight = nil
	close(flight.done)
	c.chatsMu.Unlock()
	return flight.rows, flight.err
}

func (c *gotdTelegramClient) scanChats(ctx context.Context) ([]map[string]any, error) {
	c.mu.Lock()
	linked, self := c.link.Status == "linked", c.self
	c.mu.Unlock()
	if !linked {
		return nil, errTelegramUnavailable
	}
	if time.Now().Before(c.chatsRetryAt) {
		return c.chatsScan.rows, &telegramFailure{retry: max(1, int((time.Until(c.chatsRetryAt)+time.Second-1)/time.Second))}
	}
	if c.chatsScan == nil {
		c.chatsScan = &telegramDialogScan{rows: make([]map[string]any, 0), seen: map[string]bool{}}
		c.chatsScan.req = tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: 100}
		c.chatsScan.req.SetFolderID(0)
	}
	scan := c.chatsScan
	req := &scan.req
	for scan.folder < 2 {
		result, err := c.client.API().MessagesGetDialogs(ctx, req)
		if err != nil {
			var flood *telegramFailure
			if errors.As(telegramRPCError(err), &flood) {
				c.chatsRetryAt = time.Now().Add(time.Duration(flood.retry) * time.Second)
			}
			return scan.rows, fmt.Errorf("%w: %w", telegramRPCError(err), err)
		}
		page, ok := result.AsModified()
		if !ok {
			return scan.rows, errTelegramUnavailable
		}
		c.remember(page.GetUsers(), page.GetChats())
		members := map[string]int{}
		for _, raw := range page.GetChats() {
			if basic, ok := raw.(*tg.Chat); ok {
				members[telegramChat("chat", basic.ID)] = basic.ParticipantsCount
			}
		}
		dates := map[string]map[int]int{}
		for _, raw := range page.GetMessages() {
			var peer tg.PeerClass
			var id, date int
			switch m := raw.(type) {
			case *tg.Message:
				peer, id, date = m.PeerID, m.ID, m.Date
			case *tg.MessageService:
				peer, id, date = m.PeerID, m.ID, m.Date
			}
			chat := telegramPeer(peer)
			if dates[chat] == nil {
				dates[chat] = map[int]int{}
			}
			dates[chat][id] = date
		}
		var last *tg.Dialog
		for _, raw := range page.GetDialogs() {
			d, ok := raw.(*tg.Dialog)
			if !ok {
				continue
			}
			last = d
			chat := telegramPeer(d.Peer)
			if chat == "" || scan.seen[chat] {
				continue
			}
			scan.seen[chat] = true
			c.mu.Lock()
			name := c.names[chat]
			c.mu.Unlock()
			saved := chat == telegramChat("user", self)
			if saved {
				name = "Saved Messages"
			} else if name == "" {
				name = chat
			}
			kind := "direct"
			if !strings.HasPrefix(chat, "telegram:user:") {
				kind = "group"
			}
			row := map[string]any{"provider": "telegram", "jid": chat, "name": name, "kind": kind, "last_message_ts": telegramTime(dates[chat][d.TopMessage]), "unread_count": d.UnreadCount, "unread": d.UnreadCount > 0 || d.UnreadMark, "archived": scan.folder == 1}
			if saved {
				row["saved"] = true
			}
			if ttl, ok := d.GetTTLPeriod(); ok && ttl > 0 {
				row["ttl_period"] = ttl
			}
			if kind == "group" {
				if n := members[chat]; n > 0 {
					row["member_count"] = n
				} else if n := c.cachedMembers(chat); n > 0 {
					row["member_count"] = n
				}
			}
			scan.rows = append(scan.rows, row)
		}
		if _, complete := result.(*tg.MessagesDialogs); complete || len(page.GetDialogs()) < req.Limit || last == nil {
			scan.folder++
			*req = tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: 100}
			req.SetFolderID(scan.folder)
			continue
		}
		chat := telegramPeer(last.Peer)
		c.mu.Lock()
		peer := c.peers[chat]
		c.mu.Unlock()
		date := dates[chat][last.TopMessage]
		if peer == nil || date == 0 || req.OffsetID == last.TopMessage && req.OffsetDate == date {
			return scan.rows, errTelegramUnavailable
		}
		req.OffsetID, req.OffsetDate, req.OffsetPeer, req.ExcludePinned = last.TopMessage, date, peer, true
	}
	c.chatsScan = nil
	return scan.rows, nil
}

func (c *gotdTelegramClient) cachedMembers(chat string) int {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	return c.readStates[chat].state.Members
}

func (c *gotdTelegramClient) fullMembers(ctx context.Context, kind string, id int64, peer tg.InputPeerClass) (int, error) {
	if kind == "chat" {
		full, err := c.client.API().MessagesGetFullChat(ctx, id)
		if err != nil {
			return 0, telegramRPCError(err)
		}
		if chat, ok := full.FullChat.(*tg.ChatFull); ok {
			if participants, ok := chat.Participants.(*tg.ChatParticipants); ok {
				return len(participants.Participants), nil
			}
		}
		return 0, errTelegramUnavailable
	}
	channel, ok := peer.(*tg.InputPeerChannel)
	if !ok {
		return 0, errTelegramUnavailable
	}
	full, err := c.client.API().ChannelsGetFullChannel(ctx, &tg.InputChannel{ChannelID: channel.ChannelID, AccessHash: channel.AccessHash})
	if err != nil {
		return 0, telegramRPCError(err)
	}
	if megagroup, ok := full.FullChat.(*tg.ChannelFull); ok {
		if count, ok := megagroup.GetParticipantsCount(); ok {
			return count, nil
		}
	}
	return 0, errTelegramUnavailable
}

func (c *gotdTelegramClient) ReadState(ctx context.Context, chat string) (telegramReadState, error) {
	peer, err := c.peer(ctx, chat)
	if err != nil {
		return telegramReadState{}, err
	}
	now := time.Now()
	c.readMu.Lock()
	cached := c.readStates[chat]
	c.readMu.Unlock()
	if cached.at.IsZero() || now.Sub(cached.at) >= 15*time.Second {
		dialogs, err := c.client.API().MessagesGetPeerDialogs(ctx, []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: peer}})
		if err != nil {
			if !cached.at.IsZero() {
				return cached.state, nil
			}
			return telegramReadState{}, telegramRPCError(err)
		}
		c.remember(dialogs.Users, dialogs.Chats)
		for _, raw := range dialogs.Dialogs {
			if dialog, ok := raw.(*tg.Dialog); ok {
				cached.state.ReadOutboxMaxID = dialog.ReadOutboxMaxID
			}
		}
		cached.at = now
	}
	if cached.membersAt.IsZero() || now.Sub(cached.membersAt) >= time.Hour {
		if kind, id, splitErr := splitTelegramChat(chat); splitErr == nil && kind != "user" {
			if count, countErr := c.fullMembers(ctx, kind, id, peer); countErr == nil {
				cached.state.Members, cached.membersAt = count, now
			}
		}
	}
	c.readMu.Lock()
	if c.readStates == nil {
		c.readStates = map[string]telegramReadCache{}
	}
	c.readStates[chat] = cached
	c.readMu.Unlock()
	return cached.state, nil
}

func (c *gotdTelegramClient) History(ctx context.Context, chat string, before telegramCursor, limit int) ([]map[string]any, error) {
	peer, err := c.peer(ctx, chat)
	if err != nil {
		return nil, err
	}
	rows := make([]map[string]any, 0)
	req := &tg.MessagesGetHistoryRequest{Peer: peer, OffsetID: before.ID, OffsetDate: before.Date}
	for len(rows) < limit {
		req.Limit = min(limit-len(rows), 100)
		result, err := c.client.API().MessagesGetHistory(ctx, req)
		if err != nil {
			return nil, telegramRPCError(err)
		}
		page, ok := result.AsModified()
		if !ok {
			return nil, errTelegramUnavailable
		}
		c.remember(page.GetUsers(), page.GetChats())
		messages := page.GetMessages()
		for _, raw := range messages {
			m, ok := raw.(*tg.Message)
			if !ok {
				continue
			}
			rows = append(rows, c.messageRows(chat, m)...)
		}
		if len(messages) < req.Limit || len(rows) >= limit {
			break
		}
		next := messages[len(messages)-1].GetID()
		if next <= 0 || req.OffsetID > 0 && next >= req.OffsetID {
			return nil, errTelegramUnavailable
		}
		req.OffsetID, req.OffsetDate = next, 0
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (c *gotdTelegramClient) messageRows(chat string, m *tg.Message) []map[string]any {
	sender := telegramPeer(m.FromID)
	c.mu.Lock()
	if sender == "" {
		if m.Out {
			sender = telegramChat("user", c.self)
		} else {
			sender = chat
		}
	}
	name, self := c.names[sender], c.self
	c.mu.Unlock()
	if name == "" {
		name = sender
	}
	id, ts := strconv.Itoa(m.ID), telegramTime(m.Date)
	row := map[string]any{"MsgID": id, "ChatJID": chat, "SenderJID": sender, "SenderName": name, "Text": m.Message, "DisplayText": m.Message, "Timestamp": ts, "FromMe": m.Out}
	if reply, ok := m.ReplyTo.(*tg.MessageReplyHeader); ok && reply.ReplyToMsgID > 0 {
		row["quoted_msg_id"] = strconv.Itoa(reply.ReplyToMsgID)
	}
	if ttl, ok := m.GetTTLPeriod(); ok && ttl > 0 {
		row["TTLPeriod"] = ttl
	}
	file, _, _ := telegramMedia(m)
	kind := ""
	switch media := m.Media.(type) {
	case *tg.MessageMediaPhoto:
		kind = "image"
		if file.MIME == "" {
			file.MIME = "image/jpeg"
		}
	case *tg.MessageMediaDocument:
		if doc, ok := media.Document.(*tg.Document); ok {
			kind = "document"
			top, _, _ := strings.Cut(file.MIME, "/")
			if top == "image" || top == "video" || top == "audio" {
				kind = top
			}
			var sticker, animated bool
			for _, raw := range doc.Attributes {
				switch a := raw.(type) {
				case *tg.DocumentAttributeSticker:
					sticker = true
				case *tg.DocumentAttributeAnimated:
					animated = true
				case *tg.DocumentAttributeVideo:
					kind = "video"
				case *tg.DocumentAttributeAudio:
					kind = "audio"
					if a.Voice {
						kind = "voice"
					}
				}
			}
			if sticker {
				kind = "sticker"
			} else if animated {
				kind = "gif"
			}
		}
	}
	if kind != "" {
		row["MediaType"], row["MimeType"], row["Filename"], row["MediaSize"] = kind, file.MIME, file.Name, file.Size
	}
	rows := []map[string]any{row}
	for _, reaction := range m.Reactions.RecentReactions {
		emoji, ok := reaction.Reaction.(*tg.ReactionEmoji)
		if !ok {
			continue
		}
		author := telegramPeer(reaction.PeerID)
		c.mu.Lock()
		authorName := c.names[author]
		c.mu.Unlock()
		reactionID := fmt.Sprintf("%s:reaction:%s:%x", id, author, sha256.Sum256([]byte(emoji.Emoticon)))
		rows = append(rows, map[string]any{"MsgID": reactionID, "ChatJID": chat, "SenderJID": author, "SenderName": authorName, "Timestamp": ts, "FromMe": author == telegramChat("user", self), "ReactionToID": id, "ReactionEmoji": emoji.Emoticon})
	}
	return rows
}

func (c *gotdTelegramClient) Send(ctx context.Context, chat, text string, reply int, file *telegramFile) (telegramSent, error) {
	peer, err := c.peer(ctx, chat)
	if err != nil {
		return telegramSent{}, err
	}
	builder := message.NewSender(c.client.API()).To(peer).CloneBuilder()
	if reply > 0 {
		builder = builder.Reply(reply)
	}
	var result tg.UpdatesClass
	if file == nil {
		result, err = builder.Text(ctx, text)
	} else {
		var uploaded tg.InputFileClass
		uploaded, err = uploader.NewUploader(c.client.API()).FromBytes(ctx, file.Name, file.Data)
		if err == nil {
			if file.MIME == "image/jpeg" || file.MIME == "image/png" {
				result, err = builder.UploadedPhoto(ctx, uploaded, styling.Plain(text))
			} else {
				result, err = builder.Media(ctx, message.UploadedDocument(uploaded, styling.Plain(text)).MIME(file.MIME).Filename(file.Name))
			}
		}
	}
	if err != nil {
		return telegramSent{}, telegramRPCError(err)
	}
	if short, ok := result.(*tg.UpdateShortSentMessage); ok {
		return telegramSent{ID: short.ID, TS: telegramTime(short.Date)}, nil
	}
	var list []tg.UpdateClass
	switch u := result.(type) {
	case *tg.Updates:
		list = u.Updates
	case *tg.UpdatesCombined:
		list = u.Updates
	}
	for _, update := range list {
		var raw tg.MessageClass
		switch u := update.(type) {
		case *tg.UpdateNewMessage:
			raw = u.Message
		case *tg.UpdateNewChannelMessage:
			raw = u.Message
		}
		if m, ok := raw.(*tg.Message); ok && telegramPeer(m.PeerID) == chat {
			return telegramSent{ID: m.ID, TS: telegramTime(m.Date)}, nil
		}
	}
	return telegramSent{}, errTelegramUnavailable
}

func (c *gotdTelegramClient) React(ctx context.Context, chat string, id int, emoji string) error {
	peer, err := c.peer(ctx, chat)
	if err != nil {
		return err
	}
	req := &tg.MessagesSendReactionRequest{Peer: peer, MsgID: id}
	reactions := []tg.ReactionClass{}
	if emoji != "" {
		reactions = append(reactions, &tg.ReactionEmoji{Emoticon: emoji})
	}
	req.SetReaction(reactions)
	_, err = c.client.API().MessagesSendReaction(ctx, req)
	return telegramRPCError(err)
}

func (c *gotdTelegramClient) Read(ctx context.Context, chat string, id int) error {
	peer, err := c.peer(ctx, chat)
	if err != nil {
		return err
	}
	if id == 0 {
		result, err := c.client.API().MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: peer, Limit: 1})
		if err != nil {
			return telegramRPCError(err)
		}
		page, ok := result.AsModified()
		if !ok {
			return errTelegramUnavailable
		}
		if len(page.GetMessages()) == 0 {
			return nil
		}
		id = page.GetMessages()[0].GetID()
	}
	if channel, ok := peer.(*tg.InputPeerChannel); ok {
		_, err = c.client.API().ChannelsReadHistory(ctx, &tg.ChannelsReadHistoryRequest{Channel: &tg.InputChannel{ChannelID: channel.ChannelID, AccessHash: channel.AccessHash}, MaxID: id})
	} else {
		var affected *tg.MessagesAffectedMessages
		affected, err = c.client.API().MessagesReadHistory(ctx, &tg.MessagesReadHistoryRequest{Peer: peer, MaxID: id})
		if err == nil {
			err = c.manager.HandleAffected(ctx, 0, affected.Pts, affected.PtsCount)
		}
	}
	return telegramRPCError(err)
}

func telegramMedia(m *tg.Message) (telegramFile, tg.InputFileLocationClass, int) {
	switch media := m.Media.(type) {
	case *tg.MessageMediaDocument:
		if doc, ok := media.Document.(*tg.Document); ok {
			file := telegramFile{Name: "attachment", MIME: doc.MimeType, Size: doc.Size}
			for _, raw := range doc.Attributes {
				if a, ok := raw.(*tg.DocumentAttributeFilename); ok {
					file.Name = filepath.Base(a.FileName)
				}
			}
			return file, &tg.InputDocumentFileLocation{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference}, doc.DCID
		}
	case *tg.MessageMediaPhoto:
		if photo, ok := media.Photo.(*tg.Photo); ok {
			var size int
			var thumb string
			for _, raw := range photo.Sizes {
				switch s := raw.(type) {
				case *tg.PhotoSize:
					if s.Size > size {
						size, thumb = s.Size, s.Type
					}
				case *tg.PhotoSizeProgressive:
					for _, n := range s.Sizes {
						if n > size {
							size, thumb = n, s.Type
						}
					}
				}
			}
			if thumb != "" {
				return telegramFile{Name: "photo.jpg", MIME: "image/jpeg", Size: int64(size)}, &tg.InputPhotoFileLocation{ID: photo.ID, AccessHash: photo.AccessHash, FileReference: photo.FileReference, ThumbSize: thumb}, photo.DCID
			}
		}
	}
	return telegramFile{}, nil, 0
}

type telegramFileFetcher interface {
	UploadGetFile(ctx context.Context, request *tg.UploadGetFileRequest) (tg.UploadFileClass, error)
}

func downloadTelegramMedia(ctx context.Context, location tg.InputFileLocationClass, home telegramFileFetcher, openDC func(context.Context, int) (telegramFileFetcher, func(), error), output io.Writer) (int64, string, error) {
	api := home
	const chunk = 512 * 1024
	offset := int64(0)
	migrations := 0
	var closeMigrated func()
	defer func() {
		if closeMigrated != nil {
			closeMigrated()
		}
	}()
	for {
		result, err := api.UploadGetFile(ctx, &tg.UploadGetFileRequest{Location: location, Offset: offset, Limit: chunk, Precise: true})
		if err != nil {
			if rpc, ok := tgerr.As(err); ok && rpc.Type == "FILE_MIGRATE" && migrations < 2 {
				migrations++
				nextAPI, closeFn, dcErr := openDC(ctx, rpc.Argument)
				if dcErr != nil {
					return 0, "client.DC", dcErr
				}
				if closeMigrated != nil {
					closeMigrated()
				}
				closeMigrated = closeFn
				api = nextAPI
				continue
			}
			return 0, "upload.getFile", err
		}
		part, ok := result.(*tg.UploadFile)
		if !ok {
			return 0, "upload.getFile.result", errTelegramUnavailable
		}
		if len(part.Bytes) > 0 {
			if _, err := output.Write(part.Bytes); err != nil {
				return 0, "output.write", err
			}
			offset += int64(len(part.Bytes))
		}
		if len(part.Bytes) < chunk {
			if offset == 0 {
				return 0, "upload.getFile.empty", errTelegramUnavailable
			}
			return offset, "", nil
		}
	}
}

func (c *gotdTelegramClient) Download(ctx context.Context, chat string, id int, output io.Writer) (telegramFile, error) {
	kind, _, _ := splitTelegramChat(chat)
	if kind == "" {
		kind = "unknown"
	}
	fail := func(step string, err error) (telegramFile, error) {
		class := fmt.Sprintf("%T", err)
		if rpc, ok := tgerr.As(err); ok {
			class = rpc.Type
		}
		log.Printf("telegram download step=%s kind=%s err=%s", step, kind, class)
		if errors.Is(err, errTelegramMediaNotFound) {
			return telegramFile{}, err
		}
		var flood *telegramFailure
		if errors.As(err, &flood) {
			return telegramFile{}, err
		}
		return telegramFile{}, telegramRPCError(err)
	}
	peer, err := c.peer(ctx, chat)
	if err != nil {
		return fail("peer", err)
	}
	ids := []tg.InputMessageClass{&tg.InputMessageID{ID: id}}
	var result tg.MessagesMessagesClass
	step := "messages.getMessages"
	if channel, ok := peer.(*tg.InputPeerChannel); ok {
		step = "channels.getMessages"
		result, err = c.client.API().ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{Channel: &tg.InputChannel{ChannelID: channel.ChannelID, AccessHash: channel.AccessHash}, ID: ids})
	} else {
		result, err = c.client.API().MessagesGetMessages(ctx, ids)
	}
	if err != nil {
		return fail(step, err)
	}
	page, ok := result.AsModified()
	if !ok {
		return fail("messages.result", errTelegramUnavailable)
	}
	for _, raw := range page.GetMessages() {
		m, ok := raw.(*tg.Message)
		if !ok || m.ID != id || telegramPeer(m.PeerID) != chat {
			continue
		}
		file, location, _ := telegramMedia(m)
		if location == nil {
			break
		}
		written, failedStep, err := downloadTelegramMedia(ctx, location, c.client.API(), func(ctx context.Context, dcID int) (telegramFileFetcher, func(), error) {
			conn, err := c.client.DC(ctx, dcID, 1)
			if err != nil {
				return nil, nil, err
			}
			return tg.NewClient(conn), func() { conn.Close() }, nil
		}, output)
		if err != nil {
			return fail(failedStep, err)
		}
		file.Size = written
		return file, nil
	}
	return fail("media.missing", errTelegramMediaNotFound)
}

func (c *gotdTelegramClient) Avatar(ctx context.Context, chat string) ([]byte, int64, bool, error) {
	kind, _, _ := splitTelegramChat(chat)
	if kind == "" {
		kind = "unknown"
	}
	fail := func(step string, err error) ([]byte, int64, bool, error) {
		class := fmt.Sprintf("%T", err)
		if rpc, ok := tgerr.As(err); ok {
			class = rpc.Type
		}
		log.Printf("telegram avatar step=%s kind=%s err=%s", step, kind, class)
		if tgerr.Is(err, "CHANNEL_PRIVATE", "CHANNEL_INVALID", "CHAT_ID_INVALID", "PEER_ID_INVALID", "PHOTO_INVALID") {
			return nil, 0, false, nil
		}
		var flood *telegramFailure
		if errors.As(err, &flood) {
			return nil, 0, false, err
		}
		return nil, 0, false, telegramRPCError(err)
	}
	peer, err := c.peer(ctx, chat)
	if err != nil {
		return fail("peer", err)
	}
	var photoID int64
	switch peer.(type) {
	case *tg.InputPeerSelf, *tg.InputPeerUser:
		var user tg.InputUserClass = &tg.InputUserSelf{}
		if p, ok := peer.(*tg.InputPeerUser); ok {
			user = &tg.InputUser{UserID: p.UserID, AccessHash: p.AccessHash}
		}
		users, err := c.client.API().UsersGetUsers(ctx, []tg.InputUserClass{user})
		if err != nil {
			return fail("users.getUsers", err)
		}
		for _, raw := range users {
			switch u := raw.(type) {
			case *tg.User:
				switch photo := u.Photo.(type) {
				case *tg.UserProfilePhoto:
					photoID = photo.PhotoID
				case nil, *tg.UserProfilePhotoEmpty:
				default:
					return fail("users.getUsers.photo", errTelegramUnavailable)
				}
			case *tg.UserEmpty:
			default:
				return fail("users.getUsers.result", errTelegramUnavailable)
			}
		}
	case *tg.InputPeerChat, *tg.InputPeerChannel:
		var result tg.MessagesChatsClass
		step := "messages.getChats"
		if p, ok := peer.(*tg.InputPeerChat); ok {
			result, err = c.client.API().MessagesGetChats(ctx, []int64{p.ChatID})
		} else if p, ok := peer.(*tg.InputPeerChannel); ok {
			step = "channels.getChannels"
			result, err = c.client.API().ChannelsGetChannels(ctx, []tg.InputChannelClass{&tg.InputChannel{ChannelID: p.ChannelID, AccessHash: p.AccessHash}})
		}
		if err != nil {
			return fail(step, err)
		}
		if result == nil {
			return fail(step+".result", errTelegramUnavailable)
		}
		for _, raw := range result.GetChats() {
			var photo tg.ChatPhotoClass
			switch ch := raw.(type) {
			case *tg.Chat:
				photo = ch.Photo
			case *tg.Channel:
				photo = ch.Photo
			case *tg.ChatEmpty, *tg.ChatForbidden, *tg.ChannelForbidden:
				return nil, 0, false, nil
			default:
				return fail(step+".result", errTelegramUnavailable)
			}
			switch photo := photo.(type) {
			case *tg.ChatPhoto:
				photoID = photo.PhotoID
			case nil, *tg.ChatPhotoEmpty:
			default:
				return fail(step+".photo", errTelegramUnavailable)
			}
		}
	default:
		return fail("peer.result", errTelegramUnavailable)
	}
	if photoID == 0 {
		return nil, 0, false, nil
	}
	api := c.client.API()
	location := &tg.InputPeerPhotoFileLocation{Peer: peer, PhotoID: photoID, Big: false}
	var data []byte
	const chunk = 512 * 1024
	for {
		result, err := api.UploadGetFile(ctx, &tg.UploadGetFileRequest{Location: location, Offset: int64(len(data)), Limit: chunk, Precise: true})
		if err != nil {
			if rpc, ok := tgerr.As(err); ok && rpc.Type == "FILE_MIGRATE" {
				conn, err := c.client.DC(ctx, rpc.Argument, 1)
				if err != nil {
					return fail("client.DC", err)
				}
				defer conn.Close()
				api = tg.NewClient(conn)
				continue
			}
			return fail("upload.getFile", err)
		}
		part, ok := result.(*tg.UploadFile)
		if !ok {
			return fail("upload.getFile.result", errTelegramUnavailable)
		}
		data = append(data, part.Bytes...)
		if len(part.Bytes) < chunk {
			return data, photoID, true, nil
		}
	}
}

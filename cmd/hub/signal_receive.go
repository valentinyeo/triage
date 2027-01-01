package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type signalData struct {
	Timestamp         int64              `json:"timestamp"`
	Message           string             `json:"message"`
	Attachments       []signalAttachment `json:"attachments"`
	Destination       string             `json:"destination"`
	DestinationNumber string             `json:"destinationNumber"`
	DestinationUUID   string             `json:"destinationUuid"`
	Group             *struct {
		ID   string `json:"groupId"`
		Name string `json:"groupName"`
	} `json:"groupInfo"`
	Quote *struct {
		ID     int64  `json:"id"`
		Author string `json:"author"`
		Number string `json:"authorNumber"`
		UUID   string `json:"authorUuid"`
	} `json:"quote"`
	Reaction *struct {
		Emoji     string `json:"emoji"`
		Author    string `json:"targetAuthor"`
		Number    string `json:"targetAuthorNumber"`
		UUID      string `json:"targetAuthorUuid"`
		Timestamp int64  `json:"targetSentTimestamp"`
		Remove    bool   `json:"isRemove"`
	} `json:"reaction"`
}

type signalSyncRead struct {
	Sender    string `json:"sender"`
	Number    string `json:"senderNumber"`
	UUID      string `json:"senderUuid"`
	Timestamp int64  `json:"timestamp"`
}

func signalAddress(uuid, number, legacy string) string {
	if uuid != "" {
		return uuid
	}
	if number != "" {
		return number
	}
	return legacy
}

func (s *signalProvider) run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	for ctx.Err() == nil {
		s.eventSession(ctx)
		if ctx.Err() != nil {
			return
		}
		timer := time.NewTimer(s.reconnect)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *signalProvider) eventSession(ctx context.Context) {
	lookup, cancel := context.WithTimeout(ctx, 20*time.Second)
	account, self, err := s.identity(lookup)
	cancel()
	if err != nil || account == "" {
		return
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url+"/api/v1/events?"+url.Values{"account": {account}}.Encode(), nil)
	if err != nil {
		return
	}
	r.Header.Set("Accept", "text/event-stream")
	resp, err := s.stream.Do(r)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	defer func() {
		if ctx.Err() == nil {
			s.events.emit(sseEvent{Kind: "reset"})
		}
	}()
	lookup, cancel = context.WithTimeout(ctx, 10*time.Second)
	s.refreshNames(lookup, account)
	cancel()
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	data := ""
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if data != "" {
				if s.receive(account, self, []byte(data)) != nil {
					return
				}
			}
			data = ""
		} else if strings.HasPrefix(line, "data:") {
			if len(data)+len(line) > 2<<20 {
				return
			}
			data += strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ") + "\n"
		}
	}
}

func (s *signalProvider) receive(account, self string, raw []byte) error {
	var incoming struct {
		Account  string `json:"account"`
		Envelope struct {
			Source    string      `json:"source"`
			Number    string      `json:"sourceNumber"`
			UUID      string      `json:"sourceUuid"`
			Name      string      `json:"sourceName"`
			Timestamp int64       `json:"timestamp"`
			Data      *signalData `json:"dataMessage"`
			Receipt   *struct {
				Read       bool    `json:"isRead"`
				Timestamps []int64 `json:"timestamps"`
			} `json:"receiptMessage"`
			Sync *struct {
				Sent   *signalData      `json:"sentMessage"`
				Read   []signalSyncRead `json:"readMessages"`
				Viewed []signalSyncRead `json:"viewedMessages"`
				Type   string           `json:"type"`
			} `json:"syncMessage"`
		} `json:"envelope"`
	}
	if json.Unmarshal(raw, &incoming) != nil {
		return errors.New("invalid Signal event")
	}
	if incoming.Account != account {
		return nil
	}
	e := incoming.Envelope
	author := signalAddress(e.UUID, e.Number, e.Source)
	if e.Sync != nil {
		for _, items := range [][]signalSyncRead{e.Sync.Read, e.Sync.Viewed} {
			for _, item := range items {
				if item.Timestamp <= 0 {
					continue
				}
				chat, err := s.store.readSyncChat([]string{item.UUID, item.Number, item.Sender}, item.Timestamp)
				if err != nil {
					return err
				}
				if chat == "" {
					continue
				}
				if err = s.store.read(chat, item.Timestamp); err != nil {
					return err
				}
				s.events.emit(sseEvent{Chat: chat, TS: signalTime(item.Timestamp), Kind: "read"})
			}
		}
		if e.Sync.Type != "" {
			s.mu.Lock()
			s.namesAt = time.Time{}
			s.mu.Unlock()
		}
	}
	if e.Receipt != nil && e.Receipt.Read && author != "" {
		for _, ts := range e.Receipt.Timestamps {
			chat, stored, err := s.store.receipt(ts, author)
			if err != nil {
				return err
			}
			if stored {
				s.events.emit(sseEvent{Chat: chat, TS: signalTime(ts), Kind: "read"})
			}
		}
	}
	data := e.Data
	fromMe := author == self || e.Number == account
	chat := signalChat(author)
	if e.Sync != nil && e.Sync.Sent != nil {
		data = e.Sync.Sent
		fromMe = true
		author = self
		chat = signalChat(signalAddress(data.DestinationUUID, data.DestinationNumber, data.Destination))
	}
	if data == nil || author == "" || data.Timestamp <= 0 {
		return nil
	}
	if data.Group != nil {
		var err error
		chat, err = signalGroup(data.Group.ID)
		if err != nil {
			return err
		}
		if err = s.store.name(chat, data.Group.Name, "group"); err != nil {
			return err
		}
	}
	if _, err := signalTarget(chat, self); err != nil {
		return err
	}
	if !fromMe {
		if _, err := s.store.db.Exec(`INSERT INTO signal_chats(chat,name,kind) VALUES(?,?,'direct')
ON CONFLICT(chat) DO UPDATE SET name=CASE WHEN signal_chats.name='' THEN excluded.name ELSE signal_chats.name END`, signalChat(author), e.Name); err != nil {
			return err
		}
	}
	if data.Message == "" && len(data.Attachments) == 0 && data.Reaction == nil {
		return nil
	}
	m := signalMessage{Chat: chat, ID: signalMessageID(author, data.Timestamp), Author: author, Name: e.Name, TS: data.Timestamp, Text: data.Message, FromMe: fromMe, Unread: !fromMe, Attachments: data.Attachments}
	if data.Quote != nil {
		m.Quote = signalMessageID(signalAddress(data.Quote.UUID, data.Quote.Number, data.Quote.Author), data.Quote.ID)
	}
	for i := range m.Attachments {
		a := &m.Attachments[i]
		if a.ID != "" && filepath.Base(a.ID) == a.ID && !strings.ContainsAny(a.ID, "\\\x00") {
			a.Path = filepath.Join(s.attachments, a.ID)
		}
	}
	kind := "msg"
	if data.Reaction != nil {
		r := data.Reaction
		m.ReactionTo = signalMessageID(signalAddress(r.UUID, r.Number, r.Author), r.Timestamp)
		m.Emoji = r.Emoji
		m.Unread = false
		kind = "reaction"
		if r.Remove {
			m.Emoji = ""
			if err := s.store.put(m); err != nil {
				return err
			}
			s.events.emit(sseEvent{Chat: chat, TS: signalTime(m.TS), Kind: kind})
			return nil
		}
	}
	var exists int
	if err := s.store.db.QueryRow("SELECT COUNT(*) FROM signal_messages WHERE chat=? AND id=?", chat, m.ID).Scan(&exists); err != nil {
		return err
	}
	if err := s.store.put(m); err != nil {
		return err
	}
	if exists == 0 {
		s.events.emit(sseEvent{Chat: chat, TS: signalTime(m.TS), Kind: kind})
	}
	return nil
}

func (s *signalProvider) markRead(ctx context.Context, account, chat, id string) error {
	messages, err := s.store.unread(chat, id)
	if err != nil {
		return err
	}
	byAuthor := map[string][]int64{}
	var through int64
	for _, m := range messages {
		byAuthor[m.Author] = append(byAuthor[m.Author], m.TS)
		through = max(through, m.TS)
	}
	authors := make([]string, 0, len(byAuthor))
	for author := range byAuthor {
		authors = append(authors, author)
	}
	sort.Strings(authors)
	for _, author := range authors {
		if err := s.rpc(ctx, "sendReceipt", map[string]any{"account": account, "recipient": author, "targetTimestamp": byAuthor[author], "type": "read"}, nil); err != nil {
			return err
		}
	}
	if through > 0 {
		if err := s.store.read(chat, through); err != nil {
			return err
		}
		s.events.emit(sseEvent{Chat: chat, TS: signalTime(through), Kind: "read"})
	}
	return nil
}

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/valentin-yeo/triage/internal/slack"
)

var shortcodeEmoji = map[string]string{"white_check_mark": "✅", "heavy_check_mark": "✔️", "+1": "👍", "thumbsup": "👍", "-1": "👎", "eyes": "👀", "pray": "🙏", "raised_hands": "🙌", "tada": "🎉", "heart": "❤️", "joy": "😂", "fire": "🔥", "ok_hand": "👌", "open_mouth": "😮", "cry": "😢", "woozy_face": "🥴"}

func reactionEmoji(name string) string {
	base, _, _ := strings.Cut(name, "::")
	if emoji := shortcodeEmoji[base]; emoji != "" {
		return emoji
	}
	return ":" + name + ":"
}

func reactionName(emoji string) string {
	for name, value := range shortcodeEmoji {
		if value == emoji && name != "thumbsup" {
			return name
		}
	}
	return strings.Trim(emoji, ":")
}

func validSlackReaction(emoji string) bool {
	name := reactionName(emoji)
	if name == "" || len(name) > 100 {
		return false
	}
	for _, part := range strings.Split(name, "::") {
		if part == "" {
			return false
		}
		for _, c := range part {
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' && c != '+' {
				return false
			}
		}
	}
	return true
}

func slackAttachmentMIME(a slack.Attachment) string {
	if value, _, err := mime.ParseMediaType(a.ImageMimetype); err == nil && strings.HasPrefix(value, "image/") {
		return value
	}
	u, _ := url.Parse(a.ImageURL)
	if strings.EqualFold(a.ServiceName, "Giphy") || (u != nil && strings.EqualFold(filepath.Ext(u.Path), ".gif")) {
		return "image/gif"
	}
	if u != nil {
		if value := mime.TypeByExtension(strings.ToLower(filepath.Ext(u.Path))); strings.HasPrefix(value, "image/") {
			value, _, _ = mime.ParseMediaType(value)
			return value
		}
	}
	return "image/png"
}

func slackAttachmentFilename(contentType string) string {
	switch contentType {
	case "image/gif":
		return "attachment.gif"
	case "image/jpeg":
		return "attachment.jpg"
	case "image/webp":
		return "attachment.webp"
	case "image/avif":
		return "attachment.avif"
	case "image/bmp":
		return "attachment.bmp"
	case "image/tiff":
		return "attachment.tiff"
	case "image/x-icon", "image/vnd.microsoft.icon":
		return "attachment.ico"
	default:
		return "attachment.png"
	}
}

func firstSlackAttachment(m slack.Message) string {
	for _, a := range m.Attachments {
		if a.ImageURL != "" {
			return a.ImageURL
		}
	}
	return ""
}

func (t *slackTeam) history(ctx context.Context, channel, before string, limit int) ([]slack.Message, error) {
	form := url.Values{"channel": {channel}, "limit": {strconv.Itoa(limit)}}
	boundary := ""
	if before != "" {
		if id, _, ok := strings.Cut(before, ":"); ok && slackTimestamp(id) != "" {
			boundary = id
		} else if ts, err := time.Parse(time.RFC3339Nano, before); err == nil {
			boundary = strconv.FormatInt(ts.Unix(), 10) + "." + strconv.FormatInt(1_000_000_000+int64(ts.Nanosecond()), 10)[1:]
		} else {
			return nil, errors.New("invalid before")
		}
		form.Set("latest", boundary)
		form.Set("inclusive", "false")
	}
	var page struct {
		Messages []slack.Message `json:"messages"`
	}
	if err := t.call(ctx, historyMethod, form, true, &page); err != nil {
		return nil, err
	}
	all := map[string]slack.Message{}
	for _, m := range page.Messages {
		if m.TS == "" {
			continue
		}
		all[m.TS] = m
		if m.ReplyCount == 0 {
			continue
		}
		threadKey := cacheKey(repliesMethod, url.Values{"channel": {channel}, "ts": {m.TS}, "latest_reply": {m.LatestReply}, "reply_count": {strconv.Itoa(m.ReplyCount)}, "latest": {boundary}})
		if m.LatestReply != "" {
			if body, ok := t.threads.fresh(threadKey); ok {
				var kept []slack.Message
				if json.Unmarshal(body, &kept) == nil {
					timingFrom(ctx).add(repliesMethod, "thread", false, 0, 0)
					for _, reply := range kept {
						if reply.TS != m.TS {
							all[reply.TS] = reply
						}
					}
					continue
				}
			}
		}
		var fetched []slack.Message
		cursor := ""
		for {
			var replies struct {
				Messages []slack.Message `json:"messages"`
				Metadata struct {
					Cursor string `json:"next_cursor"`
				} `json:"response_metadata"`
			}
			args := url.Values{"channel": {channel}, "ts": {m.TS}, "limit": {"500"}, "cursor": {cursor}}
			if boundary != "" {
				args.Set("latest", boundary)
				args.Set("inclusive", "false")
			}
			if err := t.call(ctx, repliesMethod, args, true, &replies); err != nil {
				return nil, err
			}
			for _, reply := range replies.Messages {
				if reply.TS != "" {
					all[reply.TS] = reply
					fetched = append(fetched, reply)
				}
			}
			cursor = replies.Metadata.Cursor
			if cursor == "" {
				break
			}
		}
		if m.LatestReply != "" {
			if body, err := json.Marshal(fetched); err == nil {
				t.threads.put(threadKey, body)
			}
		}
	}
	messages := make([]slack.Message, 0, len(all))
	for _, m := range all {
		if m.ThreadTS != "" && m.ThreadTS != m.TS {
			t.cache.put(cacheKey("message.thread", url.Values{"channel": {channel}, "ts": {m.TS}}), []byte(m.ThreadTS))
		}
		if boundary == "" || slackTime(m.TS).Before(slackTime(boundary)) {
			messages = append(messages, m)
		}
	}
	sort.Slice(messages, func(i, j int) bool { return slackTime(messages[i].TS).After(slackTime(messages[j].TS)) })
	if len(messages) > limit {
		messages = messages[:limit]
	}
	return messages, nil
}

func slackTime(ts string) time.Time {
	v, _ := time.Parse(time.RFC3339Nano, slackTimestamp(ts))
	return v
}

var slackUserMention = regexp.MustCompile(`<@([A-Z0-9]+)(?:\|[^<>]*)?>`)

func (t *slackTeam) mentionNames(ctx context.Context, users map[string]string, text string) string {
	return slackUserMention.ReplaceAllStringFunc(text, func(token string) string {
		id, _, _ := strings.Cut(token[2:len(token)-1], "|")
		if name := t.userName(ctx, users, id); name != "" && name != id {
			return "@" + name
		}
		return token
	})
}

func (t *slackTeam) messageRows(ctx context.Context, chat, channel, before string, limit int) ([]map[string]any, error) {
	msgs, err := t.history(ctx, channel, before, limit)
	if err != nil {
		return nil, err
	}
	users, err := t.users(ctx)
	if err != nil {
		return nil, err
	}
	self, err := t.selfID(ctx)
	if err != nil {
		return nil, err
	}
	parents := make(map[string]slack.Message, len(msgs))
	for _, m := range msgs {
		parents[m.TS] = m
	}
	rows := make([]map[string]any, 0)
	for _, m := range msgs {
		if len(rows) >= limit {
			break
		}
		t.rememberMedia(channel, m)
		name := t.userName(ctx, users, m.User)
		if name == "" {
			name = m.Username
		}
		if name == "" {
			name = m.User
		}
		text := t.mentionNames(ctx, users, m.FullText())
		row := map[string]any{"MsgID": m.TS, "ChatJID": chat, "SenderJID": m.User, "SenderName": name, "Text": text, "DisplayText": text, "Timestamp": slackTimestamp(m.TS), "FromMe": m.User != "" && m.User == self}
		if link := slackPermalink(t.workspaceURL(), channel, m.TS, m.ThreadTS); link != "" {
			row["permalink"] = link
		}
		if len(m.Reactions) > 0 {
			reactions := make([]map[string]any, 0, len(m.Reactions))
			for _, reaction := range m.Reactions {
				fromMe := false
				if self != "" {
					for _, user := range reaction.Users {
						if user == self {
							fromMe = true
							break
						}
					}
				}
				reactions = append(reactions, map[string]any{"name": reaction.Name, "count": reaction.Count, "from_me": fromMe})
			}
			row["reactions"] = reactions
		}
		if len(m.Attachments) > 0 {
			attachments := append([]slack.Attachment(nil), m.Attachments...)
			for i := range attachments {
				if attachments[i].ImageURL == "" {
					continue
				}
				attachments[i].ImageMimetype = slackAttachmentMIME(attachments[i])
				if len(m.Files) == 0 && row["MediaType"] == nil {
					row["MediaType"], row["MimeType"], row["Filename"] = "image", attachments[i].ImageMimetype, slackAttachmentFilename(attachments[i].ImageMimetype)
				}
			}
			row["attachments"] = attachments
		}
		if len(m.Files) > 0 {
			file := m.Files[0]
			row["MediaType"], row["MimeType"], row["Filename"], row["MediaSize"] = slackMediaKind(file.MimeType), file.MimeType, file.Name, file.Size
			if len(m.Files) > 1 {
				files := make([]map[string]any, 0, len(m.Files))
				for i, f := range m.Files {
					files = append(files, map[string]any{
						"index":      i,
						"media_type": slackMediaKind(f.MimeType),
						"mime_type":  f.MimeType,
						"filename":   f.Name,
						"size":       f.Size,
					})
				}
				row["files"] = files
			}
		}
		if m.ThreadTS != "" && m.ThreadTS != m.TS {
			row["quoted_msg_id"] = m.ThreadTS
			if parent, ok := parents[m.ThreadTS]; ok {
				row["quoted_sender_jid"] = parent.User
				row["DisplayText"] = "> " + t.mentionNames(ctx, users, parent.FullText()) + "\n" + text
			}
		}
		rows = append(rows, row)
		for _, reaction := range m.Reactions {
			for _, user := range reaction.Users {
				if len(rows) >= limit {
					break
				}
				sum := sha256.Sum256([]byte(m.TS + "\x00" + reaction.Name + "\x00" + user))
				rows = append(rows, map[string]any{"MsgID": "reaction:" + hex.EncodeToString(sum[:]), "ChatJID": chat, "SenderJID": user, "SenderName": t.userName(ctx, users, user), "Timestamp": slackTimestamp(m.TS), "FromMe": user == self, "ReactionToID": m.TS, "ReactionEmoji": reactionEmoji(reaction.Name)})
			}
		}
	}
	return rows, nil
}

type sendReply struct {
	ClientID string `json:"client_id"`
	MsgID    string `json:"msg_id,omitempty"`
	TS       string `json:"ts"`
	Status   string `json:"status"`
}

type pendingSend struct {
	file   bool
	done   chan struct{}
	reply  sendReply
	status int
}

type slackWrite struct {
	Chat      string `json:"chat"`
	Text      string `json:"text"`
	ReplyTo   string `json:"reply_to"`
	ClientID  string `json:"client_id"`
	MessageID string `json:"message_id"`
	Msg       string `json:"msg"`
	Emoji     string `json:"emoji"`
	Remove    bool   `json:"remove,omitempty"`
}

func (h *hub) slackRoute(w http.ResponseWriter, r *http.Request, path, chat, channel string, body []byte, t *slackTeam) {
	if strings.HasPrefix(path, "media/") && r.Method == http.MethodGet {
		t.media(w, r, path, channel)
		return
	}
	if path == "messages" && r.Method == http.MethodGet {
		rows, err := t.messageRows(r.Context(), chat, channel, r.URL.Query().Get("before"), queryLimit(r, 80))
		if err != nil {
			fail(w, http.StatusBadGateway, "Slack history unavailable")
			return
		}
		writeJSON(w, http.StatusOK, rows)
		return
	}
	if r.Method != http.MethodPost || (path != "send" && path != "mark-read" && path != "react" && path != "delete") {
		fail(w, http.StatusBadGateway, "Slack action unsupported")
		return
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if path == "send" {
			h.slackUpload(w, r, chat, channel, body, t)
			return
		}
		fail(w, http.StatusBadGateway, "Slack file send unsupported")
		return
	}
	var input slackWrite
	if json.Unmarshal(body, &input) != nil {
		fail(w, http.StatusBadRequest, "invalid json")
		return
	}
	if path == "mark-read" {
		ts := input.MessageID
		if ts == "" {
			var page struct {
				Messages []slack.Message `json:"messages"`
			}
			if t.call(r.Context(), historyMethod, url.Values{"channel": {channel}, "limit": {"1"}}, false, &page) != nil {
				fail(w, http.StatusBadGateway, "Slack mark-read failed")
				return
			}
			if len(page.Messages) == 0 {
				writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
				return
			}
			ts = page.Messages[0].TS
		}
		if slackTimestamp(ts) == "" {
			fail(w, http.StatusBadRequest, "invalid message id")
			return
		}
		var out map[string]any
		if err := t.call(r.Context(), "conversations.mark", url.Values{"channel": {channel}, "ts": {ts}}, false, &out); err != nil {
			if errors.Is(err, errUnsupported) {
				fail(w, http.StatusBadGateway, "Slack action unsupported")
			} else {
				fail(w, http.StatusBadGateway, "Slack mark-read failed")
			}
			return
		}
		t.cache.invalidateMethod("users.counts")
		h.events.emit(sseEvent{Chat: chat, Kind: "read"})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if input.ClientID == "" || len(input.ClientID) > 128 || (path == "send" && input.Text == "") || (path == "react" && input.Msg == "") {
		fail(w, http.StatusBadRequest, "invalid Slack write")
		return
	}
	if path == "delete" {
		if slackTimestamp(input.Msg) == "" {
			fail(w, http.StatusBadRequest, "invalid Slack message id")
			return
		}
		self, err := t.selfID(r.Context())
		if err != nil {
			fail(w, http.StatusBadGateway, "Slack delete failed")
			return
		}
		author, err := t.messageAuthor(r.Context(), channel, input.Msg)
		if err != nil {
			fail(w, http.StatusBadGateway, "Slack delete failed")
			return
		}
		if author != "" && author != self {
			fail(w, http.StatusForbidden, "only your own Slack message can be deleted")
			return
		}
	}
	if path == "react" && input.Emoji != "" && !validSlackReaction(input.Emoji) {
		fail(w, http.StatusBadRequest, "invalid Slack emoji")
		return
	}
	key := path + "\x00" + input.ClientID
	t.mu.Lock()
	if saved := t.sends[key]; saved != nil {
		if saved.file {
			t.mu.Unlock()
			fail(w, http.StatusConflict, "Slack upload client id conflict")
			return
		}
		t.mu.Unlock()
		select {
		case <-saved.done:
			writeJSON(w, saved.status, saved.reply)
		case <-r.Context().Done():
		}
		return
	}
	if path == "send" {
		exists, err := h.uploadLedger.contains(t.id, input.ClientID)
		if err != nil || exists {
			t.mu.Unlock()
			fail(w, http.StatusConflict, "Slack upload client id conflict")
			return
		}
	}
	pending := &pendingSend{done: make(chan struct{}), status: http.StatusConflict, reply: sendReply{ClientID: input.ClientID, Status: "unknown", TS: time.Now().UTC().Format(time.RFC3339Nano)}}
	t.sends[key] = pending
	t.mu.Unlock()
	method := "chat.postMessage"
	form := url.Values{"channel": {channel}, "text": {input.Text}, "client_msg_id": {input.ClientID}}
	if input.ReplyTo != "" {
		form.Set("thread_ts", input.ReplyTo)
	}
	var err error
	if path == "delete" {
		method = "chat.delete"
		form = url.Values{"channel": {channel}, "ts": {input.Msg}}
	}
	if path == "react" {
		method = "reactions.add"
		form = url.Values{"channel": {channel}, "timestamp": {input.Msg}, "name": {reactionName(input.Emoji)}}
		if input.Remove && input.Emoji != "" {
			method = "reactions.remove"
			form = url.Values{"channel": {channel}, "timestamp": {input.Msg}, "name": {reactionName(input.Emoji)}}
		} else if input.Emoji == "" {
			method = "reactions.remove"
			form = url.Values{"channel": {channel}, "timestamp": {input.Msg}}
			msgs, e := t.history(r.Context(), channel, "", 500)
			err = e
			self, e := t.selfID(r.Context())
			if err == nil {
				err = e
			}
			for _, m := range msgs {
				if m.TS == input.Msg {
					for _, reaction := range m.Reactions {
						for _, u := range reaction.Users {
							if u == self {
								form.Set("name", reaction.Name)
							}
						}
					}
				}
			}
			if form.Get("name") == "" && err == nil {
				err = errUnsupported
			}
		}
	}
	var out struct {
		TS string `json:"ts"`
	}
	if err == nil {
		err = t.call(r.Context(), method, form, false, &out)
	}
	if err == nil && path == "send" && slackTimestamp(out.TS) == "" {
		err = errSlack
	}
	if err == nil {
		pending.status = http.StatusOK
		pending.reply.Status = "sent"
		if path == "delete" {
			pending.reply.Status = "deleted"
		}
		pending.reply.MsgID = out.TS
		if out.TS != "" {
			pending.reply.TS = slackTimestamp(out.TS)
		}
		t.invalidate(channel)
	} else if errors.Is(err, errRate) || errors.Is(err, errUnsupported) {
		pending.status = http.StatusBadGateway
		pending.reply.Status = "error"
		t.mu.Lock()
		delete(t.sends, key)
		t.mu.Unlock()
	} else if path == "delete" {
		pending.status = http.StatusBadGateway
		if errors.Is(err, errSlackDeleted) {
			pending.status = http.StatusForbidden
		}
		pending.reply.Status = "error"
		t.mu.Lock()
		delete(t.sends, key)
		t.mu.Unlock()
	}
	close(pending.done)
	kind := "send"
	if path == "react" {
		kind = "react"
	}
	if path == "delete" {
		kind = "delete"
	}
	h.events.emit(sseEvent{Chat: chat, Kind: kind})
	writeJSON(w, pending.status, pending.reply)
}

func (t *slackTeam) messageAuthor(ctx context.Context, channel, ts string) (string, error) {
	var page struct {
		Messages []slack.Message `json:"messages"`
	}
	form := url.Values{"channel": {channel}, "latest": {ts}, "oldest": {ts}, "inclusive": {"true"}, "limit": {"1"}}
	if err := t.call(ctx, historyMethod, form, false, &page); err != nil {
		return "", err
	}
	for _, m := range page.Messages {
		if m.TS == ts {
			return m.User, nil
		}
	}
	return "", nil
}

func (t *slackTeam) invalidate(channel string) {
	t.cache.invalidateChannel(channel)
	t.threads.invalidateChannel(channel)
	t.cache.invalidateMethod("users.counts")
}

func slackMediaKind(mime string) string {
	kind, _, _ := strings.Cut(mime, "/")
	if kind != "image" && kind != "video" && kind != "audio" {
		return "document"
	}
	return kind
}

func parseSlackMediaTarget(segment, queryFile string) (string, int, bool) {
	ts := segment
	idx := 0
	if base, rawIdx, hasSuffix := strings.Cut(segment, ":file:"); hasSuffix {
		if rawIdx == "" {
			return "", 0, false
		}
		for _, c := range rawIdx {
			if c < '0' || c > '9' {
				return "", 0, false
			}
		}
		parsed, err := strconv.Atoi(rawIdx)
		if err != nil || parsed < 0 {
			return "", 0, false
		}
		ts, idx = base, parsed
	} else if queryFile != "" {
		for _, c := range queryFile {
			if c < '0' || c > '9' {
				return "", 0, false
			}
		}
		parsed, err := strconv.Atoi(queryFile)
		if err != nil || parsed < 0 {
			return "", 0, false
		}
		idx = parsed
	}
	if slackTimestamp(ts) == "" {
		return "", 0, false
	}
	return ts, idx, true
}

func (t *slackTeam) rememberMedia(channel string, m slack.Message) {
	kept := slack.Message{TS: m.TS}
	if len(m.Files) > 0 {
		kept.Files = make([]slack.File, 0, len(m.Files))
		for _, f := range m.Files {
			kept.Files = append(kept.Files, slack.File{Name: f.Name, MimeType: f.MimeType, Size: f.Size, URLPrivateDownload: f.URLPrivateDownload})
		}
	} else if raw := firstSlackAttachment(m); raw != "" {
		kept.Attachments = []slack.Attachment{{ImageURL: raw}}
	}
	if body, err := json.Marshal(kept); err == nil {
		t.mediaCache.put(cacheKey("media.message", url.Values{"channel": {channel}, "ts": {m.TS}}), body)
	}
}

func (t *slackTeam) media(w http.ResponseWriter, r *http.Request, path, channel string) {
	parts := strings.Split(path, "/")
	if len(parts) != 3 {
		fail(w, http.StatusNotFound, "Slack media unavailable")
		return
	}
	ts, fileIdx, ok := parseSlackMediaTarget(parts[2], r.URL.Query().Get("file"))
	if !ok {
		fail(w, http.StatusNotFound, "Slack media unavailable")
		return
	}
	var message *slack.Message
	key := cacheKey("media.message", url.Values{"channel": {channel}, "ts": {ts}})
	if body, ok := t.mediaCache.fresh(key); ok {
		var kept slack.Message
		if json.Unmarshal(body, &kept) == nil {
			message = &kept
		}
	}
	if message == nil {
		var page struct {
			Messages []slack.Message `json:"messages"`
		}
		form := url.Values{"channel": {channel}, "oldest": {ts}, "latest": {ts}, "inclusive": {"true"}, "limit": {"1"}}
		method := historyMethod
		if parent, ok := t.cache.stale(cacheKey("message.thread", url.Values{"channel": {channel}, "ts": {ts}})); ok {
			method = repliesMethod
			form.Set("ts", string(parent))
			form.Set("limit", "2")
		}
		if err := t.call(r.Context(), method, form, true, &page); err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, errRate) {
				t.mu.Lock()
				wait := time.Until(t.retryUntil[method])
				t.mu.Unlock()
				w.Header().Set("Retry-After", strconv.FormatInt(max(1, int64((wait+time.Second-1)/time.Second)), 10))
				status = http.StatusTooManyRequests
			}
			fail(w, status, "Slack media unavailable")
			return
		}
		for i := range page.Messages {
			if page.Messages[i].TS == ts {
				message = &page.Messages[i]
				t.rememberMedia(channel, *message)
				break
			}
		}
	}
	if message == nil {
		fail(w, http.StatusNotFound, "Slack media unavailable")
		return
	}
	if len(message.Files) == 0 {
		if fileIdx != 0 {
			fail(w, http.StatusNotFound, "Slack media unavailable")
			return
		}
		t.attachmentMedia(w, r, firstSlackAttachment(*message))
		return
	}
	if fileIdx >= len(message.Files) {
		fail(w, http.StatusNotFound, "Slack media unavailable")
		return
	}
	file := message.Files[fileIdx]
	u, err := url.Parse(file.URLPrivateDownload)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Hostname(), "files.slack.com") || u.User != nil || (u.Port() != "" && u.Port() != "443") || file.Size > 64<<20 {
		fail(w, http.StatusNotFound, "Slack media unavailable")
		return
	}
	ws, cookie, err := t.credentials()
	if err != nil {
		fail(w, http.StatusBadGateway, "Slack media unavailable")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u.String(), nil)
	if err != nil {
		fail(w, http.StatusNotFound, "Slack media unavailable")
		return
	}
	req.Header.Set("Authorization", "Bearer "+ws.XOXC)
	req.Header.Set("Cookie", "d="+cookie)
	client := *t.client
	client.Timeout = 5 * time.Minute
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		fail(w, http.StatusBadGateway, "Slack media unavailable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", slackRetryAfter(resp.Header.Get("Retry-After")))
		fail(w, http.StatusTooManyRequests, "Slack media unavailable")
		return
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength > 64<<20 {
		fail(w, http.StatusBadGateway, "Slack media unavailable")
		return
	}
	f, err := os.CreateTemp("", "hub-slack-media-*")
	if err != nil {
		fail(w, http.StatusBadGateway, "Slack media unavailable")
		return
	}
	defer os.Remove(f.Name())
	defer f.Close()
	n, err := io.Copy(f, io.LimitReader(resp.Body, (64<<20)+1))
	if err != nil || n > 64<<20 {
		fail(w, http.StatusBadGateway, "Slack media unavailable")
		return
	}
	contentType, _, err := mime.ParseMediaType(file.MimeType)
	if err != nil {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(file.Name)}))
	http.ServeContent(w, r, file.Name, time.Time{}, f)
}

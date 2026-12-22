package whatsapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type Mode int

const (
	Read Mode = iota
	Send
)

var accountRe = regexp.MustCompile(`^[a-z0-9-]+$`)

func validAccount(name string) bool {
	return name == "" || accountRe.MatchString(name)
}

func accountStore(account string) string {
	if account == "" || account == "personal" {
		return ""
	}
	return ".local/state/wacli-" + account
}

func StorePath(root, account string) (string, error) {
	if account == "" {
		account = "personal"
	}
	if !validAccount(account) {
		return "", fmt.Errorf("whatsapp account %q is invalid: account names must match ^[a-z0-9-]+$", account)
	}
	if account == "personal" {
		return filepath.Join(root, "wacli"), nil
	}
	return filepath.Join(root, "wacli-"+account), nil
}

func ValidAccount(name string) bool { return validAccount(name) }

func Args(store string, mode Mode, sub []string) []string {
	return ArgsWait(store, mode, DefaultLockWait, sub)
}

func ArgsWait(store string, mode Mode, lockWait LockWait, sub []string) []string {
	return buildArgs(store, true, mode, lockWait, sub)
}

func buildArgs(store string, explicitStore bool, mode Mode, lockWait LockWait, sub []string) []string {
	full := []string{"--json"}
	if explicitStore || store != "" {
		full = append(full, "--store", store)
	}
	switch mode {
	case Read:
		full = append(full, "--read-only")
	case Send:
		full = append(full, "--lock-wait", lockWait.String())
	}
	return append(full, sub...)
}

func Unwrap(raw []byte) (json.RawMessage, error) { return unwrap(raw) }

func wacliArgs(account string, mode Mode, args []string) ([]string, error) {
	if !validAccount(account) {
		return nil, fmt.Errorf("whatsapp account %q is invalid: account names must match ^[a-z0-9-]+$", account)
	}
	return buildArgs(accountStore(account), false, mode, DefaultLockWait, args), nil
}

type Client struct {
	Bin     string
	Account string
	Timeout time.Duration
}

func New(account string) *Client {
	if account == "" {
		account = "personal"
	}
	return &Client{Bin: "wacli", Account: account, Timeout: 30 * time.Second}
}

type Chat struct {
	JID           string    `json:"JID"`
	Name          string    `json:"Name"`
	Kind          string    `json:"Kind"`
	Account       string    `json:"account,omitempty"`
	LastMessageAt time.Time `json:"last_message_ts,omitempty"`
	Unread        int       `json:"unread_count,omitempty"`
}

func (c Chat) IsGroup() bool { return strings.EqualFold(c.Kind, "group") }

type Reaction struct {
	Emoji  string    `json:"emoji"`
	Sender string    `json:"sender"`
	FromMe bool      `json:"from_me"`
	TS     time.Time `json:"ts"`
}

type Message struct {
	ID            string    `json:"MsgID"`
	ChatJID       string    `json:"ChatJID"`
	ChatName      string    `json:"ChatName"`
	SenderJID     string    `json:"SenderJID"`
	SenderName    string    `json:"SenderName,omitempty"`
	FromMe        bool      `json:"FromMe"`
	Revoked       bool      `json:"Revoked,omitempty"`
	DeletedForMe  bool      `json:"DeletedForMe,omitempty"`
	MediaType     string    `json:"MediaType"`
	Text          string    `json:"Text"`
	Timestamp     time.Time `json:"Timestamp"`
	Account       string    `json:"account,omitempty"`
	ReactionToID  string    `json:"ReactionToID,omitempty"`
	ReactionEmoji string    `json:"ReactionEmoji,omitempty"`

	ReactionToText string     `json:"reaction_to_text,omitempty"`
	Reactions      []Reaction `json:"reactions,omitempty"`
}

func (m Message) IsReaction() bool { return m.ReactionToID != "" }

func (m Message) SenderDisplay() string {
	if m.FromMe {
		return "me"
	}
	if m.SenderName != "" {
		return m.SenderName
	}
	return m.SenderJID
}

func (c *Client) run(mode Mode, args ...string) ([]byte, error) {
	full, err := wacliArgs(c.Account, mode, args)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.firstBin(), full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("wacli %s: timed out after %s: %w", SubPath(args), c.Timeout, err)
		}
		return nil, fmt.Errorf("wacli %s: %w (stderr: %s)", SubPath(args), err, RedactStderr(stderr.String(), args))
	}
	return stdout.Bytes(), nil
}

func (c *Client) firstBin() string {
	if c.Bin == "" {
		return "wacli"
	}
	return c.Bin
}

var ErrChatListInvalid = errors.New("invalid chat list")

func (c *Client) Chats(limit int, query string) ([]Chat, error) {
	args := []string{"chats", "list"}
	if limit > 0 {
		args = append(args, "--limit", fmt.Sprintf("%d", limit))
	}
	if query != "" {
		args = append(args, "--query", query)
	}
	out, err := c.run(Read, args...)
	if err != nil {
		return nil, err
	}
	chats, err := parseChats(out)
	if err != nil {
		return nil, ErrChatListInvalid
	}
	for i := range chats {
		chats[i].Account = c.Account
	}
	return chats, nil
}

func (c *Client) AuthStatus() (AuthInfo, error) {
	out, err := c.run(Read, "auth", "status")
	if err != nil {
		return AuthInfo{}, err
	}
	data, err := unwrap(out)
	if err != nil {
		return AuthInfo{}, err
	}
	var info AuthInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return AuthInfo{}, fmt.Errorf("parse auth status json: %w", err)
	}
	return info, nil
}

type AuthInfo struct {
	Authenticated bool   `json:"authenticated"`
	LinkedJID     string `json:"linked_jid"`
	Phone         string `json:"phone"`
}

func (c *Client) Messages(chatJID string, limit int, after string) ([]Message, error) {
	args := []string{"messages", "list"}
	if chatJID != "" {
		args = append(args, "--chat", chatJID)
	}
	if limit > 0 {
		args = append(args, "--limit", fmt.Sprintf("%d", limit))
	}
	if after != "" {
		args = append(args, "--after", after)
	}
	out, err := c.run(Read, args...)
	if err != nil {
		return nil, err
	}
	msgs, err := parseMessages(out)
	if err != nil {
		return nil, err
	}
	for i := range msgs {
		msgs[i].Account = c.Account
	}
	return msgs, nil
}

var ErrMessagePageInvalid = errors.New("invalid message page")

type MessagePage struct {
	Messages   []Message
	HasMore    bool
	NextCursor string
	LastSyncAt *time.Time
}

func (c *Client) MessagesPage(chatJID string, limit int, cursor string) (MessagePage, error) {
	var page MessagePage
	if chatJID == "" || limit < 1 || limit > 500 {
		return page, fmt.Errorf("invalid message page request")
	}
	args := []string{"messages", "list", "--chat", chatJID, "--limit", fmt.Sprint(limit)}
	if cursor != "" {
		args = append(args, "--cursor", cursor)
	}
	raw, err := c.run(Read, args...)
	if err != nil {
		return page, err
	}
	data, err := unwrap(raw)
	if err != nil {
		return page, err
	}
	var envelope struct {
		Messages json.RawMessage `json:"messages"`
		Page     *struct {
			HasMore    bool    `json:"has_more"`
			NextCursor *string `json:"next_cursor"`
		} `json:"page"`
		Source *struct {
			LastSyncAt *time.Time `json:"last_sync_at"`
		} `json:"source"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil || envelope.Page == nil || envelope.Source == nil || len(envelope.Messages) == 0 {
		return page, ErrMessagePageInvalid
	}
	rows, err := DecodeList(envelope.Messages, "messages")
	if err != nil || bytes.Equal(bytes.TrimSpace(envelope.Messages), []byte("null")) {
		return MessagePage{}, ErrMessagePageInvalid
	}
	page.Messages = make([]Message, len(rows))
	for i, row := range rows {
		var direction struct {
			FromMe *bool `json:"FromMe"`
		}
		if json.Unmarshal(row, &page.Messages[i]) != nil || json.Unmarshal(row, &direction) != nil || (strings.EqualFold(page.Messages[i].MediaType, "audio") && direction.FromMe == nil) {
			return MessagePage{}, ErrMessagePageInvalid
		}
	}
	page.HasMore = envelope.Page.HasMore
	page.LastSyncAt = envelope.Source.LastSyncAt
	if envelope.Page.NextCursor != nil {
		page.NextCursor = *envelope.Page.NextCursor
	}
	if page.HasMore && page.NextCursor == "" {
		return MessagePage{}, ErrMessagePageInvalid
	}
	for i := range page.Messages {
		page.Messages[i].Account = c.Account
	}
	return page, nil
}

func (c *Client) Search(query string, limit int, chatJID string) ([]Message, error) {
	args := []string{"messages", "search", query}
	if limit > 0 {
		args = append(args, "--limit", fmt.Sprintf("%d", limit))
	}
	if chatJID != "" {
		args = append(args, "--chat", chatJID)
	}
	out, err := c.run(Read, args...)
	if err != nil {
		return nil, err
	}
	msgs, err := parseMessages(out)
	if err != nil {
		return nil, err
	}
	for i := range msgs {
		msgs[i].Account = c.Account
	}
	return msgs, nil
}

const reactionLookupLimit = 500

type rowKey struct {
	chat string
	id   string
}

func (c *Client) AttachReactions(rows, extra []Message) []Message {
	out := make([]Message, len(rows))
	copy(out, rows)

	known := make(map[rowKey]Message, len(rows)+len(extra))
	var all []Message
	remember := func(ms []Message) {
		for _, m := range ms {
			k := rowKey{m.ChatJID, m.ID}
			if _, dup := known[k]; !dup {
				known[k] = m
				all = append(all, m)
			}
		}
	}
	remember(out)
	remember(extra)

	fetched := map[string]bool{}
	lookup := func(m Message) (Message, bool) {
		k := rowKey{m.ChatJID, m.ReactionToID}
		if t, ok := known[k]; ok {
			return t, true
		}
		if fetched[m.ChatJID] {
			return Message{}, false
		}
		fetched[m.ChatJID] = true
		ms, err := c.Messages(m.ChatJID, reactionLookupLimit, "")
		if err != nil {
			return Message{}, false
		}
		remember(ms)
		t, ok := known[k]
		return t, ok
	}

	for i := range out {
		if !out[i].IsReaction() {
			continue
		}
		if t, ok := lookup(out[i]); ok {
			out[i].ReactionToText = t.Text
		}
	}

	sort.Slice(all, func(i, j int) bool { return all[i].Timestamp.Before(all[j].Timestamp) })
	type senderKey struct {
		fromMe bool
		jid    string
	}
	type reactState struct {
		r      Reaction
		active bool
	}
	latest := map[rowKey]map[senderKey]reactState{}
	for _, m := range all {
		if !m.IsReaction() {
			continue
		}
		k := rowKey{m.ChatJID, m.ReactionToID}
		if latest[k] == nil {
			latest[k] = map[senderKey]reactState{}
		}
		latest[k][senderKey{m.FromMe, m.SenderJID}] = reactState{
			r: Reaction{
				Emoji:  m.ReactionEmoji,
				Sender: m.SenderDisplay(),
				FromMe: m.FromMe,
				TS:     m.Timestamp,
			},
			active: m.ReactionEmoji != "",
		}
	}
	for i := range out {
		if out[i].IsReaction() {
			continue
		}
		states := latest[rowKey{out[i].ChatJID, out[i].ID}]
		rs := make([]Reaction, 0, len(states))
		for _, st := range states {
			if st.active {
				rs = append(rs, st.r)
			}
		}
		if len(rs) == 0 {
			continue
		}
		sort.Slice(rs, func(a, b int) bool { return rs[a].TS.Before(rs[b].TS) })
		out[i].Reactions = rs
	}
	return out
}

func (c *Client) SendText(to, text, replyToID string) (string, error) {
	args := []string{"send", "text", "--to", to, "--message", text}
	if replyToID != "" {
		args = append(args, "--reply-to", replyToID)
	}
	out, err := c.run(Send, args...)
	if err != nil {
		return "", err
	}
	var resp struct {
		ID        string `json:"id"`
		MessageID string `json:"message_id"`
		OK        bool   `json:"ok"`
	}
	_ = json.Unmarshal(out, &resp)
	if resp.ID != "" {
		return resp.ID, nil
	}
	return resp.MessageID, nil
}

type envelope struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   string          `json:"error"`
}

func unwrap(raw []byte) (json.RawMessage, error) {
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return raw, nil
	}
	if !env.Success && env.Error != "" {
		return nil, fmt.Errorf("wacli error: %s", env.Error)
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return json.RawMessage("[]"), nil
	}
	return env.Data, nil
}

func parseChats(raw []byte) ([]Chat, error) {
	data, err := unwrap(raw)
	if err != nil {
		return nil, err
	}
	rows, err := DecodeList(data, "chats")
	if err != nil {
		return nil, err
	}
	chats := make([]Chat, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal(row, &chats[i]); err != nil {
			return nil, fmt.Errorf("parse chats json: %w", err)
		}
	}
	return chats, nil
}

func parseMessages(raw []byte) ([]Message, error) {
	data, err := unwrap(raw)
	if err != nil {
		return nil, err
	}
	rows, err := DecodeList(data, "messages")
	if err != nil {
		return nil, err
	}
	messages := make([]Message, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal(row, &messages[i]); err != nil {
			return nil, fmt.Errorf("parse messages json: %w", err)
		}
	}
	return messages, nil
}

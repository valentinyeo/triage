package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/valentin-yeo/triage/internal/slack"
	"github.com/valentin-yeo/triage/internal/whatsapp"
)

type voicesSource interface {
	Chats(account, query string) ([]whatsapp.Chat, error)
	MessagesPage(account, chat string, limit int, cursor string) (whatsapp.MessagePage, error)
	Laptop(context.Context, laptopVoiceRequest) ([]laptopVoiceItem, error)
}
type liveVoicesSource struct{}

func (liveVoicesSource) Chats(account, query string) ([]whatsapp.Chat, error) {
	return whatsapp.New(account).Chats(100, query)
}
func (liveVoicesSource) MessagesPage(account, chat string, limit int, cursor string) (whatsapp.MessagePage, error) {
	return whatsapp.New(account).MessagesPage(chat, limit, cursor)
}
func (liveVoicesSource) Laptop(ctx context.Context, r laptopVoiceRequest) ([]laptopVoiceItem, error) {
	return laptopVoices(ctx, r)
}

type accountVoiceReader struct {
	source  voicesSource
	account string
}

func (r accountVoiceReader) MessagesPage(chat string, limit int, cursor string) (whatsapp.MessagePage, error) {
	return r.source.MessagesPage(r.account, chat, limit, cursor)
}

func voiceAccounts(mappingPath string, requested string) ([]string, error) {
	if requested != "" {
		if !whatsapp.ValidAccount(requested) {
			return nil, errors.New("invalid account")
		}
		return []string{requested}, nil
	}
	m, err := slack.LoadMapping(mappingPath)
	if err != nil {
		return nil, errors.New("account configuration unavailable")
	}
	set := map[string]bool{"personal": true}
	for _, p := range m.Projects {
		for _, ref := range p.WhatsApp {
			a := waAccountOf(ref.Account)
			if !whatsapp.ValidAccount(a) {
				return nil, errors.New("invalid account configuration")
			}
			set[a] = true
		}
	}
	result := make([]string, 0, len(set))
	for a := range set {
		result = append(result, a)
	}
	sort.Strings(result)
	return result, nil
}

func resolveVoiceChat(source voicesSource, accounts []string, name string) (whatsapp.Chat, error) {
	var candidates []whatsapp.Chat
	needle := strings.ToLower(strings.TrimSpace(name))
	if needle == "" {
		return whatsapp.Chat{}, errors.New("enter a chat name")
	}
	seen := map[string]bool{}
	for _, account := range accounts {
		rows, err := source.Chats(account, name)
		if err != nil {
			if errors.Is(err, whatsapp.ErrChatListInvalid) {
				return whatsapp.Chat{}, whatsapp.ErrChatListInvalid
			}
			return whatsapp.Chat{}, errors.New("chat search unavailable")
		}
		if len(rows) >= 100 {
			return whatsapp.Chat{}, errors.New("chat search is too broad")
		}
		for _, row := range rows {
			if row.JID == "" || !strings.Contains(strings.ToLower(row.Name), needle) {
				continue
			}
			row.Account = account
			k := account + "\x00" + row.JID
			if !seen[k] {
				seen[k] = true
				candidates = append(candidates, row)
			}
		}
	}
	if len(candidates) == 0 {
		return whatsapp.Chat{}, errors.New("chat not found")
	}
	if len(candidates) > 1 {
		return whatsapp.Chat{}, errors.New("chat name is ambiguous; add account or more of the name")
	}
	return candidates[0], nil
}

func usablePostboxRaw(text *string) bool {
	if text == nil {
		return false
	}
	s := strings.TrimSpace(*text)
	if s == "" || strings.HasPrefix(s, "1.") || strings.HasPrefix(s, "1)") || strings.HasPrefix(strings.ToLower(s), "gist") {
		return false
	}
	return true
}

func cmdWAVoices(args []string) {
	root, err := voiceCacheDir()
	if err != nil {
		fatal("voice cache unavailable")
	}
	if err = runWAVoices(args, liveVoicesSource{}, root, defaultConfigFile("triage-channels.json"), os.Stdout, os.Stderr); err != nil {
		fatal("%v", err)
	}
}

func runWAVoices(args []string, source voicesSource, root, mappingPath string, out, diagnostics io.Writer) error {
	fs := flag.NewFlagSet("whatsapp voices", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	account := fs.String("account", "", "account")
	direction := fs.String("direction", "both", "direction")
	limit := fs.Int("limit", 5, "limit")
	flags, rest := splitFlagsPositional(args, valueFlags)
	if fs.Parse(flags) != nil || len(rest) != 1 || strings.TrimSpace(rest[0]) == "" || *limit < 1 || *limit > 5 || (*direction != "both" && *direction != "sent" && *direction != "received") {
		return errors.New("use voices <chat> [--account name] [--direction sent|received|both] [--limit 1-5]")
	}
	name := strings.TrimSpace(rest[0])
	fallback := func(resolved *whatsapp.Chat) error {
		snap, err := readVoiceSnapshot(root, name, *account, *direction, *limit)
		if err != nil {
			return errors.New("voice notes unavailable; try again when connected")
		}
		if resolved != nil && (snap.ResolvedAccount != resolved.Account || snap.ChatID != resolved.Account+":"+resolved.JID) {
			return errors.New("voice notes unavailable; try again when connected")
		}
		if snap.AsOf != nil {
			fmt.Fprintf(diagnostics, "Showing saved notes; last sync %s.\n", snap.AsOf.UTC().Format(time.RFC3339))
		} else {
			fmt.Fprintln(diagnostics, "Showing saved notes; sync time unknown.")
		}
		fmt.Fprintln(diagnostics, "Newer messages may exist.")
		printVoiceSnapshot(out, snap)
		return nil
	}
	accounts, err := voiceAccounts(mappingPath, *account)
	if err != nil {
		return err
	}
	chat, err := resolveVoiceChat(source, accounts, name)
	if err != nil {
		if err.Error() == "chat search unavailable" {
			return fallback(nil)
		}
		return err
	}
	result, err := selectVoiceMessages(accountVoiceReader{source, chat.Account}, chat.JID, *limit, *direction)
	if err != nil {
		if errors.Is(err, errVoiceHistoryUnavailable) {
			return fallback(&chat)
		}
		return err
	}
	snap := voiceSnapshot{Name: name, Account: *account, ResolvedAccount: chat.Account, ChatID: chat.Account + ":" + chat.JID, Direction: *direction, Limit: *limit, AsOf: result.LastSyncAt, SavedAt: time.Now().UTC(), Voices: []cachedVoice{}}
	if len(result.Messages) == 0 {
		if result.LastSyncAt == nil {
			return errors.New("chat history sync time unavailable")
		}
		if err := saveVoiceSnapshot(root, snap); err != nil {
			return errors.New("voice cache unavailable")
		}
		fmt.Fprintf(diagnostics, "Chat history last synced %s.\n", result.LastSyncAt.UTC().Format(time.RFC3339))
		fmt.Fprintln(out, "No saved voice notes in this chat.")
		return nil
	}
	request := laptopVoiceRequest{Account: chat.Account, Chat: chat.JID, Messages: make([]laptopVoiceMessage, len(result.Messages))}
	for i, m := range result.Messages {
		request.Messages[i] = laptopVoiceMessage{ID: chat.Account + ":" + m.ID, FromMe: m.FromMe, Timestamp: m.Timestamp.UTC().Format(time.RFC3339Nano)}
	}
	items, err := source.Laptop(context.Background(), request)
	if err != nil {
		if errors.Is(err, errVoiceLaptopUnavailable) {
			return fallback(&chat)
		}
		return errors.New("voice metadata unavailable")
	}
	if len(items) != len(result.Messages) {
		return errors.New("voice metadata unavailable")
	}
	voices := make([]cachedVoice, len(items))
	missing := laptopVoiceRequest{Account: chat.Account, Chat: chat.JID, Transcribe: true}
	for i, item := range items {
		if i > 0 && item.SourceAccount != items[0].SourceAccount {
			return errors.New("voice identity unavailable")
		}
		m := result.Messages[i]
		key := voiceIdentity{Provider: "whatsapp", ViewAccount: chat.Account, SourceAccount: item.SourceAccount, ChatID: chat.Account + ":" + chat.JID, MessageID: item.ID, AudioSHA: item.AudioSHA, Engine: voiceEngine, ModelSHA: voiceModelSHA}
		if !validVoiceIdentity(key) || item.ID != request.Messages[i].ID {
			return errors.New("voice identity unavailable")
		}
		if usablePostboxRaw(item.Raw) {
			key.Engine = postboxRawEngine
			key.ModelSHA = "unknown"
		}
		if cached, e := voiceReadCache(root, key); e == nil && cached.Timestamp.Equal(m.Timestamp) && cached.FromMe == m.FromMe {
			voices[i] = cached
			continue
		}
		sender := m.SenderName
		if m.FromMe {
			sender = "me"
		} else if strings.TrimSpace(sender) == "" {
			sender = "Unknown sender"
		}
		v := cachedVoice{Identity: key, Timestamp: m.Timestamp, Sender: sender, FromMe: m.FromMe}
		if usablePostboxRaw(item.Raw) {
			v.Text = strings.TrimSpace(*item.Raw)
			if e := voiceWriteCache(root, v); e != nil {
				return errors.New("voice cache unavailable")
			}
			voices[i] = v
			continue
		}
		voices[i] = v
		missing.Messages = append(missing.Messages, laptopVoiceMessage{ID: item.ID, FromMe: m.FromMe, Timestamp: m.Timestamp.UTC().Format(time.RFC3339Nano), AudioSHA: item.AudioSHA})
	}
	for _, msg := range missing.Messages {
		one := laptopVoiceRequest{Account: missing.Account, Chat: missing.Chat, Transcribe: true, Messages: []laptopVoiceMessage{msg}}
		generated, e := source.Laptop(context.Background(), one)
		if e != nil || len(generated) != 1 {
			return errors.New("could not transcribe every voice note")
		}
		item := generated[0]
		matched := false
		for i := range voices {
			if voices[i].Identity.MessageID != msg.ID {
				continue
			}
			if item.ID != msg.ID || item.Raw == nil || strings.TrimSpace(*item.Raw) == "" || item.AudioSHA != voices[i].Identity.AudioSHA || item.SourceAccount != voices[i].Identity.SourceAccount {
				return errors.New("could not transcribe every voice note")
			}
			voices[i].Text = strings.TrimSpace(*item.Raw)
			if e := voiceWriteCache(root, voices[i]); e != nil {
				return errors.New("voice cache unavailable")
			}
			matched = true
			break
		}
		if !matched {
			return errors.New("could not transcribe every voice note")
		}
	}

	snap.Voices = voices
	if err := saveVoiceSnapshot(root, snap); err != nil {
		return errors.New("voice cache unavailable")
	}
	if snap.AsOf == nil {
		fmt.Fprintln(diagnostics, "Sync time unknown; newer messages may exist.")
	} else {
		fmt.Fprintf(diagnostics, "Chat history last synced %s.\n", snap.AsOf.UTC().Format(time.RFC3339))
	}
	printVoiceSnapshot(out, snap)
	return nil
}

func printVoiceSnapshot(out io.Writer, s voiceSnapshot) {
	if len(s.Voices) == 0 {
		fmt.Fprintln(out, "No saved voice notes in this chat.")
		return
	}
	for _, v := range s.Voices {
		fmt.Fprintf(out, "%s  %s\n%s\n\n", v.Timestamp.UTC().Format(time.RFC3339), v.Sender, v.Text)
	}
}

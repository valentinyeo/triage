package whatsapp

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse time %q: %v", s, err)
	}
	return ts
}

func TestWacliArgs(t *testing.T) {
	cases := []struct {
		name    string
		account string
		mode    Mode
		args    []string
		want    []string
	}{
		{
			name:    "personal read uses default store",
			account: "personal",
			mode:    Read,
			args:    []string{"chats", "list"},
			want:    []string{"--json", "--read-only", "chats", "list"},
		},
		{
			name:    "empty account means personal",
			account: "",
			mode:    Read,
			args:    []string{"messages", "list"},
			want:    []string{"--json", "--read-only", "messages", "list"},
		},
		{
			name:    "business read gets its own store and --read-only",
			account: "business",
			mode:    Read,
			args:    []string{"chats", "list", "--limit", "1"},
			want:    []string{"--json", "--store", ".local/state/wacli-business", "--read-only", "chats", "list", "--limit", "1"},
		},
		{
			name:    "named account read",
			account: "secondary",
			mode:    Read,
			args:    []string{"auth", "status"},
			want:    []string{"--json", "--store", ".local/state/wacli-secondary", "--read-only", "auth", "status"},
		},
		{
			name:    "business send waits for the lock, never read-only",
			account: "business",
			mode:    Send,
			args:    []string{"send", "text", "--to", "1234567@s.whatsapp.net", "--message", "hi"},
			want:    []string{"--json", "--store", ".local/state/wacli-business", "--lock-wait", "30s", "send", "text", "--to", "1234567@s.whatsapp.net", "--message", "hi"},
		},
		{
			name:    "personal send waits for the lock, no store flag",
			account: "personal",
			mode:    Send,
			args:    []string{"send", "text"},
			want:    []string{"--json", "--lock-wait", "30s", "send", "text"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := wacliArgs(tc.account, tc.mode, tc.args)
			if err != nil {
				t.Fatalf("wacliArgs(%q): %v", tc.account, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("wacliArgs(%q, %d, %v) =\n  %v\nwant\n  %v", tc.account, tc.mode, tc.args, got, tc.want)
			}
		})
	}
}

func TestWacliArgsInvalidAccount(t *testing.T) {
	for _, bad := range []string{"Personal", "with space", "under_score", "a/b", ".."} {
		if _, err := wacliArgs(bad, Read, []string{"chats", "list"}); err == nil {
			t.Errorf("wacliArgs(%q): expected an error for an invalid account name", bad)
		} else {
			t.Logf("%q -> %v", bad, err)
		}
	}
	if _, err := wacliArgs("", Send, []string{"send", "text"}); err != nil {
		t.Errorf("wacliArgs(\"\"): %v", err)
	}
}

func fakeWacli(t *testing.T, payload string) *Client {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "wacli")
	script := "#!/bin/sh\nexit 3\n"
	if payload != "" {
		payloadPath := filepath.Join(t.TempDir(), "messages.json")
		if err := os.WriteFile(payloadPath, []byte(payload), 0o644); err != nil {
			t.Fatal(err)
		}
		script = "#!/bin/sh\ncat '" + payloadPath + "'\n"
	}
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Client{Bin: bin, Account: "fixture", Timeout: 10 * time.Second}
}

func TestParseMessagesReactionRows(t *testing.T) {
	raw := []byte(`{"success":true,"data":{"messages":[
		{"ChatJID":"1@s.whatsapp.net","MsgID":"T1","SenderJID":"1@s.whatsapp.net","SenderName":"Sam","Timestamp":"2026-10-01T09:00:00Z","Text":"ship it"},
		{"ChatJID":"1@s.whatsapp.net","MsgID":"R1","SenderJID":"2@s.whatsapp.net","SenderName":"Alex Morgan","FromMe":true,"Timestamp":"2026-10-01T09:05:00Z","Text":"","ReactionToID":"T1","ReactionEmoji":"✅"}
	]}}`)
	msgs, err := parseMessages(raw)
	if err != nil {
		t.Fatalf("parseMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2", len(msgs))
	}
	target, reaction := msgs[0], msgs[1]
	if target.IsReaction() {
		t.Errorf("plain message flagged as reaction")
	}
	if !reaction.IsReaction() || reaction.ReactionToID != "T1" || reaction.ReactionEmoji != "✅" {
		t.Errorf("reaction row parsed wrong: %+v", reaction)
	}
	if reaction.SenderName != "Alex Morgan" || !reaction.FromMe {
		t.Errorf("reaction row sender parsed wrong: %+v", reaction)
	}
	if got := reaction.SenderDisplay(); got != "me" {
		t.Errorf("FromMe SenderDisplay = %q, want me", got)
	}
	if got := target.SenderDisplay(); got != "Sam" {
		t.Errorf("SenderDisplay = %q, want Sam", got)
	}
}

func TestAttachReactionsTargetInRows(t *testing.T) {
	c := fakeWacli(t, "")
	chat := "1@s.whatsapp.net"
	rows := []Message{
		{ID: "T1", ChatJID: chat, SenderJID: "1@s.whatsapp.net", SenderName: "Sam", Text: "ship it", Timestamp: mustTime(t, "2026-10-01T09:00:00Z")},
		{ID: "R1", ChatJID: chat, SenderJID: "1@s.whatsapp.net", SenderName: "Sam", ReactionToID: "T1", ReactionEmoji: "✅", Timestamp: mustTime(t, "2026-10-01T09:05:00Z")},
	}
	out := c.AttachReactions(rows, nil)
	if out[1].ReactionToText != "ship it" {
		t.Errorf("reaction row ReactionToText = %q, want target text", out[1].ReactionToText)
	}
	want := []Reaction{{Emoji: "✅", Sender: "Sam", FromMe: false, TS: rows[1].Timestamp}}
	if !reflect.DeepEqual(out[0].Reactions, want) {
		t.Errorf("target Reactions = %+v, want %+v", out[0].Reactions, want)
	}
}

func TestAttachReactionsFetchesMissingTarget(t *testing.T) {
	store := `{"success":true,"data":{"messages":[
		{"ChatJID":"1@s.whatsapp.net","MsgID":"OLD","SenderJID":"1@s.whatsapp.net","SenderName":"Sam","Timestamp":"2026-09-01T09:00:00Z","Text":"yesterday's plan"},
		{"ChatJID":"1@s.whatsapp.net","MsgID":"R1","SenderJID":"2@s.whatsapp.net","FromMe":true,"Timestamp":"2026-10-01T09:05:00Z","ReactionToID":"OLD","ReactionEmoji":"✅"}
	]}}`
	c := fakeWacli(t, store)
	chat := "1@s.whatsapp.net"
	rows := []Message{
		{ID: "R1", ChatJID: chat, FromMe: true, ReactionToID: "OLD", ReactionEmoji: "✅", Timestamp: mustTime(t, "2026-10-01T09:05:00Z")},
		{ID: "R2", ChatJID: chat, FromMe: true, ReactionToID: "GONE", ReactionEmoji: "👍", Timestamp: mustTime(t, "2026-10-01T09:06:00Z")},
	}
	out := c.AttachReactions(rows, nil)
	if out[0].ReactionToText != "yesterday's plan" {
		t.Errorf("fetched target text = %q, want yesterday's plan", out[0].ReactionToText)
	}
	if out[1].ReactionToText != "" {
		t.Errorf("unfindable target should keep empty ReactionToText, got %q", out[1].ReactionToText)
	}
}

func TestAttachReactionsFromExtraAndRemoval(t *testing.T) {
	c := fakeWacli(t, "")
	chat := "1@s.whatsapp.net"
	rows := []Message{
		{ID: "T1", ChatJID: chat, SenderJID: "1@s.whatsapp.net", Text: "hi", Timestamp: mustTime(t, "2026-10-01T09:00:00Z")},
	}
	extra := []Message{
		{ID: "R1", ChatJID: chat, SenderJID: "sam", SenderName: "Sam", ReactionToID: "T1", ReactionEmoji: "✅", Timestamp: mustTime(t, "2026-10-01T09:01:00Z")},
		{ID: "R2", ChatJID: chat, SenderJID: "sam", SenderName: "Sam", ReactionToID: "T1", Timestamp: mustTime(t, "2026-10-01T09:02:00Z")},
		{ID: "R3", ChatJID: chat, SenderJID: "owner", FromMe: true, ReactionToID: "T1", ReactionEmoji: "👍", Timestamp: mustTime(t, "2026-10-01T09:03:00Z")},
	}
	out := c.AttachReactions(rows, extra)
	want := []Reaction{{Emoji: "👍", Sender: "me", FromMe: true, TS: extra[2].Timestamp}}
	if !reflect.DeepEqual(out[0].Reactions, want) {
		t.Errorf("target Reactions = %+v, want %+v (removal must cancel Sam's ✅)", out[0].Reactions, want)
	}
}

func TestAttachReactionsOrderedByTime(t *testing.T) {
	c := fakeWacli(t, "")
	chat := "1@s.whatsapp.net"
	rows := []Message{
		{ID: "T1", ChatJID: chat, SenderJID: "1@s.whatsapp.net", Text: "hi", Timestamp: mustTime(t, "2026-10-01T09:00:00Z")},
	}
	extra := []Message{
		{ID: "R2", ChatJID: chat, SenderJID: "owner", FromMe: true, ReactionToID: "T1", ReactionEmoji: "👍", Timestamp: mustTime(t, "2026-10-01T09:03:00Z")},
		{ID: "R1", ChatJID: chat, SenderJID: "sam", SenderName: "Sam", ReactionToID: "T1", ReactionEmoji: "✅", Timestamp: mustTime(t, "2026-10-01T09:01:00Z")},
	}
	out := c.AttachReactions(rows, extra)
	if len(out[0].Reactions) != 2 {
		t.Fatalf("got %d reactions, want 2", len(out[0].Reactions))
	}
	if out[0].Reactions[0].Sender != "Sam" || out[0].Reactions[1].Sender != "me" {
		t.Errorf("reactions not in time order: %+v", out[0].Reactions)
	}
}

func TestStorePath(t *testing.T) {
	root := "/home/user/.local/state"
	cases := []struct {
		account string
		want    string
	}{
		{"personal", root + "/wacli"},
		{"", root + "/wacli"},
		{"business", root + "/wacli-business"},
		{"secondary", root + "/wacli-secondary"},
	}
	for _, tc := range cases {
		got, err := StorePath(root, tc.account)
		if err != nil {
			t.Fatalf("StorePath(%q): %v", tc.account, err)
		}
		if got != tc.want {
			t.Errorf("StorePath(%q) = %q, want %q", tc.account, got, tc.want)
		}
	}
	for _, bad := range []string{"Personal", "with space", "a/b", ".."} {
		if _, err := StorePath(root, bad); err == nil {
			t.Errorf("StorePath(%q): expected an error", bad)
		}
	}
}

func TestArgs(t *testing.T) {
	store := "/home/user/.local/state/wacli-business"
	got := Args(store, Read, []string{"chats", "list", "--limit", "1"})
	want := []string{"--json", "--store", store, "--read-only", "chats", "list", "--limit", "1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Args(read) = %v, want %v", got, want)
	}
	got = Args(store, Send, []string{"send", "text"})
	want = []string{"--json", "--store", store, "--lock-wait", "30s", "send", "text"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Args(send) = %v, want %v", got, want)
	}
}

func TestUnwrap(t *testing.T) {
	data, err := Unwrap([]byte(`{"success":true,"data":[{"jid":"a"}],"error":null}`))
	if err != nil {
		t.Fatalf("Unwrap: %v", err)
	}
	if string(data) != `[{"jid":"a"}]` {
		t.Errorf("Unwrap data = %s", data)
	}
	if _, err := Unwrap([]byte(`{"success":false,"error":"boom"}`)); err == nil {
		t.Errorf("Unwrap: expected an error for a failed envelope")
	}
	empty, err := Unwrap([]byte(`{"success":true,"data":null,"error":null}`))
	if err != nil || string(empty) != "[]" {
		t.Errorf("Unwrap(null) = %s, %v; want [] and no error", empty, err)
	}
}

func TestChatsDistinguishesInvalidResponseFromUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
	}{
		{"malformed", `{"success":true,"data":`},
		{"missing timestamp", `{"success":true,"data":[{"jid":"fixture","unread_count":0}]}`},
		{"missing unread count", `{"success":true,"data":[{"jid":"fixture","last_message_ts":"2026-01-01T00:00:00Z"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fakeWacli(t, tc.payload).Chats(100, "Fixture")
			if !errors.Is(err, ErrChatListInvalid) || err.Error() != "invalid chat list" {
				t.Fatalf("invalid response: %v", err)
			}
		})
	}
	_, err := fakeWacli(t, "").Chats(100, "Fixture")
	if err == nil || errors.Is(err, ErrChatListInvalid) {
		t.Fatalf("command failure: %v", err)
	}
}

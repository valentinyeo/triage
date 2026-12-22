package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

type fakeVoicesSource struct {
	chats         []whatsapp.Chat
	pages         map[string]whatsapp.MessagePage
	offline       bool
	laptopOffline bool
	inference     int
	queries       int
	laptopCalls   int
	raw           *string
	badHash       bool
	failInference bool
	pageErr       error
	chatErr       error
}

func (f *fakeVoicesSource) Chats(account, query string) ([]whatsapp.Chat, error) {
	f.queries++
	if f.chatErr != nil {
		return nil, f.chatErr
	}
	if f.offline {
		return nil, errors.New("secret")
	}
	var out []whatsapp.Chat
	for _, c := range f.chats {
		if c.Account == account {
			out = append(out, c)
		}
	}
	return out, nil
}
func (f *fakeVoicesSource) MessagesPage(_ string, _ string, _ int, cursor string) (whatsapp.MessagePage, error) {
	if f.pageErr != nil {
		return whatsapp.MessagePage{}, f.pageErr
	}
	if f.offline {
		return whatsapp.MessagePage{}, errors.New("secret")
	}
	v, ok := f.pages[cursor]
	if !ok {
		return whatsapp.MessagePage{}, errors.New("missing")
	}
	return v, nil
}
func (f *fakeVoicesSource) Laptop(_ context.Context, r laptopVoiceRequest) ([]laptopVoiceItem, error) {
	f.laptopCalls++
	if f.laptopOffline {
		return nil, errVoiceLaptopUnavailable
	}
	if r.Transcribe {
		f.inference++
		if f.failInference {
			return nil, errors.New("private failure")
		}
	}
	out := make([]laptopVoiceItem, len(r.Messages))
	for i, m := range r.Messages {
		text := f.raw
		if r.Transcribe {
			s := "synthetic words " + m.ID
			text = &s
		}
		hash := strings.Repeat("a", 64)
		if f.badHash {
			hash = "bad"
		}
		out[i] = laptopVoiceItem{ID: m.ID, SourceAccount: "aaaaaaaaaaaaaaaa", AudioSHA: hash, Raw: text}
	}
	return out, nil
}
func TestVoicesCommandCachesAndWorksOffline(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f := &fakeVoicesSource{chats: []whatsapp.Chat{{Name: "Fixture", JID: "chat", Account: "personal"}}, pages: map[string]whatsapp.MessagePage{"": {Messages: []whatsapp.Message{{ID: "id", ChatJID: "chat", FromMe: true, MediaType: "audio", Timestamp: ts}}, LastSyncAt: &ts}}}
	root := t.TempDir()
	args := []string{"Fixture", "--account", "personal", "--direction", "sent"}
	var out, diag bytes.Buffer
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "synthetic words") || f.inference != 1 {
		t.Fatal("initial transcription missing")
	}
	out.Reset()
	diag.Reset()
	queries, laptopCalls := f.queries, f.laptopCalls
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err != nil || f.inference != 1 || f.queries <= queries || f.laptopCalls <= laptopCalls {
		t.Fatal("cache did not avoid inference")
	}
	f.offline = true
	out.Reset()
	diag.Reset()
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err != nil || !strings.Contains(out.String(), "synthetic words") || !strings.Contains(diag.String(), "saved") || f.inference != 1 {
		t.Fatal("offline cache failed")
	}
}
func TestVoicesRejectsAmbiguousAndSanitizesFailures(t *testing.T) {
	f := &fakeVoicesSource{chats: []whatsapp.Chat{{Name: "Fixture A", JID: "one", Account: "personal"}, {Name: "Fixture B", JID: "two", Account: "personal"}}}
	var out, diag bytes.Buffer
	err := runWAVoices([]string{"Fixture", "--account", "personal"}, f, t.TempDir(), "unused", &out, &diag)
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatal("ambiguity accepted")
	}
	f.offline = true
	err = runWAVoices([]string{"Fixture", "--account", "personal"}, f, t.TempDir(), "unused", &out, &diag)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("failure leaked")
	}
}
func TestVoicesDispatchEmpty(t *testing.T) {
	if os.Getenv("TRIAGE_VOICE_DISPATCH_HELPER") == "1" {
		os.Args = []string{"triage-cli", "whatsapp", "voices", "Fixture", "--account", "personal"}
		main()
		return
	}
	dir := t.TempDir()
	script := `#!/bin/sh
case "$*" in
  *"chats list"*) echo '{"success":true,"data":{"chats":[{"JID":"fixture@s.whatsapp.net","Name":"Fixture","last_message_ts":"2026-01-01T00:00:00Z","unread_count":0}]}}' ;;
  *"messages list"*) printf '{"success":true,"data":{"messages":[],"page":{"has_more":false},"source":{"last_sync_at":"%s"}}}\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "wacli"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestVoicesDispatchEmpty$")
	cmd.Env = append(os.Environ(), "TRIAGE_VOICE_DISPATCH_HELPER=1", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "XDG_CACHE_HOME="+dir)
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "No saved voice notes in this chat.") {
		t.Fatalf("dispatch failed: %v %s", err, output)
	}
}

func TestVoiceRawSidecarAndSummaryHandling(t *testing.T) {
	ts := time.Now().UTC()
	msg := whatsapp.Message{ID: "id", ChatJID: "chat", MediaType: "audio", Timestamp: ts}
	for _, tc := range []struct {
		name, raw     string
		wantInference int
	}{{"raw", "direct words", 0}, {"summary", "1. Condensed summary", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.raw
			f := &fakeVoicesSource{raw: &r, chats: []whatsapp.Chat{{Name: "Fixture", JID: "chat", Account: "personal"}}, pages: map[string]whatsapp.MessagePage{"": {Messages: []whatsapp.Message{msg}, LastSyncAt: &ts}}}
			var out, diag bytes.Buffer
			if err := runWAVoices([]string{"Fixture", "--account", "personal"}, f, t.TempDir(), "unused", &out, &diag); err != nil {
				t.Fatal(err)
			}
			if f.inference != tc.wantInference || (tc.name == "summary" && strings.Contains(out.String(), "Condensed")) {
				t.Fatal("sidecar classification failed")
			}
		})
	}
}
func TestVoiceFailureNeverPrintsPartialText(t *testing.T) {
	ts := time.Now().UTC()
	msg := whatsapp.Message{ID: "id", ChatJID: "chat", MediaType: "audio", Timestamp: ts}
	f := &fakeVoicesSource{failInference: true, chats: []whatsapp.Chat{{Name: "Fixture", JID: "chat", Account: "personal"}}, pages: map[string]whatsapp.MessagePage{"": {Messages: []whatsapp.Message{msg}, LastSyncAt: &ts}}}
	var out, diag bytes.Buffer
	err := runWAVoices([]string{"Fixture", "--account", "personal"}, f, t.TempDir(), "unused", &out, &diag)
	if err == nil || out.Len() != 0 || strings.Contains(err.Error(), "private") {
		t.Fatal("partial result or diagnostic leaked")
	}
	f.failInference = false
	f.badHash = true
	err = runWAVoices([]string{"Fixture", "--account", "personal"}, f, t.TempDir(), "unused", &out, &diag)
	if err == nil || out.Len() != 0 {
		t.Fatal("bad audio identity accepted")
	}
}
func TestVoiceEmptyHistoryWithOldSync(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f := &fakeVoicesSource{chats: []whatsapp.Chat{{Name: "Fixture", JID: "chat", Account: "personal"}}, pages: map[string]whatsapp.MessagePage{"": {Messages: []whatsapp.Message{}, LastSyncAt: &ts}}}
	var out, diag bytes.Buffer
	if err := runWAVoices([]string{"Fixture", "--account", "personal"}, f, t.TempDir(), "unused", &out, &diag); err != nil || out.String() != "No saved voice notes in this chat.\n" || !strings.Contains(diag.String(), ts.Format(time.RFC3339)) {
		t.Fatal("old synced empty history should be reported as saved")
	}
	f.pages[""] = whatsapp.MessagePage{Messages: []whatsapp.Message{}}
	out.Reset()
	diag.Reset()
	if err := runWAVoices([]string{"Fixture", "--account", "personal"}, f, t.TempDir(), "unused", &out, &diag); err == nil || out.Len() != 0 {
		t.Fatal("missing sync metadata accepted")
	}
}

func TestVoiceResolutionDoesNotGuessBetweenAccounts(t *testing.T) {
	f := &fakeVoicesSource{chats: []whatsapp.Chat{{Name: "Fixture", JID: "same", Account: "personal"}, {Name: "Fixture", JID: "same", Account: "business"}}}
	if _, err := resolveVoiceChat(f, []string{"personal", "business"}, "Fixture"); err == nil {
		t.Fatal("cross-account ambiguity accepted")
	}
	chat, err := resolveVoiceChat(f, []string{"business"}, "Fixture")
	if err != nil || chat.Account != "business" {
		t.Fatal("explicit account failed")
	}
}

func TestOnlineSelectionFindsNewVoiceAndReusesCachedRaw(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	old := whatsapp.Message{ID: "old", ChatJID: "chat", MediaType: "audio", FromMe: true, Timestamp: ts}
	newer := whatsapp.Message{ID: "new", ChatJID: "chat", MediaType: "audio", FromMe: true, Timestamp: ts.Add(time.Minute)}
	f := &fakeVoicesSource{chats: []whatsapp.Chat{{Name: "Fixture", JID: "chat", Account: "personal"}}, pages: map[string]whatsapp.MessagePage{"": {Messages: []whatsapp.Message{old}, LastSyncAt: &ts}}}
	root := t.TempDir()
	args := []string{"Fixture", "--account", "personal"}
	var out, diag bytes.Buffer
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err != nil || f.inference != 1 {
		t.Fatal("first request failed")
	}
	f.pages[""] = whatsapp.MessagePage{Messages: []whatsapp.Message{newer, old}, LastSyncAt: &ts}
	out.Reset()
	diag.Reset()
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err != nil || f.inference != 2 || !strings.Contains(out.String(), "synthetic words personal:new") || !strings.Contains(out.String(), "synthetic words personal:old") {
		t.Fatal("new selection or raw reuse failed")
	}
	out.Reset()
	diag.Reset()
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err != nil || f.inference != 2 {
		t.Fatal("online cached selection invoked speech")
	}
}

func TestCachedSelectionDoesNotHideAmbiguityOrMissingChat(t *testing.T) {
	ts := time.Now().UTC()
	f := &fakeVoicesSource{chats: []whatsapp.Chat{{Name: "Fixture", JID: "chat", Account: "personal"}}, pages: map[string]whatsapp.MessagePage{"": {Messages: []whatsapp.Message{{ID: "id", ChatJID: "chat", MediaType: "audio", Timestamp: ts}}, LastSyncAt: &ts}}}
	root := t.TempDir()
	args := []string{"Fixture", "--account", "personal"}
	var out, diag bytes.Buffer
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err != nil {
		t.Fatal(err)
	}
	f.chats = append(f.chats, whatsapp.Chat{Name: "Fixture other", JID: "other", Account: "personal"})
	out.Reset()
	diag.Reset()
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err == nil || !strings.Contains(err.Error(), "ambiguous") || out.Len() != 0 {
		t.Fatal("cache hid ambiguous match")
	}
	f.chats = nil
	out.Reset()
	diag.Reset()
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err == nil || !strings.Contains(err.Error(), "not found") || out.Len() != 0 {
		t.Fatal("cache hid missing chat")
	}
}

func TestOfflineFallbackRejectsDifferentResolvedChat(t *testing.T) {
	ts := time.Now().UTC()
	f := &fakeVoicesSource{chats: []whatsapp.Chat{{Name: "Fixture", JID: "chat", Account: "personal"}}, pages: map[string]whatsapp.MessagePage{"": {Messages: []whatsapp.Message{{ID: "id", ChatJID: "chat", MediaType: "audio", Timestamp: ts}}, LastSyncAt: &ts}}}
	root := t.TempDir()
	args := []string{"Fixture", "--account", "personal"}
	var out, diag bytes.Buffer
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err != nil {
		t.Fatal(err)
	}
	f.chats = []whatsapp.Chat{{Name: "Fixture", JID: "other", Account: "personal"}}
	f.pages = nil
	out.Reset()
	diag.Reset()
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err == nil || out.Len() != 0 {
		t.Fatal("cached transcript crossed chats")
	}
}

func TestInvalidPageMetadataDoesNotUseOfflineSnapshot(t *testing.T) {
	ts := time.Now().UTC()
	f := &fakeVoicesSource{chats: []whatsapp.Chat{{Name: "Fixture", JID: "chat", Account: "personal"}}, pages: map[string]whatsapp.MessagePage{"": {Messages: []whatsapp.Message{{ID: "id", ChatJID: "chat", MediaType: "audio", Timestamp: ts}}, LastSyncAt: &ts}}}
	root := t.TempDir()
	args := []string{"Fixture", "--account", "personal"}
	var out, diag bytes.Buffer
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err != nil {
		t.Fatal(err)
	}
	f.pageErr = whatsapp.ErrMessagePageInvalid
	out.Reset()
	diag.Reset()
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err == nil || out.Len() != 0 {
		t.Fatal("invalid metadata used offline snapshot")
	}
	f.pageErr = nil
	f.laptopOffline = true
	out.Reset()
	diag.Reset()
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err != nil || !strings.Contains(diag.String(), "saved") {
		t.Fatal("offline laptop did not use snapshot")
	}
}

func TestInvalidChatMetadataDoesNotUseOfflineSnapshot(t *testing.T) {
	ts := time.Now().UTC()
	f := &fakeVoicesSource{chats: []whatsapp.Chat{{Name: "Fixture", JID: "chat", Account: "personal"}}, pages: map[string]whatsapp.MessagePage{"": {Messages: []whatsapp.Message{{ID: "id", ChatJID: "chat", MediaType: "audio", Timestamp: ts}}, LastSyncAt: &ts}}}
	root := t.TempDir()
	args := []string{"Fixture", "--account", "personal"}
	var out, diag bytes.Buffer
	if err := runWAVoices(args, f, root, "unused", &out, &diag); err != nil {
		t.Fatal(err)
	}
	f.chatErr = whatsapp.ErrChatListInvalid
	out.Reset()
	diag.Reset()
	if err := runWAVoices(args, f, root, "unused", &out, &diag); !errors.Is(err, whatsapp.ErrChatListInvalid) || out.Len() != 0 || diag.Len() != 0 {
		t.Fatal("invalid chat metadata used offline snapshot")
	}
}

package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

func TestBridgeListContract(t *testing.T) {
	for _, tc := range []struct {
		path    string
		payload string
		missing string
	}{
		{"/v1/chats?account=business", `[{"jid":"111@s.whatsapp.net","LastMessageTS":"2026-01-01T00:00:00Z","UnreadCount":1}]`, "last_message_ts"},
		{"/v1/chats?account=business", `[{"jid":"111@s.whatsapp.net","last_message_ts":null}]`, "unread_count"},
		{"/v1/messages?account=business&chat=111@s.whatsapp.net", `{"messages":[{"MsgID":"FAKE","ChatJID":"111@s.whatsapp.net"}]}`, "Timestamp"},
	} {
		t.Run(tc.missing, func(t *testing.T) {
			_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
				return envOK(tc.payload), nil
			})
			status, body := getJSON(t, srv, readToken, tc.path)
			if status != http.StatusBadGateway || !strings.Contains(string(body), tc.missing) {
				t.Fatalf("status=%d body=%s, want 502 naming %s", status, body, tc.missing)
			}
		})
	}
}

func TestPollListContract(t *testing.T) {
	b, _, _, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		return envOK(`[{"jid":"111@s.whatsapp.net","last_message_ts":"2026-01-01T00:00:00Z"}]`), nil
	})
	b.pollAccount("business")
	b.pollMu.Lock()
	defer b.pollMu.Unlock()
	if !strings.Contains(b.pollErr["business"], "unread_count") {
		t.Fatalf("poll error = %q, want missing unread_count", b.pollErr["business"])
	}
	if _, ok := b.lastChat["business"]; ok {
		t.Fatal("invalid list must not establish a baseline")
	}
}

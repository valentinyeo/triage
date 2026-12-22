package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

func TestArchiveStoreTimeoutPause(t *testing.T) {
	for _, tc := range []struct {
		name       string
		firstErr   error
		retryErr   error
		noPauser   bool
		wantStatus int
		wantCalls  int32
		wantPauses int
	}{
		{
			name: "timeout-retries-while-paused", firstErr: fmt.Errorf("wacli chats archive: %w", errTimedOut),
			wantStatus: http.StatusOK, wantCalls: 2, wantPauses: 1,
		},
		{
			name: "other-error-does-not-pause", firstErr: errors.New("wacli chats archive: exit status 1"),
			wantStatus: http.StatusBadGateway, wantCalls: 1,
		},
		{
			name: "timeout-text-without-sentinel-does-not-pause", firstErr: errors.New("wacli chats archive: timed out"),
			wantStatus: http.StatusBadGateway, wantCalls: 1,
		},
		{
			name: "timeout-without-pauser", firstErr: fmt.Errorf("wacli chats archive: %w", errTimedOut), noPauser: true,
			wantStatus: http.StatusBadGateway, wantCalls: 1,
		},
		{
			name: "retry-failure-restarts-sync", firstErr: fmt.Errorf("wacli chats archive: %w", errTimedOut), retryErr: errors.New("archive failed"),
			wantStatus: http.StatusBadGateway, wantCalls: 2, wantPauses: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var paused atomic.Bool
			b, _, srv, _ := testBridgeWithTemplate(t, "sync@%s.service", func(mode whatsapp.Mode, args []string) (string, error) {
				if mode != whatsapp.Send || len(args) < 2 || args[0] != "chats" || args[1] != "archive" {
					return envOK(`null`), nil
				}
				if calls.Add(1) == 1 {
					return "", tc.firstErr
				}
				if !paused.Load() {
					return "", errors.New("retry ran without paused sync")
				}
				return envOK(`{"ok":true}`), tc.retryErr
			})
			units := &fakeUnits{
				onStop:  func(string) { paused.Store(true) },
				onStart: func(string) { paused.Store(false) },
			}
			b.pauser.units = units
			b.pauser.batchWait = 0
			if tc.noPauser {
				b.pauser = nil
			}
			account := b.accounts()[0]
			body := mustJSONBytes(t, chatRequest{Account: account, Chat: t.Name(), Archived: true})
			status, response := postJSON(t, srv, sendToken, "/v1/archive", string(body))
			if status != tc.wantStatus {
				t.Fatalf("archive status = %d, want %d: %s", status, tc.wantStatus, response)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("archive calls = %d, want %d", got, tc.wantCalls)
			}
			if tc.wantPauses > 0 && !waitFor(t, func() bool {
				stops, starts := units.counts()
				return stops == tc.wantPauses && starts == tc.wantPauses
			}) {
				t.Fatal("sync unit did not stop and restart")
			}
			units.mu.Lock()
			defer units.mu.Unlock()
			if len(units.stops) != tc.wantPauses || len(units.starts) != tc.wantPauses {
				t.Fatalf("stop/start calls = %d/%d, want %d/%d", len(units.stops), len(units.starts), tc.wantPauses, tc.wantPauses)
			}
			if tc.wantPauses > 0 {
				unit, err := storeUnitName(b.pauser.template, account)
				if err != nil || units.stops[0] != unit || units.starts[0] != unit {
					t.Fatal("stop/start targeted the wrong sync unit")
				}
			}
		})
	}
}

const groupRefusalStderr = `wacli send text: exit status 1 (stderr: {"success":false,"data":null,"error":"failed to get group members: you're not participating in that group"})`

func TestSendGroupRefusalIsForbiddenAndRetryable(t *testing.T) {
	for _, tc := range []struct {
		name, path, body, sub, kind string
		stdout                      string
		err                         error
	}{
		{
			name: "send-stderr", path: "/v1/send", sub: "text", kind: kindSend,
			body: `{"account":"business","chat":"business:120363000000000001@g.us","text":"hello","client_id":"refused-1"}`,
			err:  errors.New(groupRefusalStderr),
		},
		{
			name: "send-envelope", path: "/v1/send", sub: "text", kind: kindSend,
			body:   `{"account":"business","chat":"business:120363000000000001@g.us","text":"hello","client_id":"refused-2"}`,
			stdout: envErr("failed to get group members: You're Not Participating In That Group"),
		},
		{
			name: "react", path: "/v1/react", sub: "react", kind: kindReact,
			body: `{"account":"business","chat":"business:120363000000000001@g.us","msg":"business:M1","emoji":"x","client_id":"refused-3"}`,
			err:  errors.New(strings.Replace(groupRefusalStderr, "send text", "send react", 1)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			b, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
				if mode == whatsapp.Send && len(args) >= 2 && args[0] == "send" && args[1] == tc.sub {
					calls.Add(1)
					return tc.stdout, tc.err
				}
				return envOK(`null`), nil
			})
			for attempt := 1; attempt <= 2; attempt++ {
				status, resp := postJSON(t, srv, sendToken, tc.path, tc.body)
				if status != http.StatusForbidden {
					t.Fatalf("attempt %d status %d, want 403: %s", attempt, status, resp)
				}
				var res sendResult
				if err := json.Unmarshal(resp, &res); err != nil || res.Status != "error" || res.Error != "you are not a participant in that group" || res.ClientID == "" {
					t.Fatalf("attempt %d body = %s", attempt, resp)
				}
				for _, leak := range []string{"participating", "group members", "120363000000000001", "hello"} {
					if strings.Contains(string(resp), leak) {
						t.Errorf("attempt %d body leaks %q: %s", attempt, leak, resp)
					}
				}
			}
			if n := calls.Load(); n != 2 {
				t.Errorf("wacli %s ran %d times, want 2 (refusal must not lock client_id)", tc.sub, n)
			}
			for _, ev := range ringEvents(b) {
				if ev.Kind == tc.kind {
					t.Errorf("refused %s emitted a %s event", tc.name, ev.Kind)
				}
			}
			b.sends.mu.Lock()
			left := len(b.sends.saved)
			b.sends.mu.Unlock()
			if left != 0 {
				t.Errorf("refused send left %d stored client_ids", left)
			}
			if raw, err := os.ReadFile(b.sends.path); err == nil && strings.Contains(string(raw), "refused-") {
				t.Errorf("send log still records the refused client_id: %s", raw)
			}
		})
	}
}

func TestSendAmbiguousFailureStillLocksClientID(t *testing.T) {
	var calls atomic.Int32
	b, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "send" && args[1] == "text" {
			calls.Add(1)
			return "", errors.New(`wacli send text: exit status 1 (stderr: {"success":false,"data":null,"error":"connection lost"})`)
		}
		return envOK(`null`), nil
	})
	body := `{"account":"business","chat":"business:120363000000000001@g.us","text":"hello","client_id":"ambiguous-1"}`
	status, resp := postJSON(t, srv, sendToken, "/v1/send", body)
	if status != http.StatusBadGateway || strings.Contains(string(resp), "connection lost") {
		t.Fatalf("first send status %d, want 502 without stderr: %s", status, resp)
	}
	sends := 0
	for _, ev := range ringEvents(b) {
		if ev.Kind == kindSend {
			sends++
		}
	}
	if sends != 1 {
		t.Errorf("ambiguous failure emitted %d send events, want 1", sends)
	}
	status, resp = postJSON(t, srv, sendToken, "/v1/send", body)
	if status != http.StatusConflict {
		t.Fatalf("retry status %d, want 409: %s", status, resp)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("wacli send ran %d times, want 1", n)
	}
}

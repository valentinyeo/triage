package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

func deleteRow(id string, fromMe bool, sent time.Time) string {
	return envOK(fmt.Sprintf(`{"MsgID":%q,"ChatJID":"chatA@s.whatsapp.net","SenderJID":"15550100100@s.whatsapp.net","FromMe":%t,"Timestamp":%q}`, id, fromMe, sent.UTC().Format(time.RFC3339)))
}

func TestDeleteOwnMessageForEveryone(t *testing.T) {
	var deleteArgs []string
	calls := 0
	b, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		switch {
		case len(args) >= 2 && args[0] == "messages" && args[1] == "show":
			return deleteRow("MOWN", true, time.Now().Add(-time.Hour)), nil
		case mode == whatsapp.Send && len(args) >= 2 && args[0] == "messages" && args[1] == "delete":
			calls++
			deleteArgs = append([]string(nil), args...)
			return envOK(`{"revoked":true,"id":"REVOKE1"}`), nil
		}
		return envOK(`null`), nil
	})

	status, body := postJSON(t, srv, sendToken, "/v1/delete", `{"account":"business","chat":"business:chatA@s.whatsapp.net","msg":"business:MOWN","client_id":"delete-1"}`)
	if status != 200 {
		t.Fatalf("delete status %d: %s", status, body)
	}
	if got := strings.Join(deleteArgs, " "); got != "messages delete --chat chatA@s.whatsapp.net --id MOWN" {
		t.Errorf("delete args = %q", got)
	}
	var res sendResult
	if err := json.Unmarshal(body, &res); err != nil || res.Status != "deleted" || res.MsgID != "REVOKE1" || res.ClientID != "delete-1" {
		t.Errorf("delete body = %s", body)
	}
	kinds := map[string]int{}
	for _, ev := range ringEvents(b) {
		kinds[ev.Kind]++
	}
	if kinds[kindDelete] != 1 {
		t.Errorf("delete events = %v, want one", kinds)
	}

	status, body = postJSON(t, srv, sendToken, "/v1/delete", `{"account":"business","chat":"business:chatA@s.whatsapp.net","msg":"business:MOWN","client_id":"delete-1"}`)
	if status != 200 || len(body) == 0 {
		t.Fatalf("replayed delete status %d", status)
	}
	if calls != 1 {
		t.Errorf("delete called wacli %d times, want one retry to reuse the result", calls)
	}
}

func TestDeleteRefusesForeignOldAndDeletedMessages(t *testing.T) {
	for _, tc := range []struct{ name, row string }{
		{"foreign", deleteRow("MFOREIGN", false, time.Now().Add(-time.Hour))},
		{"old", deleteRow("MOLD", true, time.Now().Add(-61*time.Hour))},
		{"already revoked", envOK(`{"MsgID":"MREV","ChatJID":"chatA@s.whatsapp.net","FromMe":true,"Revoked":true,"Timestamp":"` + time.Now().Add(-time.Hour).UTC().Format(time.RFC3339) + `"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deleted []string
			_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
				if len(args) >= 2 && args[0] == "messages" && args[1] == "delete" {
					deleted = append(deleted, args...)
					return envOK(`{"revoked":true,"id":"X"}`), nil
				}
				return tc.row, nil
			})
			status, body := postJSON(t, srv, sendToken, "/v1/delete", `{"account":"business","chat":"business:chatA@s.whatsapp.net","msg":"business:M1","client_id":"delete-refused"}`)
			if status != 403 {
				t.Fatalf("status %d, want 403: %s", status, body)
			}
			if strings.Contains(string(body), "chatA") {
				t.Errorf("refusal leaks the chat: %s", body)
			}
			if len(deleted) != 0 {
				t.Errorf("refused delete still called wacli: %v", deleted)
			}
		})
	}
}

func TestDeleteSaysNotDeletableWhenWacliRefuses(t *testing.T) {
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if len(args) >= 2 && args[0] == "messages" && args[1] == "show" {
			return "", errors.New("wacli messages show failed")
		}
		return "", fmt.Errorf("wacli messages delete: %w", errors.New("message M1 was not sent by me"))
	})
	status, body := postJSON(t, srv, sendToken, "/v1/delete", `{"account":"business","chat":"business:chatA@s.whatsapp.net","msg":"business:M1","client_id":"delete-refuse-text"}`)
	if status != 403 || strings.Contains(string(body), "M1") {
		t.Fatalf("status %d body %s, want a 403 without the message id", status, body)
	}
}

func TestDeleteReportsUpstreamFailure(t *testing.T) {
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if len(args) >= 2 && args[0] == "messages" && args[1] == "show" {
			return "", errors.New("wacli messages show failed")
		}
		return "", errors.New("wacli messages delete: connection lost")
	})
	status, body := postJSON(t, srv, sendToken, "/v1/delete", `{"account":"business","chat":"business:chatA@s.whatsapp.net","msg":"business:M1","client_id":"delete-upstream"}`)
	if status != 502 {
		t.Fatalf("status %d, want 502: %s", status, body)
	}
}

func TestDeleteNeedsChatMessageAndClientID(t *testing.T) {
	_, _, srv, _ := testBridge(t, nil)
	for _, body := range []string{
		`{"chat":"business:chatA@s.whatsapp.net","msg":"M1"}`,
		`{"chat":"business:chatA@s.whatsapp.net","client_id":"c"}`,
		`{"msg":"M1","client_id":"c"}`,
	} {
		status, _ := postJSON(t, srv, sendToken, "/v1/delete", body)
		if status != 400 {
			t.Fatalf("body %s: status %d, want 400", body, status)
		}
	}
}

func TestDeleteNeedsTheSendScope(t *testing.T) {
	_, _, srv, _ := testBridge(t, nil)
	status, _ := postJSON(t, srv, readToken, "/v1/delete", `{"account":"business","chat":"business:chatA@s.whatsapp.net","msg":"M1","client_id":"c"}`)
	if status != 403 {
		t.Fatalf("read key status %d, want 403", status)
	}
}

func TestDeleteRefusalRetryIsNotLocked(t *testing.T) {
	for _, tc := range []struct {
		name, wantError string
		err             error
	}{
		{"not mine", "message cannot be deleted for everyone", fmt.Errorf("wacli messages delete: %w", errors.New("message M1 was not sent by me"))},
		{"left group", "you are not a participant in that group", errors.New(`wacli messages delete: exit status 1 (stderr: {"success":false,"data":null,"error":"failed to get group members: you're not participating in that group"})`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deletes := 0
			_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
				if len(args) >= 2 && args[0] == "messages" && args[1] == "show" {
					return "", errors.New("wacli messages show failed")
				}
				deletes++
				return "", tc.err
			})
			for attempt := 1; attempt <= 2; attempt++ {
				status, body := postJSON(t, srv, sendToken, "/v1/delete", `{"account":"business","chat":"business:chatA@s.whatsapp.net","msg":"business:M1","client_id":"delete-refused-twice"}`)
				if status != 403 || !strings.Contains(string(body), tc.wantError) || strings.Contains(string(body), "participating") {
					t.Fatalf("attempt %d status %d body %s, want 403 %q", attempt, status, body, tc.wantError)
				}
			}
			if deletes != 2 {
				t.Errorf("wacli delete ran %d times, want 2", deletes)
			}
		})
	}
}

func withoutSendLockRetry(t *testing.T) {
	t.Helper()
	old := sendLockRetry
	sendLockRetry = 0
	t.Cleanup(func() { sendLockRetry = old })
}

type stepLog struct {
	mu    sync.Mutex
	steps []string
}

func (l *stepLog) add(step string) {
	l.mu.Lock()
	l.steps = append(l.steps, step)
	l.mu.Unlock()
}

func (l *stepLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.steps, ", ")
}

func traceUnits(units *fakeUnits, steps *stepLog) {
	stop, start := units.onStop, units.onStart
	units.onStop = func(unit string) {
		stop(unit)
		steps.add("stop " + unit)
	}
	units.onStart = func(unit string) {
		steps.add("start " + unit)
		start(unit)
	}
}

func ownDeleteHandler(steps *stepLog) func(mode whatsapp.Mode, args []string) (string, error) {
	return func(mode whatsapp.Mode, args []string) (string, error) {
		switch {
		case len(args) >= 2 && args[0] == "messages" && args[1] == "show":
			return deleteRow("MOWN", true, time.Now().Add(-time.Hour)), nil
		case mode == whatsapp.Send && len(args) >= 2 && args[0] == "messages" && args[1] == "delete":
			if steps != nil {
				steps.add("delete")
			}
			return envOK(`{"revoked":true,"id":"REVOKE1"}`), nil
		}
		return envOK(`{"ok":true}`), nil
	}
}

func TestDeletePausesSyncWhenStoreLocked(t *testing.T) {
	withoutSendLockRetry(t)
	steps := &stepLog{}
	b, units, srv := testBridgePause(t, ownDeleteHandler(steps))
	traceUnits(units, steps)

	status, body := postJSON(t, srv, sendToken, "/v1/delete", `{"account":"business","chat":"business:chatA@s.whatsapp.net","msg":"business:MOWN","client_id":"delete-paused"}`)
	if status != 200 {
		t.Fatalf("delete while sync holds the store = %d, want 200: %s", status, body)
	}
	var res sendResult
	if err := json.Unmarshal(body, &res); err != nil || res.Status != "deleted" || res.MsgID != "REVOKE1" || res.ClientID != "delete-paused" {
		t.Errorf("delete body = %s", body)
	}
	want := "stop wacli-sync@wacli-business.service, delete, start wacli-sync@wacli-business.service"
	if !waitFor(t, func() bool { return steps.String() == want }) {
		t.Errorf("steps = %q, want %q", steps.String(), want)
	}
	if n := countEvents(b, kindDelete); n != 1 {
		t.Errorf("delete events = %d, want 1", n)
	}
}

func TestDeletePausesRightAfterAnotherPause(t *testing.T) {
	withoutSendLockRetry(t)
	b, units, srv := testBridgePause(t, ownDeleteHandler(nil))
	b.pauser.cooldown = time.Minute

	status, body := postJSON(t, srv, sendToken, "/v1/mark-read", `{"account":"business","chat":"a@s.whatsapp.net"}`)
	if status != 200 {
		t.Fatalf("mark-read = %d, want 200: %s", status, body)
	}
	if !waitFor(t, func() bool { return startedAfter(units) }) {
		t.Fatal("unit never restarted after the mark-read pause")
	}

	began := time.Now()
	status, body = postJSON(t, srv, sendToken, "/v1/delete", `{"account":"business","chat":"business:chatA@s.whatsapp.net","msg":"business:MOWN","client_id":"delete-after-pause"}`)
	elapsed := time.Since(began)
	if status != 200 {
		t.Fatalf("delete inside the cooldown = %d, want 200: %s", status, body)
	}
	if elapsed > 2*time.Second {
		t.Errorf("delete inside the cooldown took %v, want it to skip the cooldown", elapsed)
	}
	if stops, starts := units.counts(); stops != 2 || starts != 2 {
		t.Errorf("stop/start calls = %d/%d, want 2/2", stops, starts)
	}
	if n := countEvents(b, kindDelete); n != 1 {
		t.Errorf("delete events = %d, want 1", n)
	}
}

func TestPausedDeleteRefusalRestartsSyncAndStaysRetryable(t *testing.T) {
	withoutSendLockRetry(t)
	for _, tc := range []struct {
		name, wantError string
		err             error
	}{
		{"not mine", "message cannot be deleted for everyone", fmt.Errorf("wacli messages delete: %w", errors.New("message M1 was not sent by me"))},
		{"left group", "you are not a participant in that group", errors.New(`wacli messages delete: exit status 1 (stderr: {"success":false,"data":null,"error":"failed to get group members: you're not participating in that group"})`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deletes atomic.Int32
			b, units, srv := testBridgePause(t, func(mode whatsapp.Mode, args []string) (string, error) {
				if len(args) >= 2 && args[0] == "messages" && args[1] == "show" {
					return "", errors.New("wacli messages show failed")
				}
				deletes.Add(1)
				return "", tc.err
			})
			for attempt := 1; attempt <= 2; attempt++ {
				status, body := postJSON(t, srv, sendToken, "/v1/delete", `{"account":"business","chat":"business:chatA@s.whatsapp.net","msg":"business:M1","client_id":"paused-refusal"}`)
				if status != 403 || !strings.Contains(string(body), tc.wantError) {
					t.Fatalf("attempt %d status %d body %s, want 403 %q", attempt, status, body, tc.wantError)
				}
				if stops, starts := units.counts(); stops != attempt || starts != attempt {
					t.Errorf("attempt %d stop/start calls = %d/%d, want %d/%d", attempt, stops, starts, attempt, attempt)
				}
			}
			if n := deletes.Load(); n != 2 {
				t.Errorf("paused wacli delete ran %d times, want 2", n)
			}
			if n := countEvents(b, kindDelete); n != 0 {
				t.Errorf("delete events = %d, want 0 for a refusal", n)
			}
		})
	}
}

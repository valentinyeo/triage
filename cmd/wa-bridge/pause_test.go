package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

type fakeUnits struct {
	mu      sync.Mutex
	stops   []string
	starts  []string
	onStop  func(unit string)
	onStart func(unit string)
}

func (f *fakeUnits) unitStop(unit string) error {
	f.mu.Lock()
	f.stops = append(f.stops, unit)
	f.mu.Unlock()
	if f.onStop != nil {
		f.onStop(unit)
	}
	return nil
}

func (f *fakeUnits) unitStart(unit string) error {
	f.mu.Lock()
	f.starts = append(f.starts, unit)
	f.mu.Unlock()
	if f.onStart != nil {
		f.onStart(unit)
	}
	return nil
}

func (f *fakeUnits) counts() (stops, starts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.stops), len(f.starts)
}

func testBridgePause(t *testing.T, handler func(mode whatsapp.Mode, args []string) (string, error)) (*Bridge, *fakeUnits, *httptest.Server) {
	t.Helper()
	var syncRunning atomic.Bool
	syncRunning.Store(true)
	inner := handler
	if inner == nil {
		inner = func(mode whatsapp.Mode, args []string) (string, error) {
			return envOK(`null`), nil
		}
	}
	h := func(mode whatsapp.Mode, args []string) (string, error) {
		if syncRunning.Load() && mode == whatsapp.Send && (len(args) == 0 || args[0] != "send") {
			return "", fmt.Errorf("wacli %s: %w", whatsapp.SubPath(args), errStoreLocked)
		}
		return inner(mode, args)
	}
	b, _, srv, _ := testBridgeWithTemplate(t, "wacli-sync@%s.service", h)
	units := &fakeUnits{
		onStop:  func(string) { syncRunning.Store(false) },
		onStart: func(string) { syncRunning.Store(true) },
	}
	b.pauser.units = units
	b.noQueuedReads = true
	b.pauser.batchWait = 20 * time.Millisecond
	b.pauser.cooldown = 400 * time.Millisecond
	b.pauser.respondWait = 100 * time.Millisecond
	return b, units, srv
}

func testBridgeWithTemplate(t *testing.T, template string, handler func(mode whatsapp.Mode, args []string) (string, error)) (*Bridge, map[string]*fakeRunner, *httptest.Server, []keyEntry) {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"wacli", "wacli-business"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	fakes := map[string]*fakeRunner{}
	for _, a := range []string{"personal", "business"} {
		fakes[a] = &fakeRunner{handler: handler}
	}
	keys := []keyEntry{
		{Name: "wazig-pc", SHA256: sha256Hex(sendToken), Scope: scopeSend},
	}
	keysPath := filepath.Join(t.TempDir(), "keys.json")
	if err := os.WriteFile(keysPath, mustJSONBytes(t, keys), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := newBridge(config{
		storeRoot:        root,
		keysFile:         keysPath,
		stateDir:         t.TempDir(),
		hbEvery:          50 * time.Millisecond,
		syncUnitTemplate: template,
		newCLI: func(account, store string, timeout time.Duration, lockWait whatsapp.LockWait) wacli {
			return fakes[account]
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(b.routes())
	t.Cleanup(srv.Close)
	return b, fakes, srv, keys
}

func TestPauseBatchingCoalescesOps(t *testing.T) {
	b, units, srv := testBridgePause(t, func(mode whatsapp.Mode, args []string) (string, error) {
		return envOK(`{"ok":true}`), nil
	})
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, body := postJSON(t, srv, sendToken, "/v1/mark-read", fmt.Sprintf(`{"account":"business","chat":"chat%d@s.whatsapp.net"}`, i))
			if status != http.StatusOK {
				t.Errorf("mark-read = %d: %s", status, body)
			}
		}()
	}
	wg.Wait()
	stops, starts := units.counts()
	if stops != 1 || starts != 1 {
		t.Errorf("stop/start calls = %d/%d, want 1/1 (one batched pause)", stops, starts)
	}
	if got := units.stops[0]; got != "wacli-sync@wacli-business.service" {
		t.Errorf("stopped unit = %q, want wacli-sync@wacli-business.service", got)
	}
	if n := countEvents(b, kindRead); n != 3 {
		t.Errorf("read events = %d, want 3 (one per op)", n)
	}
}

func TestPauseCooldownAnswers202(t *testing.T) {
	b, units, srv := testBridgePause(t, func(mode whatsapp.Mode, args []string) (string, error) {
		return envOK(`{"ok":true}`), nil
	})
	status, _ := postJSON(t, srv, sendToken, "/v1/archive", `{"account":"business","chat":"a@s.whatsapp.net","archived":true}`)
	if status != http.StatusOK {
		t.Fatalf("first archive = %d, want 200", status)
	}
	if !waitFor(t, func() bool { s, _ := units.counts(); return s >= 1 && startedAfter(units) }) {
		t.Fatal("unit never restarted after the first pause")
	}
	status, body := postJSON(t, srv, sendToken, "/v1/archive", `{"account":"business","chat":"b@s.whatsapp.net","archived":true}`)
	if status != http.StatusAccepted {
		t.Fatalf("cooldown archive = %d, want 202: %s", status, body)
	}
	var ans map[string]string
	if err := json.Unmarshal(body, &ans); err != nil || ans["status"] != "queued" {
		t.Errorf("202 body = %s, want {status:queued}", body)
	}
	if !waitFor(t, func() bool { return countEvents(b, kindArchive) >= 2 }) {
		t.Fatal("queued op never completed with an archive event")
	}
}

func TestCooldownMarkReadFailsInsteadOfQueuing(t *testing.T) {
	var reads atomic.Int32
	b, units, srv := testBridgePause(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if len(args) >= 2 && args[0] == "chats" && args[1] == "mark-read" && !lastIs(args, "--help") {
			reads.Add(1)
		}
		return envOK(`{"ok":true}`), nil
	})
	status, _ := postJSON(t, srv, sendToken, "/v1/mark-read", `{"account":"business","chat":"a@s.whatsapp.net"}`)
	if status != http.StatusOK {
		t.Fatalf("first mark-read = %d, want 200", status)
	}
	if !waitFor(t, func() bool { s, _ := units.counts(); return s >= 1 && startedAfter(units) }) {
		t.Fatal("unit never restarted after the first pause")
	}
	before := reads.Load()
	status, body := postJSON(t, srv, sendToken, "/v1/mark-read", `{"account":"business","chat":"b@s.whatsapp.net"}`)
	if status == http.StatusOK || status == http.StatusAccepted {
		t.Fatalf("cooldown mark-read = %d, want a failure the caller retries: %s", status, body)
	}
	if status != http.StatusServiceUnavailable {
		t.Errorf("cooldown mark-read = %d, want 503", status)
	}
	time.Sleep(100 * time.Millisecond)
	if got := reads.Load() - before; got > 1 {
		t.Errorf("cooldown mark-read ran %d times after the answer, want no queued run", got)
	}
	if stops, _ := units.counts(); stops != 1 {
		t.Errorf("stop calls = %d, want 1 (the refused read never pauses)", stops)
	}
	if n := countEvents(b, kindRead); n != 1 {
		t.Errorf("read events = %d, want 1", n)
	}

	b.noQueuedReads = false
	status, _ = postJSON(t, srv, sendToken, "/v1/mark-read", `{"account":"business","chat":"c@s.whatsapp.net"}`)
	if status != http.StatusAccepted {
		t.Errorf("mark-read with -wazi-132=false = %d, want 202", status)
	}
}

func startedAfter(units *fakeUnits) bool {
	s, st := units.counts()
	return s >= 1 && st >= 1
}

func TestPauseRestartsUnitAfterFailingOp(t *testing.T) {
	_, units, srv := testBridgePause(t, func(mode whatsapp.Mode, args []string) (string, error) {
		return "", errors.New("wacli chats mark-read: exit status 1")
	})
	status, body := postJSON(t, srv, sendToken, "/v1/mark-read", `{"account":"business","chat":"a@s.whatsapp.net"}`)
	if status != http.StatusBadGateway {
		t.Fatalf("failing mark-read = %d, want 502: %s", status, body)
	}
	if !waitFor(t, func() bool {
		s, st := units.counts()
		return s >= 1 && st >= 1
	}) {
		t.Fatal("unit not restarted after a failing op")
	}
}

func TestDelegatedSendNeverPauses(t *testing.T) {
	_, units, srv := testBridgePause(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "send" && args[1] == "text" {
			return envOK(`{"id":"D1"}`), nil
		}
		return envOK(`null`), nil
	})
	status, body := postJSON(t, srv, sendToken, "/v1/send", `{"account":"business","chat":"business:15550100100@s.whatsapp.net","text":"hi","client_id":"d-1"}`)
	if status != http.StatusOK {
		t.Fatalf("send = %d: %s", status, body)
	}
	if s, _ := units.counts(); s != 0 {
		t.Errorf("sync unit stopped %d times for a delegated send, want 0", s)
	}
}

func countEvents(b *Bridge, kind string) int {
	n := 0
	for _, ev := range ringEvents(b) {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

var _ = whatsapp.Send

func TestTimeoutIsNotALockError(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	hang := cliRunner{bin: write("hang", "exec sleep 5"), store: dir, timeout: 200 * time.Millisecond, lockWait: firstLockWait}
	_, err := hang.run(whatsapp.Send, "chats", "mark-read", "--chat", "x")
	if isLockErr(err) || !errors.Is(err, errTimedOut) {
		t.Fatalf("hung wacli: err %v, want errTimedOut and not a lock error", err)
	}
	busy := cliRunner{bin: write("busy", "echo 'store is locked (another wacli is running?)' >&2; exit 1"), store: dir, timeout: 5 * time.Second, lockWait: firstLockWait}
	if _, err := busy.run(whatsapp.Send, "chats", "mark-read", "--chat", "x"); !isLockErr(err) {
		t.Fatalf("busy wacli: err %v, want a lock error", err)
	}
}

func TestImmediatePauseWaitsForRunningBatch(t *testing.T) {
	steps := &stepLog{}
	units := &fakeUnits{
		onStop:  func(unit string) { steps.add("stop") },
		onStart: func(unit string) { steps.add("start") },
	}
	p := newPauser("wacli-sync@%s.service", units, func(account, chat, kind string) {})
	p.batchWait = time.Millisecond
	p.newCLI = func(string, time.Duration) (wacli, error) { return nil, nil }

	entered, release := make(chan struct{}), make(chan struct{})
	batchDone := make(chan error, 1)
	go func() {
		batchDone <- p.runAndWait("business", time.Second, "", "", func(wacli) error {
			steps.add("batch op")
			close(entered)
			<-release
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("batch op never ran")
	}

	immediateDone := make(chan error, 1)
	go func() {
		immediateDone <- p.runImmediate("business", time.Second, "", "", func(wacli) error {
			steps.add("immediate op")
			return nil
		})
	}()
	time.Sleep(50 * time.Millisecond)
	if stops, _ := units.counts(); stops != 1 {
		t.Fatalf("stop calls during a running batch = %d, want 1", stops)
	}
	close(release)
	for name, done := range map[string]chan error{"batch": batchDone, "immediate": immediateDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s op: %v", name, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s op never finished", name)
		}
	}
	want := "stop, batch op, start, stop, immediate op, start"
	if got := steps.String(); got != want {
		t.Errorf("steps = %q, want %q", got, want)
	}
}

func TestImmediatePauseReturnsTheOpError(t *testing.T) {
	units := &fakeUnits{}
	p := newPauser("wacli-sync@%s.service", units, func(account, chat, kind string) {})
	p.newCLI = func(string, time.Duration) (wacli, error) { return nil, nil }
	refusal := errors.New("message M1 was not sent by me")
	if err := p.runImmediate("business", time.Second, "", "", func(wacli) error { return refusal }); err != refusal {
		t.Errorf("runImmediate err = %v, want the op's own error", err)
	}
	if stops, starts := units.counts(); stops != 1 || starts != 1 {
		t.Errorf("stop/start calls = %d/%d, want 1/1", stops, starts)
	}
	if units.stops[0] != "wacli-sync@wacli-business.service" {
		t.Errorf("stopped unit = %q", units.stops[0])
	}
}

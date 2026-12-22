package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

type fakeRunner struct {
	mu      sync.Mutex
	calls   [][]string
	handler func(mode whatsapp.Mode, args []string) (string, error)
}

func (f *fakeRunner) run(mode whatsapp.Mode, args ...string) ([]byte, error) {
	f.mu.Lock()
	entry := append([]string{modeName(mode)}, args...)
	f.calls = append(f.calls, entry)
	f.mu.Unlock()
	if f.handler != nil {
		s, err := f.handler(mode, args)
		if err != nil {
			return nil, err
		}
		return []byte(s), nil
	}
	return []byte(`{"success":true,"data":null,"error":null}`), nil
}

func modeName(m whatsapp.Mode) string {
	if m == whatsapp.Send {
		return "send"
	}
	return "read"
}

func (f *fakeRunner) countCalls(contains string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		for _, a := range c[1:] {
			if a == contains {
				n++
			}
		}
	}
	return n
}

func (f *fakeRunner) callsWithSub(sub string) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		for _, a := range c[1:] {
			if a == sub {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func envOK(data string) string {
	return `{"success":true,"data":` + data + `,"error":null}`
}

func envErr(msg string) string {
	return fmt.Sprintf(`{"success":false,"data":null,"error":%q}`, msg)
}

func testBridge(t *testing.T, handler func(mode whatsapp.Mode, args []string) (string, error)) (*Bridge, map[string]*fakeRunner, *httptest.Server, []keyEntry) {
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
		{Name: "reader-dev", SHA256: sha256Hex(readToken), Scope: scopeRead},
		{Name: "wazig-pc", SHA256: sha256Hex(sendToken), Scope: scopeSend},
		{Name: "wazig-phone", SHA256: sha256Hex(sendToken2), Scope: scopeSend},
	}
	keysPath := filepath.Join(t.TempDir(), "keys.json")
	if err := os.WriteFile(keysPath, mustJSONBytes(t, keys), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := newBridge(config{
		storeRoot: root,
		keysFile:  keysPath,
		stateDir:  t.TempDir(),
		hbEvery:   50 * time.Millisecond,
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

const (
	readToken  = "test-read-token-0123456789abcdef"
	sendToken  = "test-send-token-0123456789abcdef"
	sendToken2 = "test-send-token2-0123456789abcde"
)

func mustJSONBytes(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func getJSON(t *testing.T, srv *httptest.Server, token, path string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return doReq(t, req)
}

func postJSON(t *testing.T, srv *httptest.Server, token, path string, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	return doReq(t, req)
}

func doReq(t *testing.T, req *http.Request) (int, []byte) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body
}

func waitFor(t *testing.T, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

func TestChatsPrefixingAndParams(t *testing.T) {
	chats := envOK(`[{"jid":"15550100100@s.whatsapp.net","name":"Alice","kind":"dm","last_message_ts":"2026-01-02T03:04:05Z","unread_count":2}]`)
	_, fakes, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Read && len(args) >= 2 && args[0] == "chats" && args[1] == "list" {
			return chats, nil
		}
		return envOK(`null`), nil
	})

	status, body := getJSON(t, srv, sendToken, "/v1/chats?account=business")
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatalf("parse %s: %v", body, err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1: %s", len(rows), body)
	}
	if rows[0]["jid"] != "business:15550100100@s.whatsapp.net" {
		t.Errorf("jid = %v, want business-prefixed", rows[0]["jid"])
	}
	if rows[0]["name"] != "Alice" || rows[0]["kind"] != "dm" || rows[0]["unread_count"] != float64(2) {
		t.Errorf("non-id fields changed: %v", rows[0])
	}

	status, body = getJSON(t, srv, sendToken, "/v1/chats")
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	rows = nil
	json.Unmarshal(body, &rows)
	if len(rows) != 2 {
		t.Fatalf("merged accounts: got %d rows, want 2 (one per account)", len(rows))
	}

	status, _ = getJSON(t, srv, sendToken, "/v1/chats?account=business&archived=true&unread=false")
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	listCalls := fakes["business"].callsWithSub("list")
	if len(listCalls) == 0 {
		t.Fatalf("no chats list call recorded")
	}
	joined := strings.Join(listCalls[len(listCalls)-1], " ")
	for _, want := range []string{"--archived", "--no-unread", "--limit", "250"} {
		if !strings.Contains(joined, want) {
			t.Errorf("chats list args %q missing %s", joined, want)
		}
	}
}

func TestMessagesPrefixAndBefore(t *testing.T) {
	m1 := `{"MsgID":"M1","ChatJID":"15550100100@s.whatsapp.net","Timestamp":"2026-01-03T10:00:00Z","Text":"newest"}`
	m2 := `{"MsgID":"M2","ChatJID":"15550100100@s.whatsapp.net","Timestamp":"2026-01-02T09:00:00Z"}`
	m3 := `{"MsgID":"M3","ChatJID":"15550100100@s.whatsapp.net","Timestamp":"2026-01-02T09:00:00Z"}`
	msgs := envOK(`{"fts":null,"messages":[` + m1 + "," + m2 + "," + m3 + `]}`)
	var gotChat, gotBefore string
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Read && args[0] == "messages" && args[1] == "list" {
			for i, a := range args {
				if a == "--chat" {
					gotChat = args[i+1]
				}
				if a == "--before" {
					gotBefore = args[i+1]
				}
			}
			return msgs, nil
		}
		return envOK(`null`), nil
	})

	before := "M2:2026-01-02T09:00:00Z"
	status, body := getJSON(t, srv, sendToken, "/v1/messages?account=business&chat=business:15550100100@s.whatsapp.net&before="+before)
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	if gotChat != "15550100100@s.whatsapp.net" {
		t.Errorf("wacli --chat = %q, want the unprefixed jid", gotChat)
	}
	if gotBefore != "2026-01-02T09:00:00Z" {
		t.Errorf("wacli --before = %q, want the ts part", gotBefore)
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatalf("parse %s: %v", body, err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want only the same-second sibling: %s", len(rows), body)
	}
	if rows[0]["MsgID"] != "business:M3" || rows[0]["ChatJID"] != "business:15550100100@s.whatsapp.net" {
		t.Errorf("message ids not prefixed: %v", rows[0])
	}
}

func TestMessagesMissingChat(t *testing.T) {
	_, _, srv, _ := testBridge(t, nil)
	status, _ := getJSON(t, srv, sendToken, "/v1/messages?account=business")
	if status != 400 {
		t.Errorf("status = %d, want 400", status)
	}
	status, _ = getJSON(t, srv, sendToken, "/v1/messages?chat=15550100100@s.whatsapp.net")
	if status != 400 {
		t.Errorf("status = %d, want 400", status)
	}
}

func TestIdempotentSend(t *testing.T) {
	var sendCalls int32
	resp := envOK(`{"id":"3EB0SENTID","timestamp":"2026-01-02T03:04:05Z"}`)
	b, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "send" && args[1] == "text" {
			sendCalls++
			return resp, nil
		}
		return envOK(`null`), nil
	})

	body := `{"account":"business","chat":"business:15550100100@s.whatsapp.net","text":"hello","client_id":"client-1"}`
	status, got := postJSON(t, srv, sendToken, "/v1/send", body)
	if status != 200 {
		t.Fatalf("status %d: %s", status, got)
	}
	var res sendResult
	if err := json.Unmarshal(got, &res); err != nil {
		t.Fatalf("parse %s: %v", got, err)
	}
	want := sendResult{ClientID: "client-1", MsgID: "3EB0SENTID", TS: "2026-01-02T03:04:05Z", Status: "sent"}
	if res != want {
		t.Errorf("res = %+v, want %+v", res, want)
	}

	status, got2 := postJSON(t, srv, sendToken, "/v1/send", body)
	if status != 200 {
		t.Fatalf("retry status %d: %s", status, got2)
	}
	if string(got2) != string(got) {
		t.Errorf("retry body = %s, want the stored result %s", got2, got)
	}
	if sendCalls != 1 {
		t.Errorf("wacli send invoked %d times, want 1", sendCalls)
	}

	sendEvents := 0
	for _, ev := range ringEvents(b) {
		if ev.Kind == kindSend {
			sendEvents++
		}
	}
	if sendEvents != 1 {
		t.Errorf("send events = %d, want 1", sendEvents)
	}
}

func TestIdempotentSendConcurrent(t *testing.T) {
	var sendCalls int32
	var mu sync.Mutex
	resp := envOK(`{"id":"3EB0CONCURRENT","timestamp":"2026-01-02T03:04:05Z"}`)
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "send" && args[1] == "text" {
			mu.Lock()
			sendCalls++
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			return resp, nil
		}
		return envOK(`null`), nil
	})

	const n = 8
	var wg sync.WaitGroup
	results := make([]sendResult, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			status, body := postJSON(t, srv, sendToken, "/v1/send", `{"account":"business","chat":"15550100100@s.whatsapp.net","text":"x","client_id":"dup-1"}`)
			if status != 200 {
				t.Errorf("goroutine %d: status %d", i, status)
				return
			}
			json.Unmarshal(body, &results[i])
		}(i)
	}
	wg.Wait()
	if sendCalls != 1 {
		t.Errorf("wacli send invoked %d times for one client_id, want 1", sendCalls)
	}
	for i, res := range results {
		if res.MsgID != "3EB0CONCURRENT" || res.Status != "sent" {
			t.Errorf("result %d = %+v", i, res)
		}
	}
}

func TestSendStorePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sends.jsonl")
	s, err := newSendStore(path, sendKeep)
	if err != nil {
		t.Fatal(err)
	}
	res, stored, err := s.do("client-9", func(started func()) (sendResult, error) {
		started()
		return sendResult{ClientID: "client-9", MsgID: "M9", TS: "2026-01-02T03:04:05Z", Status: statusSent}, nil
	})
	if err != nil || stored {
		t.Fatalf("first do: %v %v", res, err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	old := sendResult{ClientID: "client-old", MsgID: "M0", TS: time.Now().Add(-8 * 24 * time.Hour).UTC().Format(time.RFC3339), Status: "sent"}
	fresh := sendResult{ClientID: "client-9", MsgID: "M9", TS: now, Status: statusSent}
	var buf bytes.Buffer
	bw := bufio.NewWriter(&buf)
	if err := writeResult(bw, "client-old", old); err != nil {
		t.Fatal(err)
	}
	if err := writeResult(bw, "client-9", fresh); err != nil {
		t.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	content := buf.Bytes()
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	s2, err := newSendStore(path, sendKeep)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := s2.lookup("client-9"); !ok || got.MsgID != "M9" {
		t.Errorf("lookup after reload = %+v %v, want stored M9", got, ok)
	}
	if _, ok := s2.lookup("client-old"); ok {
		t.Errorf("aged-out entry survived the reload")
	}
}

func streamStatus(t *testing.T, srv *httptest.Server, token, path string) int {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func TestReadScopeRejected(t *testing.T) {
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "send" {
			return envOK(`{"id":"M1"}`), nil
		}
		return envOK(`[]`), nil
	})

	status, _ := postJSON(t, srv, readToken, "/v1/send", `{"account":"business","chat":"15550100100@s.whatsapp.net","text":"hi","client_id":"c"}`)
	if status != 403 {
		t.Errorf("read-scope POST /v1/send = %d, want 403", status)
	}
	status, _ = getJSON(t, srv, readToken, "/v1/chats?account=business")
	if status != 200 {
		t.Errorf("read-scope GET /v1/chats = %d, want 200", status)
	}
	if status := streamStatus(t, srv, readToken, "/v1/events"); status != 200 {
		t.Errorf("read-scope GET /v1/events = %d, want 200 (it is a GET)", status)
	}
	status, _ = postJSON(t, srv, "wrong-token-entirely-0123456789", "/v1/send", `{}`)
	if status != 401 {
		t.Errorf("bad key POST = %d, want 401", status)
	}
	status, _ = postJSON(t, srv, sendToken, "/v1/send", `{"account":"business","chat":"15550100100@s.whatsapp.net","text":"hi","client_id":"c2"}`)
	if status != 200 {
		t.Errorf("send-scope POST /v1/send = %d, want 200", status)
	}
}

func TestMediaRangeAndETag(t *testing.T) {
	dir := t.TempDir()
	mediaPath := filepath.Join(dir, "MFILE")
	if err := os.WriteFile(mediaPath, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	row := envOK(`{"MsgID":"MFILE","ChatJID":"15550100100@s.whatsapp.net","LocalPath":` + strconv.Quote(mediaPath) + `,"Filename":"notes.txt","MimeType":"text/plain"}`)
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Read && len(args) >= 2 && args[0] == "messages" && args[1] == "show" {
			return row, nil
		}
		return envOK(`null`), nil
	})
	path := "/v1/media/business/15550100100@s.whatsapp.net/MFILE"

	req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+sendToken)
	status, body := doReq(t, req)
	if status != 200 || string(body) != "0123456789" {
		t.Fatalf("GET = %d %q", status, body)
	}

	req, _ = http.NewRequest(http.MethodGet, srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+sendToken)
	req.Header.Set("Range", "bytes=2-5")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rangeBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("Range GET = %d, want 206", resp.StatusCode)
	}
	if string(rangeBody) != "2345" {
		t.Errorf("Range body = %q, want 2345", rangeBody)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "bytes 2-5/10" {
		t.Errorf("Content-Range = %q", cr)
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Error("ETag missing on Range response")
	}

	req, _ = http.NewRequest(http.MethodGet, srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+sendToken)
	req.Header.Set("If-None-Match", etag)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("If-None-Match = %d, want 304", resp.StatusCode)
	}
}

func TestMediaPending202(t *testing.T) {
	row := envOK(`{"MsgID":"MFILE2","ChatJID":"15550100100@s.whatsapp.net","LocalPath":""}`)
	b, fakes, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Read && len(args) >= 2 && args[0] == "messages" && args[1] == "show" {
			return row, nil
		}
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "media" && args[1] == "download" {
			return envOK(`{"path":"/tmp/downloaded"}`), nil
		}
		return envOK(`null`), nil
	})

	status, body := getJSON(t, srv, sendToken, "/v1/media/business/15550100100@s.whatsapp.net/MFILE2")
	if status != 202 {
		t.Fatalf("status = %d, want 202: %s", status, body)
	}
	var pending map[string]string
	if err := json.Unmarshal(body, &pending); err != nil || pending["status"] != "pending" {
		t.Fatalf("body = %s, want {status: pending}", body)
	}
	if !waitFor(t, func() bool { return fakes["business"].countCalls("download") > 0 }) {
		t.Fatal("media download never ran in the background")
	}
	if !waitFor(t, func() bool {
		for _, ev := range ringEvents(b) {
			if ev.Kind == kindMediaReady {
				return true
			}
		}
		return false
	}) {
		t.Fatal("no media-ready event after the background download")
	}
	for _, ev := range ringEvents(b) {
		if ev.Kind == kindMediaReady {
			if ev.Account != "business" || ev.Chat != "15550100100@s.whatsapp.net" {
				t.Errorf("media-ready = %+v, want bare account/chat fields", ev)
			}
		}
	}
}

func TestMediaFailureMemory(t *testing.T) {
	for _, tc := range []struct {
		name     string
		envelope bool
		lock     bool
		expire   bool
		lateFile bool
		paused   bool
	}{
		{name: "runner-error"},
		{name: "envelope-error", envelope: true},
		{name: "lock-retries", lock: true},
		{name: "ttl-retries", expire: true},
		{name: "late-file-served", lateFile: true},
		{name: "paused-failure", envelope: true, paused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mediaPath := filepath.Join(t.TempDir(), "MFAILED")
			row := envOK(`{"MsgID":"MFAILED","ChatJID":"fixture-chat@g.us","LocalPath":` + strconv.Quote(mediaPath) + `}`)
			var downloads int
			b, fakes, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
				if mode == whatsapp.Read && len(args) >= 2 && args[0] == "messages" && args[1] == "show" {
					return row, nil
				}
				if mode == whatsapp.Send && len(args) >= 2 && args[0] == "media" && args[1] == "download" {
					downloads++
					if tc.lock || (tc.paused && downloads == 1) {
						return "", fmt.Errorf("media download: %w", errStoreLocked)
					}
					if tc.envelope {
						return envErr("download failed with status code 410"), nil
					}
					return "", fmt.Errorf("media download failed")
				}
				return envOK(`null`), nil
			})
			if b.mediaFailureTTL != 15*time.Minute {
				t.Fatalf("failure TTL = %v, want 15m", b.mediaFailureTTL)
			}
			if tc.expire {
				b.mediaFailureTTL = time.Millisecond
			}
			if tc.paused {
				b.pauser = newPauser("wacli-sync@%s.service", &fakeUnits{}, func(string, string, string) {})
				b.pauser.batchWait = time.Millisecond
				b.pauser.newCLI = func(account string, timeout time.Duration) (wacli, error) {
					return b.cliFor(account, timeout, whatsapp.PausedLockWait)
				}
			}
			path := "/v1/media/business/fixture-chat@g.us/MFAILED"
			key := "business\x00fixture-chat@g.us\x00MFAILED"
			waitDone := func(want int) {
				t.Helper()
				if !waitFor(t, func() bool {
					b.media.mu.Lock()
					defer b.media.mu.Unlock()
					return !b.media.inflight[key] && fakes["business"].countCalls("download") == want
				}) {
					t.Fatalf("background downloads did not finish; calls = %d, want %d", fakes["business"].countCalls("download"), want)
				}
			}
			status, body := getJSON(t, srv, sendToken, path)
			if status != http.StatusAccepted {
				t.Fatalf("first GET = %d %s, want 202", status, body)
			}
			wantCalls := 1
			if tc.paused {
				wantCalls = 2
			}
			waitDone(wantCalls)
			if tc.lock || tc.expire {
				if tc.expire && !waitFor(t, func() bool {
					b.media.mu.Lock()
					defer b.media.mu.Unlock()
					return time.Since(b.media.failures[key]) >= b.mediaFailureTTL
				}) {
					t.Fatal("failure TTL did not expire")
				}
				status, body = getJSON(t, srv, sendToken, path)
				if status != http.StatusAccepted {
					t.Fatalf("retry GET = %d %s, want 202", status, body)
				}
				waitDone(2)
				return
			}
			for i := 0; i < 4; i++ {
				status, body = getJSON(t, srv, sendToken, path)
				if status != http.StatusGone || strings.TrimSpace(string(body)) != `{"error":"media unavailable"}` {
					t.Fatalf("later GET = %d %s, want 410 media unavailable", status, body)
				}
			}
			if n := fakes["business"].countCalls("download"); n != wantCalls {
				t.Fatalf("download calls across 5 GETs = %d, want %d", n, wantCalls)
			}
			if tc.lateFile {
				if err := os.WriteFile(mediaPath, []byte("fixture-media"), 0o600); err != nil {
					t.Fatal(err)
				}
				status, body = getJSON(t, srv, sendToken, path)
				if status != http.StatusOK || string(body) != "fixture-media" {
					t.Fatalf("late file GET = %d %s, want 200 fixture-media", status, body)
				}
				b.media.mu.Lock()
				_, failed := b.media.failures[key]
				b.media.mu.Unlock()
				if failed {
					t.Fatal("successful serve did not clear failure")
				}
				if n := fakes["business"].countCalls("download"); n != 1 {
					t.Fatalf("late file started another download; calls = %d", n)
				}
			}
		})
	}
}

func TestMediaFailureBounded(t *testing.T) {
	q := &mediaQueue{}
	for i := 0; i < 1025; i++ {
		q.result(fmt.Sprintf("fixture-%d", i), fmt.Errorf("media download failed"))
		if len(q.failures) > 1024 {
			t.Fatalf("failure cache grew to %d entries", len(q.failures))
		}
	}
	if _, ok := q.failures["fixture-1024"]; !ok {
		t.Fatal("latest failure was not remembered")
	}
}

func TestMediaDownloadSuccessClearsFailure(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	b, fakes, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Read && len(args) >= 2 && args[0] == "messages" && args[1] == "show" {
			return envOK(`{"MsgID":"MSUCCESS","ChatJID":"fixture-chat@g.us"}`), nil
		}
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "media" && args[1] == "download" {
			close(started)
			<-release
		}
		return envOK(`null`), nil
	})
	if status, body := getJSON(t, srv, sendToken, "/v1/media/business/fixture-chat@g.us/MSUCCESS"); status != http.StatusAccepted {
		t.Fatalf("GET = %d %s, want 202", status, body)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start")
	}
	key := "business\x00fixture-chat@g.us\x00MSUCCESS"
	b.media.result(key, fmt.Errorf("media download failed"))
	releaseOnce.Do(func() { close(release) })
	if !waitFor(t, func() bool {
		b.media.mu.Lock()
		defer b.media.mu.Unlock()
		return !b.media.inflight[key]
	}) {
		t.Fatal("download did not finish")
	}
	b.media.mu.Lock()
	_, failed := b.media.failures[key]
	b.media.mu.Unlock()
	if failed || fakes["business"].countCalls("download") != 1 {
		t.Fatal("successful download did not clear failure")
	}
}

func ringEvents(b *Bridge) []ringEvent {
	b.events.mu.Lock()
	defer b.events.mu.Unlock()
	return append([]ringEvent(nil), b.events.evs...)
}

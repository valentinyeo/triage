package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

func TestSendUnknownOutcomeIsNotResent(t *testing.T) {
	var sendCalls int32
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "send" && args[1] == "text" {
			atomic.AddInt32(&sendCalls, 1)
			return "", errors.New("wacli send text: exit status 1")
		}
		return envOK(`null`), nil
	})
	body := `{"account":"business","chat":"business:15550100100@s.whatsapp.net","text":"hello","client_id":"once-1"}`
	status, resp := postJSON(t, srv, sendToken, "/v1/send", body)
	if status != http.StatusBadGateway {
		t.Fatalf("first send status %d: %s", status, resp)
	}
	if strings.Contains(string(resp), "hello") {
		t.Errorf("error response leaks message text: %s", resp)
	}
	status, resp = postJSON(t, srv, sendToken, "/v1/send", body)
	if status != http.StatusConflict {
		t.Fatalf("retry status %d, want 409: %s", status, resp)
	}
	var ans struct {
		ClientID string `json:"client_id"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal(resp, &ans); err != nil || ans.ClientID != "once-1" || ans.Status != "unknown" {
		t.Errorf("retry body = %s, want {client_id: once-1, status: unknown}", resp)
	}
	if n := atomic.LoadInt32(&sendCalls); n != 1 {
		t.Errorf("wacli send invoked %d times, want 1 (no resend)", n)
	}
}

func TestSendLockRefusedStaysRetryable(t *testing.T) {
	var sendCalls, lockedCalls int32
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "send" && args[1] == "text" {
			if atomic.AddInt32(&sendCalls, 1) <= atomic.LoadInt32(&lockedCalls) {
				return "", fmt.Errorf("wacli send text: %w", errStoreLocked)
			}
			return envOK(`{"id":"OK1"}`), nil
		}
		return envOK(`null`), nil
	})
	atomic.StoreInt32(&lockedCalls, 1)
	status, resp := postJSON(t, srv, sendToken, "/v1/send", `{"account":"business","chat":"business:15550100100@s.whatsapp.net","text":"hi","client_id":"retry-0"}`)
	if status != http.StatusOK || atomic.LoadInt32(&sendCalls) != 2 {
		t.Fatalf("locked-once send: status %d calls %d, want 200 after 2 calls: %s", status, sendCalls, resp)
	}
	old := sendLockRetry
	sendLockRetry = 0
	defer func() { sendLockRetry = old }()
	atomic.StoreInt32(&sendCalls, 0)
	atomic.StoreInt32(&lockedCalls, 1)
	body := `{"account":"business","chat":"business:15550100100@s.whatsapp.net","text":"hi","client_id":"retry-1"}`
	status, resp = postJSON(t, srv, sendToken, "/v1/send", body)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("locked send status %d, want 503: %s", status, resp)
	}
	status, resp = postJSON(t, srv, sendToken, "/v1/send", body)
	if status != http.StatusOK {
		t.Fatalf("retry after lock status %d, want 200: %s", status, resp)
	}
	if n := atomic.LoadInt32(&sendCalls); n != 2 {
		t.Errorf("wacli send invoked %d times, want 2 (retry allowed)", n)
	}
}

func TestEventIDsSeededFromClock(t *testing.T) {
	r := newEventRing(eventKeep)
	before := time.Now().UnixMilli()
	ev := r.emit("business", "c@s.whatsapp.net", kindMsg, nowTS())
	if ev.ID < before {
		t.Fatalf("first event id = %d, want >= unix milli %d", ev.ID, before)
	}
	next := r.emit("business", "c@s.whatsapp.net", kindMsg, nowTS())
	if next.ID != ev.ID+1 {
		t.Errorf("ids not monotonic: %d then %d", ev.ID, next.ID)
	}
}

func TestWacliErrorOmitsArgumentValues(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fail")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := cliRunner{bin: script, store: dir, timeout: 5 * time.Second, lockWait: whatsapp.DefaultLockWait}
	_, err := c.run(whatsapp.Send, "send", "text", "--to", "15550100100@s.whatsapp.net", "--message", "SECRETPASSWORD")
	if err == nil {
		t.Fatal("expected an error")
	}
	msg := err.Error()
	if strings.Contains(msg, "SECRETPASSWORD") || strings.Contains(msg, "15550100100") {
		t.Errorf("error leaks argument values: %s", msg)
	}
	if !strings.Contains(msg, "send text") {
		t.Errorf("error missing subcommand path: %s", msg)
	}
}

func TestMarkReadRequiresChat(t *testing.T) {
	_, fakes, srv, _ := testBridge(t, nil)
	status, _ := postJSON(t, srv, sendToken, "/v1/mark-read", `{"account":"business","chat":""}`)
	if status != http.StatusBadRequest {
		t.Errorf("empty chat mark-read = %d, want 400", status)
	}
	if n := fakes["business"].countCalls("mark-read"); n != 0 {
		t.Errorf("wacli mark-read ran %d times, want 0", n)
	}
}

func TestMediaDownloadConcurrencyCapped(t *testing.T) {
	var running, downloads int32
	var peak int32
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Read && len(args) >= 2 && args[0] == "messages" && args[1] == "show" {
			var id string
			for i, a := range args {
				if a == "--id" {
					id = args[i+1]
				}
			}
			return envOK(fmt.Sprintf(`{"MsgID":%q,"ChatJID":"15550100100@s.whatsapp.net","LocalPath":""}`, id)), nil
		}
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "media" && args[1] == "download" {
			cur := atomic.AddInt32(&running, 1)
			if cur > atomic.LoadInt32(&peak) {
				atomic.StoreInt32(&peak, cur)
			}
			time.Sleep(80 * time.Millisecond)
			atomic.AddInt32(&running, -1)
			atomic.AddInt32(&downloads, 1)
			return envOK(`{"path":"/tmp/x"}`), nil
		}
		return envOK(`null`), nil
	})
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			getJSON(t, srv, sendToken, fmt.Sprintf("/v1/media/business/15550100100@s.whatsapp.net/M%d", i))
		}(i)
	}
	wg.Wait()
	if !waitFor(t, func() bool { return atomic.LoadInt32(&downloads) == 5 }) {
		t.Fatalf("only %d/5 downloads ran", downloads)
	}
	if p := atomic.LoadInt32(&peak); p > maxMediaDownloads {
		t.Errorf("peak concurrent downloads = %d, want <= %d", p, maxMediaDownloads)
	}
}

func TestAvatarCachedPerJid(t *testing.T) {
	var picCalls int32
	row := envOK(`{"url":"https://pcc.whatsapp.net/pic123"}`)
	b, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if len(args) >= 2 && args[0] == "profile" && args[1] == "picture-info" {
			atomic.AddInt32(&picCalls, 1)
			return row, nil
		}
		return envOK(`null`), nil
	})
	b.httpClient = &http.Client{Transport: fakeTransport{body: []byte("jpegbytes"), contentType: "image/jpeg"}}

	for i := 0; i < 2; i++ {
		status, body := getJSON(t, srv, sendToken, "/v1/avatar/business/chatA@s.whatsapp.net")
		if status != http.StatusOK || string(body) != "jpegbytes" {
			t.Fatalf("avatar GET %d = %d %q", i, status, body)
		}
	}
	if n := atomic.LoadInt32(&picCalls); n != 1 {
		t.Errorf("picture-info ran %d times, want 1 (cached)", n)
	}
}

type fakeTransport struct {
	body        []byte
	contentType string
	fetched     chan struct{}
}

func (f fakeTransport) RoundTrip(*http.Request) (*http.Response, error) {
	if f.fetched != nil {
		select {
		case f.fetched <- struct{}{}:
		default:
		}
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{f.contentType}},
		Body:       io.NopCloser(bytes.NewReader(f.body)),
	}, nil
}

func TestServerTimeouts(t *testing.T) {
	srv := newServer("127.0.0.1:0", http.NewServeMux())
	if srv.ReadHeaderTimeout != 10*time.Second {
		t.Errorf("ReadHeaderTimeout = %v, want 10s", srv.ReadHeaderTimeout)
	}
	if srv.IdleTimeout != 120*time.Second {
		t.Errorf("IdleTimeout = %v, want 120s", srv.IdleTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %v, want 0 (SSE is long-lived)", srv.WriteTimeout)
	}
}

func TestCLIProcessSemaphoreCap(t *testing.T) {
	var releases []func()
	for i := 0; i < maxConcurrentCLI; i++ {
		cliSlots <- struct{}{}
		releases = append(releases, func() { <-cliSlots })
	}
	select {
	case cliSlots <- struct{}{}:
		t.Fatalf("5th acquire succeeded, want the cap at %d", maxConcurrentCLI)
	case <-time.After(50 * time.Millisecond):
	}
	for _, rel := range releases {
		rel()
	}
	select {
	case cliSlots <- struct{}{}:
		<-cliSlots
	case <-time.After(time.Second):
		t.Fatal("semaphore did not free a slot after release")
	}
}

func TestSSESubscriberCap(t *testing.T) {
	_, _, srv, _ := testBridge(t, nil)
	var cancels []context.CancelFunc
	var resps []*http.Response
	for i := 0; i < maxSSESubscribers; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/events", nil)
		req.Header.Set("Authorization", "Bearer "+sendToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		cancels = append(cancels, cancel)
		resps = append(resps, resp)
	}
	defer func() {
		for _, c := range cancels {
			c()
		}
		for _, r := range resps {
			r.Body.Close()
		}
	}()
	status, body := getJSON(t, srv, sendToken, "/v1/events")
	if status != http.StatusServiceUnavailable {
		t.Errorf("stream %d = %d, want 503: %s", maxSSESubscribers+1, status, body)
	}
}

func TestSendLogCompactionEvery500Appends(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sends.jsonl")
	s, err := newSendStore(path, sendKeep)
	if err != nil {
		t.Fatal(err)
	}
	ino := func() uint64 {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Sys().(*syscall.Stat_t).Ino
	}
	for i := 0; i < sendCompactEvery/2-1; i++ {
		if _, _, err := s.do(fmt.Sprintf("k%d", i), func(started func()) (sendResult, error) {
			started()
			return sendResult{ClientID: "c", TS: nowTS(), Status: statusSent}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	before := ino()
	if _, _, err := s.do("klast", func(started func()) (sendResult, error) {
		started()
		return sendResult{ClientID: "klast", TS: nowTS(), Status: statusSent}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if after := ino(); after == before {
		t.Error("file inode unchanged after the 500th append, want a temp+rename compaction")
	}
	s2, err := newSendStore(path, sendKeep)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s2.lookup("klast"); !ok {
		t.Error("klast missing after compaction")
	}
}

func TestClientIDTooLong(t *testing.T) {
	_, _, srv, _ := testBridge(t, nil)
	long := strings.Repeat("x", maxClientID+1)
	status, _ := postJSON(t, srv, sendToken, "/v1/send", fmt.Sprintf(`{"account":"business","chat":"15550100100@s.whatsapp.net","text":"hi","client_id":%q}`, long))
	if status != http.StatusBadRequest {
		t.Errorf("long client_id send = %d, want 400", status)
	}
}

func TestIdempotencyKeyScopesDeviceAndEndpoint(t *testing.T) {
	var sendCalls, reactCalls int32
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "send" && args[1] == "text" {
			atomic.AddInt32(&sendCalls, 1)
			return envOK(`{"id":"S"}`), nil
		}
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "send" && args[1] == "react" {
			atomic.AddInt32(&reactCalls, 1)
			return envOK(`{"id":"R"}`), nil
		}
		if mode == whatsapp.Read && len(args) >= 2 && args[0] == "messages" && args[1] == "show" {
			return envOK(`{"MsgID":"M","ChatJID":"c","SenderJID":"s"}`), nil
		}
		return envOK(`null`), nil
	})
	chatBody := `{"account":"business","chat":"business:15550100100@s.whatsapp.net","text":"x","client_id":"shared-1"}`
	postJSON(t, srv, sendToken, "/v1/send", chatBody)
	if status, _ := postJSON(t, srv, sendToken2, "/v1/send", chatBody); status != http.StatusOK {
		t.Fatalf("second device send = %d", status)
	}
	reactBody := `{"account":"business","chat":"15550100100@s.whatsapp.net","msg":"M","emoji":"👍","client_id":"shared-1"}`
	if status, _ := postJSON(t, srv, sendToken, "/v1/react", reactBody); status != http.StatusOK {
		t.Fatalf("react with same client_id = %d", status)
	}
	if n := atomic.LoadInt32(&sendCalls); n != 2 {
		t.Errorf("send calls = %d, want 2 (one per device)", n)
	}
	if n := atomic.LoadInt32(&reactCalls); n != 1 {
		t.Errorf("react calls = %d, want 1", n)
	}
}

func TestMediaResponseDisposition(t *testing.T) {
	dir := t.TempDir()
	png := filepath.Join(dir, "pic.png")
	if err := os.WriteFile(png, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	txt := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(txt, []byte("txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	pngRow := envOK(fmt.Sprintf(`{"MsgID":"P","ChatJID":"c","LocalPath":%q,"Filename":"pic.png","MimeType":"image/png"}`, png))
	txtRow := envOK(fmt.Sprintf(`{"MsgID":"T","ChatJID":"c","LocalPath":%q,"Filename":"notes.txt","MimeType":"text/plain"}`, txt))
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Read && len(args) >= 2 && args[0] == "messages" && args[1] == "show" {
			for i, a := range args {
				if a == "--id" && i+1 < len(args) && args[i+1] == "T" {
					return txtRow, nil
				}
			}
			return pngRow, nil
		}
		return envOK(`null`), nil
	})
	get := func(msg string) http.Header {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/media/business/c/"+msg, nil)
		req.Header.Set("Authorization", "Bearer "+sendToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", msg, resp.StatusCode)
		}
		return resp.Header
	}
	if h := get("T"); h.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") {
		t.Errorf("text/plain media: nosniff=%q disposition=%q, want nosniff + attachment", h.Get("X-Content-Type-Options"), h.Get("Content-Disposition"))
	}
	if h := get("P"); !strings.HasPrefix(h.Get("Content-Disposition"), "inline") {
		t.Errorf("image/png media disposition = %q, want inline", h.Get("Content-Disposition"))
	}
}

func TestAvatarURLValidation(t *testing.T) {
	fetched := make(chan string, 4)
	var row string
	b, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if len(args) >= 2 && args[0] == "profile" && args[1] == "picture-info" {
			return row, nil
		}
		return envOK(`null`), nil
	})
	b.httpClient = &http.Client{
		Transport:     fetchTransport{fetched: fetched},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	row = envOK(`{"url":"http://pcc.whatsapp.net/pic"}`)
	if status, _ := getJSON(t, srv, sendToken, "/v1/avatar/business/chatA@s.whatsapp.net"); status != http.StatusNotFound {
		t.Errorf("http avatar URL = %d, want 404", status)
	}
	row = envOK(`{"url":"https://evil.example/pic"}`)
	if status, _ := getJSON(t, srv, sendToken, "/v1/avatar/business/chatA@s.whatsapp.net"); status != http.StatusNotFound {
		t.Errorf("foreign host avatar URL = %d, want 404", status)
	}
	select {
	case u := <-fetched:
		t.Errorf("avatar URL was fetched: %s", u)
	default:
	}
}

type fetchTransport struct {
	fetched chan string
}

func (f fetchTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	select {
	case f.fetched <- r.URL.String():
	default:
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader([]byte("x"))), Header: http.Header{}}, nil
}

func TestPollerClearsErrorAndParsesTimestamps(t *testing.T) {
	fail := true
	chats := envOK(`[{"jid":"a@s.whatsapp.net","last_message_ts":"2026-01-02T03:04:05+10:00","unread_count":0},{"jid":"b@s.whatsapp.net","last_message_ts":"2026-01-02T02:04:05Z","unread_count":0}]`)
	b, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Read && len(args) >= 2 && args[0] == "chats" && args[1] == "list" {
			if fail {
				fail = false
				return "", errors.New("wacli chats list: exit status 1")
			}
			return chats, nil
		}
		return envOK(`null`), nil
	})
	_ = srv
	b.pollAccount("business")
	b.pollMu.Lock()
	if b.pollErr["business"] == "" {
		b.pollMu.Unlock()
		t.Fatal("first poll error not recorded")
	}
	b.pollMu.Unlock()
	b.pollAccount("business")
	b.pollMu.Lock()
	errMsg := b.pollErr["business"]
	activity := b.activity["business"]
	b.pollMu.Unlock()
	if errMsg != "" {
		t.Errorf("pollErr not cleared on recovery: %q", errMsg)
	}
	if want := "2026-01-02T02:04:05Z"; activity != want {
		t.Errorf("last activity = %q, want %q (real newest, not lexical)", activity, want)
	}
}

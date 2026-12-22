package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/slack"
)

func parseQuery(q string) url.Values {
	v, _ := url.ParseQuery(q)
	return v
}

const testKey = "testbridgekey-testbridgekey-testbridgekey"

func newTestBridge(t *testing.T, upstream http.HandlerFunc) (*bridge, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	b := newBridge(testKey, "T123TEST")
	b.apiBase = srv.URL + "/api/"
	b.client = srv.Client()
	b.team = slack.WorkspaceToken{XOXC: "xoxc-test", Team: "testteam"}
	b.xoxd = "d-test"
	b.limit = newLimiter(0)
	b.pollEvery = time.Hour
	b.heartbeatEvery = time.Hour
	return b, srv
}

func callAPI(b *bridge, method, query string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/api/"+method+"?"+query, nil)
	w := httptest.NewRecorder()
	b.api(w, r)
	return w
}

func TestCacheHitAvoidsSecondUpstreamCall(t *testing.T) {
	var calls atomic.Int32
	b, _ := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if got := r.PostFormValue("token"); got != "xoxc-test" {
			t.Errorf("upstream token = %q", got)
		}
		w.Write([]byte(`{"ok":true,"members":[{"id":"U1"}]}`))
	})
	w1 := callAPI(b, "users.list", "limit=2")
	w2 := callAPI(b, "users.list", "limit=2")
	if w1.Code != 200 || w2.Code != 200 {
		t.Fatalf("status: %d %d", w1.Code, w2.Code)
	}
	if w2.Body.String() != w1.Body.String() {
		t.Fatalf("cached body differs: %q vs %q", w2.Body.String(), w1.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream called %d times, want 1", calls.Load())
	}
	callAPI(b, "users.list", "limit=3")
	if calls.Load() != 2 {
		t.Fatalf("upstream called %d times after different params, want 2", calls.Load())
	}
}

func TestPostInvalidatesCachedHistory(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	b, _ := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls[r.URL.Path]++
		mu.Unlock()
		if strings.Contains(r.URL.Path, "postMessage") {
			w.Write([]byte(`{"ok":true,"ts":"100.0009"}`))
			return
		}
		w.Write([]byte(`{"ok":true,"messages":[{"ts":"100.0001"}]}`))
	})
	count := func(path string) int {
		mu.Lock()
		defer mu.Unlock()
		return calls[path]
	}
	callAPI(b, "conversations.history", "channel=C1")
	callAPI(b, "conversations.history", "channel=C1")
	callAPI(b, "conversations.history", "channel=C2")
	if got := count("/api/conversations.history"); got != 2 {
		t.Fatalf("history upstream calls = %d, want 2", got)
	}
	callAPI(b, "chat.postMessage", "channel=C1&text=hi")
	callAPI(b, "conversations.history", "channel=C1")
	if got := count("/api/conversations.history"); got != 3 {
		t.Fatalf("history upstream calls after post = %d, want 3", got)
	}
	callAPI(b, "conversations.history", "channel=C2")
	if got := count("/api/conversations.history"); got != 3 {
		t.Fatalf("C2 invalidated by a C1 post: %d upstream calls, want 3", got)
	}
}

func TestUpstream429ServesStaleCache(t *testing.T) {
	var mode atomic.Int32
	var hist atomic.Int32
	b, _ := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		if mode.Load() == 1 {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"ok":false,"error":"ratelimited"}`))
			return
		}
		if strings.Contains(r.URL.Path, "users.list") {
			w.Write([]byte(`{"ok":true,"members":[]}`))
			return
		}
		hist.Add(1)
		w.Write([]byte(`{"ok":true,"messages":[{"ts":"100.0001"}]}`))
	})
	b.cache.ttl = 20 * time.Millisecond

	w1 := callAPI(b, "conversations.history", "channel=C1")
	if w1.Code != 200 || !strings.Contains(w1.Body.String(), "100.0001") {
		t.Fatalf("first call: %d %s", w1.Code, w1.Body.String())
	}
	time.Sleep(30 * time.Millisecond)
	mode.Store(1)

	w2 := callAPI(b, "conversations.history", "channel=C1")
	if w2.Code != 200 || !strings.Contains(w2.Body.String(), "100.0001") {
		t.Fatalf("429 should serve stale: %d %s", w2.Code, w2.Body.String())
	}
	if hist.Load() != 1 {
		t.Fatalf("upstream history calls = %d, want 1", hist.Load())
	}
	w3 := callAPI(b, "conversations.history", "channel=C1")
	if w3.Code != 200 || hist.Load() != 1 {
		t.Fatalf("after remembered 429: %d, upstream calls %d", w3.Code, hist.Load())
	}
	w4 := callAPI(b, "users.list", "limit=1")
	if w4.Code != http.StatusTooManyRequests {
		t.Fatalf("no stale -> want 429, got %d", w4.Code)
	}
	if ra := w4.Header().Get("Retry-After"); ra == "" {
		t.Fatal("missing Retry-After on the 429 sent to the client")
	}
}

func TestLimiterThrottlesPerMethod(t *testing.T) {
	l := newLimiter(50)
	start := time.Now()
	for i := 0; i < 7; i++ {
		l.wait("users.list")
	}
	if d := time.Since(start); d < 30*time.Millisecond {
		t.Fatalf("7 calls at 50/s burst 5 should take ~40ms, took %v", d)
	}
	start = time.Now()
	for i := 0; i < 5; i++ {
		l.wait("chat.postMessage")
	}
	if d := time.Since(start); d > 20*time.Millisecond {
		t.Fatalf("fresh bucket burst took %v", d)
	}
	l0 := newLimiter(0)
	start = time.Now()
	for i := 0; i < 100; i++ {
		l0.wait("users.list")
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("disabled limiter blocked for %v", d)
	}
}

func TestCacheBoundEvictsOldest(t *testing.T) {
	c := newRespCache(time.Minute, 2)
	c.put("k1", []byte("A"))
	c.put("k2", []byte("B"))
	c.put("k3", []byte("C"))
	if _, ok := c.fresh("k1"); ok {
		t.Fatal("oldest entry survived eviction")
	}
	if got, ok := c.fresh("k3"); !ok || string(got) != "C" {
		t.Fatalf("newest entry missing: %q %v", got, ok)
	}
}

func TestCacheKeyExcludesToken(t *testing.T) {
	a := parseQuery("channel=C1&token=secret")
	bv := parseQuery("channel=C1")
	if cacheKey("conversations.history", a) != cacheKey("conversations.history", bv) {
		t.Fatal("token leaked into the cache key")
	}
}

func TestParseCountsDefensive(t *testing.T) {
	counts := parseCounts([]byte(`{"ok":true,` +
		`"channels":[{"id":"C1","latest":{"ts":"123.0004"},"unread_count":3}],` +
		`"ims":[{"id":"D1","latest":"234.0001","unread_count":1,"mention_count":2}],` +
		`"mpims":[]}`))
	if counts["C1"].Latest != "123.0004" || counts["C1"].Unread != 3 {
		t.Fatalf("C1 = %+v", counts["C1"])
	}
	if counts["D1"].Latest != "234.0001" || counts["D1"].Mentions != 2 {
		t.Fatalf("D1 = %+v", counts["D1"])
	}
	if parseCounts([]byte(`{"ok":false}`)) == nil {
		t.Fatal("empty counts should still parse (defensively)")
	}
}

func countsBody(prefix string) string {
	return `{"ok":true,"channels":[` +
		`{"id":"C1","latest":"` + prefix + `.0001","unread_count":2},` +
		`{"id":"C2","latest":"200.0001","unread_count":0}]}`
}

func sseConnect(t *testing.T, b *bridge, lastEventID string) (<-chan string, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.serveEvents(w, r)
	}))
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+b.key)
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	ctx, cancel := context.WithCancel(context.Background())
	req = req.WithContext(ctx)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("sse status %d", resp.StatusCode)
	}
	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	return lines, func() { cancel(); srv.Close() }
}

func readEvent(t *testing.T, lines <-chan string) []string {
	t.Helper()
	var ev []string
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("stream closed while reading event, got %v", ev)
			}
			if l == "" {
				return ev
			}
			ev = append(ev, l)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out reading SSE event, got %v", ev)
		}
	}
}

func dataPayload(t *testing.T, ev []string) map[string]any {
	t.Helper()
	for _, l := range ev {
		if strings.HasPrefix(l, "data: ") {
			var m map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(l, "data: ")), &m); err != nil {
				t.Fatalf("bad data line %q: %v", l, err)
			}
			return m
		}
	}
	t.Fatalf("no data line in %v", ev)
	return nil
}

func TestSSEResetReplayAndLive(t *testing.T) {
	var mu sync.Mutex
	body := countsBody("100")
	b, _ := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := body
		mu.Unlock()
		w.Write([]byte(s))
	})
	setBody := func(s string) { mu.Lock(); body = s; mu.Unlock() }

	b.pollOnce()
	setBody(countsBody("101"))
	b.pollOnce()

	lines, cancel := sseConnect(t, b, "")
	ev := readEvent(t, lines)
	if !containsLine(ev, "event: reset") {
		t.Fatalf("fresh client should get a reset, got %v", ev)
	}
	setBody(countsBody("102"))
	b.pollOnce()
	ev = readEvent(t, lines)
	m := dataPayload(t, ev)
	if m["id"].(float64) != 2 || m["kind"] != "msg" || m["chat"] != "C1" || m["ts"] != "102.0001" {
		t.Fatalf("live event = %v", m)
	}
	if m["account"] != "slack:T123TEST" {
		t.Fatalf("account = %v", m["account"])
	}
	cancel()

	lines, cancel = sseConnect(t, b, "1")
	ev = readEvent(t, lines)
	m = dataPayload(t, ev)
	if m["id"].(float64) != 2 || m["kind"] != "msg" {
		t.Fatalf("replay = %v", ev)
	}
	cancel()

	lines, cancel = sseConnect(t, b, "0")
	ev = readEvent(t, lines)
	if !containsLine(ev, "event: reset") {
		t.Fatalf("old id should get a reset, got %v", ev)
	}
	cancel()
}

func TestSSEReadEvent(t *testing.T) {
	var mu sync.Mutex
	body := `{"ok":true,"channels":[{"id":"C1","latest":"100.0001","unread_count":2}]}`
	b, _ := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := body
		mu.Unlock()
		w.Write([]byte(s))
	})
	b.pollOnce()
	setBody := func(s string) { mu.Lock(); body = s; mu.Unlock() }
	setBody(`{"ok":true,"channels":[{"id":"C1","latest":"100.0002","unread_count":2}]}`)
	b.pollOnce()
	setBody(`{"ok":true,"channels":[{"id":"C1","latest":"100.0002","unread_count":0}]}`)
	b.pollOnce()

	lines, cancel := sseConnect(t, b, "1")
	ev := readEvent(t, lines)
	m := dataPayload(t, ev)
	if m["kind"] != "read" || m["chat"] != "C1" || m["ts"] != "100.0002" {
		t.Fatalf("read event = %v", m)
	}
	if m["id"].(float64) != 2 {
		t.Fatalf("ids must increase monotonically, got %v", m["id"])
	}
	cancel()
}

func TestSSEUnauthenticated(t *testing.T) {
	b, _ := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {})
	r := httptest.NewRequest(http.MethodGet, "/events", nil)
	w := httptest.NewRecorder()
	b.serveEvents(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /events = %d, want 401", w.Code)
	}
}

func containsLine(ev []string, want string) bool {
	for _, l := range ev {
		if l == want {
			return true
		}
	}
	return false
}

func TestStartupCredentialsSurviveMetadataRemoval(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(bin, "yeo-key")
	body := "#!/bin/sh\nprintf 'XOXD=fixture-shared\\nXOXC_T123TEST=fixture-startup\\nXOXD_T123TEST=fixture-override\\n'\nrm -- \"$0\"\n"
	if err := os.WriteFile(helper, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "slack-workspaces.json")
	metadata := `{"workspaces":{"T123TEST":{"team":"testteam"}},"cookie_fields":{"T123TEST":"XOXD_T123TEST"}}`
	if err := os.WriteFile(path, []byte(metadata), 0600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	b, _ := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.PostFormValue("token") != "fixture-startup" || r.Header.Get("Cookie") != "d=fixture-override" {
			t.Error("startup credentials changed")
		}
		w.Write([]byte(`{"ok":true}`))
	})
	if err := b.loadTeam(path, "T123TEST"); err != nil {
		t.Fatal("startup credentials unavailable")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(helper); !os.IsNotExist(err) {
		t.Fatal("startup must invoke the helper once")
	}
	for i := 0; i < 2; i++ {
		if w := callAPI(b, "auth.test", ""); w.Code != http.StatusOK {
			t.Fatal("in-memory API credentials unavailable")
		}
		b.pollOnce()
	}
	if calls.Load() != 4 {
		t.Fatal("API calls or polling stopped after metadata removal")
	}
}

package superhuman

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	oldAccess  = "test-access-old"
	newAccess  = "test-access-new"
	oldRefresh = "test-refresh-old"
	newRefresh = "test-refresh-new"
)

type rpcReq struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	} `json:"params"`
}

type fakeMCP struct {
	t         *testing.T
	mu        sync.Mutex
	sse       bool
	accept    string
	calls     []rpcReq
	sessions  []string
	auths     []string
	failFirst []int
	result    func(r rpcReq) any
}

func (f *fakeMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	var req rpcReq
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Errorf("bad request body: %s", body)
	}
	f.calls = append(f.calls, req)
	f.sessions = append(f.sessions, r.Header.Get("Mcp-Session-Id"))
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	if r.Header.Get("Accept") != "application/json, text/event-stream" {
		f.t.Errorf("Accept = %q", r.Header.Get("Accept"))
	}
	if len(f.failFirst) > 0 {
		code := f.failFirst[0]
		f.failFirst = f.failFirst[1:]
		http.Error(w, "nope", code)
		return
	}
	if f.accept != "" && r.Header.Get("Authorization") != "Bearer "+f.accept {
		http.Error(w, "bad token "+r.Header.Get("Authorization"), http.StatusUnauthorized)
		return
	}
	if req.Method == "initialize" {
		w.Header().Set("Mcp-Session-Id", "sess-1")
	}
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any = map[string]any{}
	switch req.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": ProtocolVersion, "capabilities": map[string]any{}}
	case "tools/list":
		result = map[string]any{"tools": []map[string]any{{"name": "list_accounts"}, {"name": "list_threads"}}}
	case "tools/call":
		if f.result != nil {
			result = f.result(req)
		} else {
			result = map[string]any{"structuredContent": map[string]any{"tool": req.Params.Name, "args": req.Params.Arguments}}
		}
	}
	msg, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req.ID), "result": result})
	if f.sse {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(msg)
}

func (f *fakeMCP) methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, c.Method)
	}
	return out
}

func newTestClient(srv *httptest.Server, auth TokenSource) *Client {
	c := New(srv.URL, auth)
	c.Sleep = func(time.Duration) {}
	return c
}

func TestInitializeSessionAndJSON(t *testing.T) {
	fake := &fakeMCP{t: t}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	c := newTestClient(srv, StaticToken("test-static"))

	out, err := c.CallTool(context.Background(), "list_threads", map[string]any{"labels": []string{"INBOX"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Tool string         `json:"tool"`
		Args map[string]any `json:"args"`
	}
	if err := json.Unmarshal(out, &got); err != nil || got.Tool != "list_threads" || got.Args["labels"] == nil {
		t.Fatalf("structuredContent not returned: %s", out)
	}
	want := []string{"initialize", "notifications/initialized", "tools/call"}
	if m := fake.methods(); strings.Join(m, ",") != strings.Join(want, ",") {
		t.Fatalf("methods = %v, want %v", m, want)
	}
	if fake.sessions[0] != "" || fake.sessions[1] != "sess-1" || fake.sessions[2] != "sess-1" {
		t.Fatalf("session ids = %v, want initialize without and the rest with sess-1", fake.sessions)
	}
	if fake.auths[2] != "Bearer test-static" {
		t.Fatalf("auth = %q", fake.auths[2])
	}
	if _, err := c.ListTools(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.methods()); n != 4 {
		t.Fatalf("second call re-initialized: %v", fake.methods())
	}
}

func TestSSEResponses(t *testing.T) {
	fake := &fakeMCP{t: t, sse: true}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	c := newTestClient(srv, StaticToken("test-static"))
	tools, err := c.ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 || tools[0].Name != "list_accounts" {
		t.Fatalf("tools = %+v", tools)
	}
	out, err := c.CallTool(context.Background(), "list_accounts", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"tool":"list_accounts"`) {
		t.Fatalf("SSE tool result = %s", out)
	}
}

func TestReadSSEMultiLineAndLargeData(t *testing.T) {
	big := strings.Repeat("x", 200000)
	stream := "data: {\"jsonrpc\":\"2.0\",\n" +
		"data: \"id\":7,\"result\":{\"v\":\"" + big + "\"}}\n\n"
	msg, err := readSSE(strings.NewReader(stream), 7)
	if err != nil || msg == nil {
		t.Fatalf("readSSE = %v, %v", msg, err)
	}
	if !strings.Contains(string(msg.Result), big) {
		t.Fatal("large SSE payload truncated")
	}
}

func TestToolResultFallbacks(t *testing.T) {
	out, err := ToolResult("x", json.RawMessage(`{"content":[{"type":"text","text":"{\"a\":1}"}]}`))
	if err != nil || string(out) != `{"a":1}` {
		t.Fatalf("JSON text = %s, %v", out, err)
	}
	out, err = ToolResult("x", json.RawMessage(`{"content":[{"type":"text","text":"plain words"}]}`))
	if err != nil || string(out) != `{"text":"plain words"}` {
		t.Fatalf("plain text = %s, %v", out, err)
	}
	if _, err := ToolResult("x", json.RawMessage(`{"isError":true,"content":[{"type":"text","text":"bad args"}]}`)); err == nil || !strings.Contains(err.Error(), "bad args") {
		t.Fatalf("isError = %v", err)
	}
}

func TestRetriesTransientOnlyWhenSafe(t *testing.T) {
	fake := &fakeMCP{t: t}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	c := newTestClient(srv, StaticToken("test-static"))
	if err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}

	fake.failFirst = []int{503, 429}
	if _, err := c.CallTool(context.Background(), "list_threads", nil, true); err != nil {
		t.Fatalf("read tool should retry 503 then 429: %v", err)
	}

	fake.failFirst = []int{503}
	before := len(fake.methods())
	if _, err := c.CallTool(context.Background(), "create_or_update_draft", nil, false); err == nil {
		t.Fatal("write tool must not retry a 5xx")
	}
	if n := len(fake.methods()) - before; n != 1 {
		t.Fatalf("write tool sent %d requests, want 1", n)
	}

	fake.failFirst = []int{429}
	if _, err := c.CallTool(context.Background(), "create_or_update_draft", nil, false); err != nil {
		t.Fatalf("429 is safe to retry for any tool: %v", err)
	}
}

func writeCreds(t *testing.T, dir string, expiresAt int64, issuer string) string {
	t.Helper()
	path := filepath.Join(dir, ".credentials.json")
	creds := map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "test-claude-sibling", "scopes": []string{"a<b"}},
		"mcpOAuth": map[string]any{
			"other|1": map[string]any{"serverName": "other", "accessToken": "test-other"},
			"superhuman|abc": map[string]any{
				"serverName":     "superhuman",
				"accessToken":    oldAccess,
				"refreshToken":   oldRefresh,
				"expiresAt":      expiresAt,
				"clientId":       "client-1",
				"serverUrl":      "https://mcp.example.test/mcp",
				"issuer":         issuer,
				"redirectUri":    "http://localhost:1/callback",
				"discoveryState": map[string]any{"authorizationServerUrl": issuer, "oauthMetadataFound": true},
			},
		},
	}
	b, _ := json.Marshal(creds)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type fakeAuthServer struct {
	mu       sync.Mutex
	forms    []url.Values
	status   int
	rotate   bool
	wellKnow int
}

func (a *fakeAuthServer) handler(base func() string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.wellKnow++
		a.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]string{"token_endpoint": base() + "/custom/token"})
	})
	mux.HandleFunc("/custom/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		a.mu.Lock()
		a.forms = append(a.forms, r.PostForm)
		status := a.status
		a.mu.Unlock()
		if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			http.Error(w, "bad content type", 400)
			return
		}
		if status != 0 {
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"error":"invalid_grant","error_description":"refresh token %s is dead"}`, r.PostForm.Get("refresh_token"))
			return
		}
		resp := map[string]any{"access_token": newAccess, "expires_in": 3600, "token_type": "Bearer"}
		if a.rotate {
			resp["refresh_token"] = newRefresh
		}
		json.NewEncoder(w).Encode(resp)
	})
	return mux
}

func readEntry(t *testing.T, path string) (map[string]any, map[string]any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(b, &top); err != nil {
		t.Fatal(err)
	}
	entry := top["mcpOAuth"].(map[string]any)["superhuman|abc"].(map[string]any)
	return top, entry
}

func TestRefreshExpiredTokenWritesBackAtomically(t *testing.T) {
	as := &fakeAuthServer{rotate: true}
	var authSrv *httptest.Server
	authSrv = httptest.NewServer(as.handler(func() string { return authSrv.URL }))
	defer authSrv.Close()
	fake := &fakeMCP{t: t, accept: newAccess}
	mcp := httptest.NewServer(fake)
	defer mcp.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	path := writeCreds(t, dir, now.Add(-time.Hour).UnixMilli(), authSrv.URL)
	auth := &FileAuth{Path: path, Now: func() time.Time { return now }}
	c := newTestClient(mcp, auth)

	if _, err := c.CallTool(context.Background(), "list_accounts", nil, true); err != nil {
		t.Fatal(err)
	}
	if len(as.forms) != 1 {
		t.Fatalf("refresh POSTs = %d, want 1", len(as.forms))
	}
	f := as.forms[0]
	if f.Get("grant_type") != "refresh_token" || f.Get("refresh_token") != oldRefresh || f.Get("client_id") != "client-1" || f.Get("resource") != "https://mcp.example.test/mcp" {
		t.Fatalf("refresh form = %v", f)
	}
	if as.wellKnow == 0 {
		t.Fatal("token endpoint was not discovered from the issuer metadata")
	}
	for _, a := range fake.auths {
		if a != "Bearer "+newAccess {
			t.Fatalf("MCP saw %q, want the refreshed token", a)
		}
	}

	top, entry := readEntry(t, path)
	if entry["accessToken"] != newAccess || entry["refreshToken"] != newRefresh {
		t.Fatalf("tokens not written back: %v", entry)
	}
	if exp := int64(entry["expiresAt"].(float64)); exp != now.Add(time.Hour).UnixMilli() {
		t.Fatalf("expiresAt = %d, want ms %d", exp, now.Add(time.Hour).UnixMilli())
	}
	if entry["redirectUri"] != "http://localhost:1/callback" || entry["clientId"] != "client-1" || entry["discoveryState"] == nil {
		t.Fatalf("entry siblings lost: %v", entry)
	}
	claude := top["claudeAiOauth"].(map[string]any)
	if claude["accessToken"] != "test-claude-sibling" || claude["scopes"].([]any)[0] != "a<b" {
		t.Fatalf("top-level sibling changed: %v", claude)
	}
	if _, ok := top["mcpOAuth"].(map[string]any)["other|1"]; !ok {
		t.Fatal("other MCP entry lost")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, ".credentials-*.tmp"))
	if len(leftovers) != 0 {
		t.Fatalf("temp files left: %v", leftovers)
	}
}

func TestRefreshKeepsSecondsUnitAndRefreshTokenWhenNotRotated(t *testing.T) {
	as := &fakeAuthServer{}
	var authSrv *httptest.Server
	authSrv = httptest.NewServer(as.handler(func() string { return authSrv.URL }))
	defer authSrv.Close()
	dir := t.TempDir()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	path := writeCreds(t, dir, now.Add(30*time.Second).Unix(), authSrv.URL)
	auth := &FileAuth{Path: path, Now: func() time.Time { return now }}
	tok, err := auth.Token(context.Background())
	if err != nil || tok != newAccess {
		t.Fatalf("Token = %q, %v; within 60s of expiry must refresh", tok, err)
	}
	_, entry := readEntry(t, path)
	if entry["refreshToken"] != oldRefresh {
		t.Fatalf("refresh token changed without rotation: %v", entry["refreshToken"])
	}
	if exp := int64(entry["expiresAt"].(float64)); exp != now.Add(time.Hour).Unix() {
		t.Fatalf("expiresAt = %d, want seconds %d", exp, now.Add(time.Hour).Unix())
	}
}

func TestUnauthorizedRefreshesOnceAndRetries(t *testing.T) {
	as := &fakeAuthServer{rotate: true}
	var authSrv *httptest.Server
	authSrv = httptest.NewServer(as.handler(func() string { return authSrv.URL }))
	defer authSrv.Close()
	fake := &fakeMCP{t: t, accept: newAccess}
	mcp := httptest.NewServer(fake)
	defer mcp.Close()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	path := writeCreds(t, t.TempDir(), now.Add(24*time.Hour).UnixMilli(), authSrv.URL)
	c := newTestClient(mcp, &FileAuth{Path: path, Now: func() time.Time { return now }})

	if _, err := c.CallTool(context.Background(), "list_accounts", nil, true); err != nil {
		t.Fatal(err)
	}
	if len(as.forms) != 1 {
		t.Fatalf("refresh POSTs = %d, want exactly 1", len(as.forms))
	}
	if fake.auths[0] != "Bearer "+oldAccess || fake.auths[1] != "Bearer "+newAccess {
		t.Fatalf("auth sequence = %v", fake.auths)
	}
	if _, entry := readEntry(t, path); entry["accessToken"] != newAccess {
		t.Fatal("refreshed token not saved")
	}

	fake.accept = "test-never-valid"
	_, err := c.CallTool(context.Background(), "list_accounts", nil, true)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("second rejection should fail with 401, got %v", err)
	}
	if len(as.forms) != 2 {
		t.Fatalf("refresh POSTs = %d, want one more refresh then give up", len(as.forms))
	}
}

func TestErrorsNeverLeakTokens(t *testing.T) {
	as := &fakeAuthServer{status: http.StatusBadRequest}
	var authSrv *httptest.Server
	authSrv = httptest.NewServer(as.handler(func() string { return authSrv.URL }))
	defer authSrv.Close()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	path := writeCreds(t, t.TempDir(), now.Add(-time.Hour).UnixMilli(), authSrv.URL)

	fake := &fakeMCP{t: t}
	mcp := httptest.NewServer(fake)
	defer mcp.Close()
	c := newTestClient(mcp, &FileAuth{Path: path, Now: func() time.Time { return now }})
	_, err := c.CallTool(context.Background(), "list_accounts", nil, true)
	if err == nil {
		t.Fatal("expected refresh failure")
	}
	for _, secret := range []string{oldAccess, oldRefresh, newAccess} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks a token: %v", err)
		}
	}
	if !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("error should name the OAuth error code: %v", err)
	}

	fake.result = func(r rpcReq) any {
		return map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": "token test-static-secret rejected"}}}
	}
	c2 := newTestClient(mcp, StaticToken("test-static-secret"))
	_, err = c2.CallTool(context.Background(), "list_accounts", nil, true)
	if err == nil || strings.Contains(err.Error(), "test-static-secret") {
		t.Fatalf("tool error must redact the token: %v", err)
	}
}

func TestMissingLogin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "creds.json")
	os.WriteFile(path, []byte(`{"mcpOAuth":{"other|1":{"serverName":"other"}}}`), 0o600)
	if _, err := (&FileAuth{Path: path}).Token(context.Background()); err != ErrNoLogin {
		t.Fatalf("err = %v, want ErrNoLogin", err)
	}
}

func TestExpiredSessionReinitializes(t *testing.T) {
	fake := &fakeMCP{t: t}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	c := newTestClient(srv, StaticToken("test-static"))
	if err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	fake.failFirst = []int{404}
	if _, err := c.CallTool(context.Background(), "list_accounts", nil, true); err != nil {
		t.Fatal(err)
	}
	want := "initialize,notifications/initialized,tools/call,initialize,notifications/initialized,tools/call"
	if got := strings.Join(fake.methods(), ","); got != want {
		t.Fatalf("methods = %s, want %s", got, want)
	}
}

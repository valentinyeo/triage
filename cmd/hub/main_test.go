package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/slack"
)

const testKey = "test-send-token-00000000000000000000000000000000"
const testWAKey = "test-send-token-11111111111111111111111111111111"

const slackChat = "slack:TTESTA:C1"

type slackFixture struct {
	mu              sync.Mutex
	calls           map[string]int
	forms           map[string][]url.Values
	latest          string
	unread          int
	failSend        bool
	rateHistory     bool
	unsupportedMark bool
	usersCounts     string
	clientCounts    string
	rateCounts      bool
	icon            map[string]any
	iconError       bool
	imageBody       string
	imageType       string
	imageStatus     int
	imageRedirect   string
	imageRetryAfter string
	imagePaths      []string
	imageAuth       string
	imageCookie     string
	historyBody     string
	deleteError     string
	usersPages      map[string]string
	repliesBody     string
	repliesPages    map[string]string
	emoji           map[string]string
	emojiError      string
	emojiStatus     int
	external        bool
}

func newFixtureHub(t *testing.T) (*hub, *slackFixture) {
	t.Helper()
	f := &slackFixture{calls: map[string]int{}, forms: map[string][]url.Values{}, latest: "1700000002.000002", unread: 2}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Error("Slack request method")
		}
		if r.ParseForm() != nil {
			t.Error("Slack form")
		}
		if r.Form.Get("token") != "fixture-token-a" {
			t.Error("Slack token mismatch")
		}
		if r.Header.Get("Cookie") != "d=fixture-cookie-override" {
			t.Error("workspace cookie override missing")
		}
		method := strings.TrimPrefix(r.URL.Path, "/api/")
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls[method]++
		f.forms[method] = append(f.forms[method], r.Form)
		switch method {
		case "emoji.list":
			status := f.emojiStatus
			if status == 0 {
				status = http.StatusOK
			}
			if f.emojiError != "" {
				writeJSON(w, status, map[string]any{"ok": false, "error": f.emojiError})
				return
			}
			writeJSON(w, status, map[string]any{"ok": true, "emoji": f.emoji})
		case "team.info":
			if f.iconError {
				io.WriteString(w, `{"ok":false,"error":"fixture private icon error"}`)
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true, "team": map[string]any{"name": "Fixture Workspace", "icon": f.icon}})
		case "users.list":
			if f.usersPages != nil {
				page, ok := f.usersPages[r.Form.Get("cursor")]
				if !ok {
					t.Error("unexpected users cursor")
				}
				io.WriteString(w, page)
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true, "members": []any{map[string]any{"id": "U1", "profile": map[string]string{"display_name": "Fixture Peer"}}, map[string]any{"id": "SELF", "name": "Fixture Self"}}})
		case "conversations.list":
			if r.Form.Get("types") != "im,mpim,public_channel,private_channel" {
				t.Error("conversation types")
			}
			if f.external {
				io.WriteString(w, `{"ok":true,"channels":[{"id":"D2","user":"UEXT00001","is_im":true}]}`)
				return
			}
			io.WriteString(w, `{"ok":true,"channels":[{"id":"C1","name":"fixture-channel","is_member":true},{"id":"D1","user":"U1","is_im":true},{"id":"M1","name":"fixture-group","is_mpim":true},{"id":"CPRIVATE","name":"fixture-private","is_member":true,"is_private":true},{"id":"COTHER","name":"not-a-member"},{"id":"COLD","name":"fixture-archived","is_member":true,"is_archived":true}]}`)
		case "client.counts":
			if f.rateCounts {
				w.Header().Set("Retry-After", "60")
				writeJSON(w, 429, map[string]bool{"ok": false})
				return
			}
			if f.clientCounts != "" {
				io.WriteString(w, f.clientCounts)
				return
			}
			io.WriteString(w, `{"ok":true}`)
		case "users.counts":
			if f.usersCounts != "" {
				io.WriteString(w, f.usersCounts)
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true, "channels": []any{map[string]any{"id": "C1", "latest": map[string]string{"ts": f.latest}, "unread_count": f.unread}}, "ims": []any{map[string]any{"id": "D1", "latest": "1700000001.000001", "unread_count": 1}}, "groups": []any{map[string]any{"id": "CPRIVATE", "latest": "1699999999.000001", "unread_count": 3}}})
		case "conversations.history":
			if f.historyBody != "" {
				io.WriteString(w, f.historyBody)
				return
			}
			if f.rateHistory {
				w.Header().Set("Retry-After", "60")
				writeJSON(w, 429, map[string]any{"ok": false})
				return
			}
			if r.Form.Get("limit") == "1" {
				if ts := r.Form.Get("oldest"); ts != "" {
					switch ts {
					case "1700000002.000002":
						io.WriteString(w, `{"ok":true,"messages":[{"ts":"1700000002.000002","user":"SELF","text":"fixture newest"}]}`)
					case "1700000001.000001":
						io.WriteString(w, `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"fixture parent"}]}`)
					default:
						io.WriteString(w, `{"ok":true,"messages":[]}`)
					}
					return
				}
				io.WriteString(w, `{"ok":true,"messages":[{"ts":"1700000002.000002"}]}`)
				return
			}
			if f.external {
				io.WriteString(w, `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"UEXT00001","text":"guest hello","reactions":[{"name":"eyes","users":["UEXT00001"],"count":1}]}]}`)
				return
			}
			io.WriteString(w, `{"ok":true,"messages":[{"ts":"1700000002.000002","user":"SELF","text":"fixture newest"},{"ts":"1700000001.000001","user":"U1","text":"fixture parent","reply_count":1,"reactions":[{"name":"eyes","users":["SELF"],"count":1}]}]}`)
		case "users.info":
			if r.Form.Get("user") != "UEXT00001" {
				io.WriteString(w, `{"ok":false,"error":"user_not_found"}`)
				return
			}
			io.WriteString(w, `{"ok":true,"user":{"id":"UEXT00001","profile":{"display_name":"Guest Person"}}}`)
		case "conversations.replies":
			if f.repliesPages != nil {
				page, ok := f.repliesPages[r.Form.Get("cursor")]
				if !ok {
					t.Error("unexpected replies cursor")
				}
				io.WriteString(w, page)
				return
			}
			if f.repliesBody != "" {
				io.WriteString(w, f.repliesBody)
				return
			}
			io.WriteString(w, `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"fixture parent","reply_count":1,"reactions":[{"name":"eyes","users":["SELF"],"count":1}]},{"ts":"1700000001.500001","thread_ts":"1700000001.000001","user":"U1","text":"fixture reply"}]}`)
		case "chat.postMessage":
			if f.failSend {
				io.WriteString(w, `{"ok":false,"error":"fixture private message must not escape"}`)
				return
			}
			io.WriteString(w, `{"ok":true,"ts":"1700000003.000003"}`)
		case "conversations.mark":
			if f.unsupportedMark {
				io.WriteString(w, `{"ok":false,"error":"missing_scope"}`)
				return
			}
			io.WriteString(w, `{"ok":true}`)
		case "chat.delete":
			if f.deleteError != "" {
				writeJSON(w, 200, map[string]any{"ok": false, "error": f.deleteError})
				return
			}
			switch r.Form.Get("ts") {
			case "1700000002.000002", "1700000001.500001":
				writeJSON(w, 200, map[string]any{"ok": true, "ts": r.Form.Get("ts")})
			default:
				writeJSON(w, 200, map[string]any{"ok": false, "error": "message_not_found"})
			}
		case "reactions.add", "reactions.remove":
			io.WriteString(w, `{"ok":true}`)
		default:
			t.Errorf("unexpected Slack method %s", method)
			writeJSON(w, 500, map[string]bool{"ok": false})
		}
	}))
	t.Cleanup(srv.Close)
	cfg := slack.Config{XOXD: "fixture-cookie-shared", Workspaces: map[string]slack.WorkspaceToken{"TTESTA": {XOXC: "fixture-token-a", XOXD: "fixture-cookie-override", UserID: "SELF"}}}
	team := newSlackTeam("TTESTA", cfg.Workspaces["TTESTA"], cfg.Cookie(cfg.Workspaces["TTESTA"]))
	team.apiBase = srv.URL + "/api/"
	team.client = srv.Client()
	team.limit = newLimiter(0)
	h := newHub(testKey)
	h.teams["TTESTA"] = team
	h.teamIDs = []string{"TTESTA"}
	return h, f
}

func request(h *hub, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/v1/wazig/"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+testKey)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func decodeRows(t *testing.T, w *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var rows []map[string]any
	if json.Unmarshal(w.Body.Bytes(), &rows) != nil || rows == nil {
		t.Fatal("invalid array response")
	}
	return rows
}

func attachWA(t *testing.T, h *hub, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testWAKey {
			t.Error("wa-bridge credential mismatch")
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	h.waURL, _ = url.Parse(srv.URL)
	h.waKey = testWAKey
}

func TestAuth(t *testing.T) {
	h := newHub(testKey)
	for _, auth := range []string{"", testKey, "Bearer wrong", "Basic " + testKey} {
		r := httptest.NewRequest("GET", "/v1/wazig/chats", nil)
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("unauthorized status %d", w.Code)
		}
	}
	if w := request(h, "GET", "chats", ""); w.Code != 200 || w.Body.String() != "[]\n" {
		t.Fatal("authorized empty chats")
	}
	path := filepath.Join(t.TempDir(), "fixture-key")
	if os.WriteFile(path, []byte("short"), 0600) != nil {
		t.Fatal("write key")
	}
	if _, err := readKey(path); err == nil {
		t.Fatal("short key accepted")
	}
	if os.WriteFile(path, []byte(testKey+"\n"), 0600) != nil {
		t.Fatal("write key")
	}
	if key, err := readKey(path); err != nil || key != testKey {
		t.Fatal("valid key rejected")
	}
}

func TestRequestAccessLog(t *testing.T) {
	h, _ := newFixtureHub(t)
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)

	rows := decodeRows(t, request(h, "GET", "chats?chat="+url.QueryEscape(slackChat)+"&key="+url.QueryEscape(testKey), ""))
	if len(rows) == 0 {
		t.Fatal("missing fixture chats")
	}
	want := []string{fmt.Sprintf("req method=GET path=/v1/wazig/chats status=200 rows=%d ms=", len(rows))}
	for _, path := range []string{"chats", "media/" + slackChat + "/private-message", "avatar/" + slackChat, "workspace-icon/TTESTA"} {
		r := httptest.NewRequest("GET", "/v1/wazig/"+path, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthorized status %d", w.Code)
		}
		if strings.HasPrefix(path, "media/") {
			path = "media/..."
		} else if strings.HasPrefix(path, "avatar/") {
			path = "avatar/..."
		} else if strings.HasPrefix(path, "workspace-icon/") {
			path = "workspace-icon/..."
		}
		want = append(want, "req method=GET path=/v1/wazig/"+path+" status=401 rows=-1 ms=")
	}
	logged := output.String()
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(logged), "\n") {
		if !strings.Contains(line, "slack_timing ") {
			lines = append(lines, line)
		}
	}
	if len(lines) != len(want) {
		t.Fatalf("got %d access log lines, want %d", len(lines), len(want))
	}
	for i, expected := range want {
		if !strings.Contains(lines[i], expected) {
			t.Fatalf("access log line %d missing %q", i, expected)
		}
	}
	for _, secret := range []string{testKey, slackChat, "private-message", "TTESTA", "?", "Authorization"} {
		if strings.Contains(logged, secret) {
			t.Fatal("access log contains sensitive request data")
		}
	}
	for _, row := range rows {
		if id, ok := row["jid"].(string); !ok || id == "" || strings.Contains(logged, id) {
			t.Fatal("missing chat id or access log contains chat id")
		}
	}
}

func TestMergedChatsProvidersMembershipAndSort(t *testing.T) {
	h, _ := newFixtureHub(t)
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chats" || r.URL.Query().Get("archived") != "false" {
			t.Error("WhatsApp chats route")
		}
		io.WriteString(w, `[{"jid":"fixture:peer@s.whatsapp.net","name":"Fixture WA","last_message_ts":"2023-11-15T01:13:23+03:00","unread_count":0}]`)
	})
	rows := decodeRows(t, request(h, "GET", "chats?archived=false&limit=500", ""))
	if len(rows) != 5 || rows[0]["jid"] != "fixture:peer@s.whatsapp.net" || rows[0]["provider"] != "whatsapp" || rows[1]["jid"] != slackChat {
		t.Fatalf("merged rows: %#v", rows)
	}
	for _, row := range rows {
		id := row["jid"].(string)
		if strings.HasPrefix(id, "slack:") && row["provider"] != "slack" {
			t.Fatal("Slack provider missing")
		}
		if id == "slack:TTESTA:D1" && row["name"] != "Fixture Peer" {
			t.Fatal("DM user name")
		}
		if id == slackChat && (row["unread_count"] != float64(2) || row["last_message_ts"] != "2023-11-14T22:13:22.000002Z") {
			t.Fatal("counts mapping")
		}
		if id == "slack:TTESTA:COTHER" || id == "slack:TTESTA:COLD" {
			t.Fatal("membership/archive filtering")
		}
	}
	rows = decodeRows(t, request(h, "GET", "chats?archived=false&limit=1", ""))
	if len(rows) != 1 || rows[0]["provider"] != "whatsapp" {
		t.Fatal("merged global limit")
	}
}

func TestSlackChatsClientCountsLatest(t *testing.T) {
	for _, list := range []string{"channels", "mpims", "ims"} {
		t.Run(list, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.PostFormValue("token") != "fixture-token-a" || r.Header.Get("Cookie") != "d=fixture-cookie-shared" {
					t.Error("Slack request credentials or method")
				}
				switch r.URL.Path {
				case "/api/team.info":
					io.WriteString(w, `{"ok":true,"team":{"name":"Fixture Workspace"}}`)
				case "/api/users.list":
					io.WriteString(w, `{"ok":true,"members":[]}`)
				case "/api/users.counts":
					io.WriteString(w, `{"ok":true,"channels":[{"id":"C1","unread_count":2,"mention_count":1},{"id":"C2","unread_count":3},{"id":"C3"}]}`)
				case "/api/client.counts":
					fmt.Fprintf(w, `{"ok":true,%q:[{"id":"C1","latest":"1700000002.000002","unread_count":99,"mention_count":99},{"id":"C2","latest":{"ts":"1700000001.000001"}}]}`, list)
				case "/api/conversations.list":
					io.WriteString(w, `{"ok":true,"channels":[{"id":"C1","is_member":true},{"id":"C2","is_member":true},{"id":"C3","is_member":true}]}`)
				default:
					t.Errorf("unexpected Slack path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			team := newSlackTeam("TTESTA", slack.WorkspaceToken{XOXC: "fixture-token-a"}, "fixture-cookie-shared")
			team.apiBase = srv.URL + "/api/"
			team.client = srv.Client()
			team.limit = newLimiter(0)
			h := newHub(testKey)
			h.teams["TTESTA"] = team
			h.teamIDs = []string{"TTESTA"}
			rows := decodeRows(t, request(h, "GET", "chats", ""))
			want := map[string]string{"slack:TTESTA:C1": "2023-11-14T22:13:22.000002Z", "slack:TTESTA:C2": "2023-11-14T22:13:21.000001Z", "slack:TTESTA:C3": ""}
			if len(rows) != len(want) {
				t.Fatalf("chat rows: %#v", rows)
			}
			for _, row := range rows {
				id, _ := row["jid"].(string)
				ts, ok := want[id]
				if !ok || row["last_message_ts"] != ts {
					t.Fatalf("chat timestamp: %#v, want %q", row, ts)
				}
				if row["team_name"] != "Fixture Workspace" {
					t.Fatalf("chat workspace name: %#v", row)
				}
				delete(want, id)
			}
			counts, err := team.counts(context.Background(), true)
			if err != nil || counts["C1"].Unread != 2 || counts["C1"].Mentions != 1 || counts["C2"].Unread != 3 {
				t.Fatalf("users.counts unread/mention data changed: %#v, %v", counts, err)
			}
		})
	}
}

func TestSlackChatsClientCountsFailure(t *testing.T) {
	for _, failure := range []string{"invalid_arguments", "missing_scope", "rate_limit"} {
		t.Run(failure, func(t *testing.T) {
			h, f := newFixtureHub(t)
			f.mu.Lock()
			f.clientCounts = fmt.Sprintf(`{"ok":false,"error":%q}`, failure)
			f.rateCounts = failure == "rate_limit"
			f.mu.Unlock()
			for range 2 {
				rows := decodeRows(t, request(h, "GET", "chats", ""))
				if len(rows) == 0 || rows[0]["jid"] != slackChat || rows[0]["last_message_ts"] != "2023-11-14T22:13:22.000002Z" || rows[0]["unread_count"] != float64(2) {
					t.Fatalf("users.counts fallback: %#v", rows)
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			wantCalls := 2
			if failure == "rate_limit" {
				wantCalls = 1
			}
			if f.calls["client.counts"] != wantCalls {
				t.Fatalf("client.counts calls = %d, want %d", f.calls["client.counts"], wantCalls)
			}
		})
	}
}

func TestSlackExternalSenderName(t *testing.T) {
	h, f := newFixtureHub(t)
	f.external = true
	for i := 0; i < 2; i++ {
		rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat)+"&limit=80", ""))
		if len(rows) != 2 || rows[0]["SenderName"] != "Guest Person" || rows[1]["SenderName"] != "Guest Person" || rows[1]["ReactionToID"] != "1700000001.000001" {
			t.Fatalf("external sender rows %#v", rows)
		}
	}
	f.mu.Lock()
	infoCalls := f.calls["users.info"]
	f.mu.Unlock()
	if infoCalls != 1 {
		t.Fatalf("users.info calls %d", infoCalls)
	}
	chats := decodeRows(t, request(h, "GET", "chats?chat="+url.QueryEscape(slackChat)+"&key="+url.QueryEscape(testKey), ""))
	if len(chats) != 1 || chats[0]["name"] != "Guest Person" {
		t.Fatalf("external dm chats %#v", chats)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["users.info"] != 1 {
		t.Fatalf("users.info calls after chats %d", f.calls["users.info"])
	}
}

func TestSlackMentionNames(t *testing.T) {
	h, f := newFixtureHub(t)
	f.usersPages = map[string]string{
		"":       `{"ok":true,"members":[{"id":"SELF","name":"Fixture Self"}],"response_metadata":{"next_cursor":"listed"}}`,
		"listed": `{"ok":true,"members":[{"id":"U1","profile":{"display_name":"Fixture Peer"}}]}`,
	}
	f.historyBody = `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"<@U1> meets <@UEXT00001|ignored>"},{"ts":"1700000002.000002","thread_ts":"1700000001.000001","user":"U1","text":"<@U1|ignored> thanks <@UEXT00001> <#C1|room> <!here> <!channel> <!subteam^S1|group> <!date^1700000000^{date}|today> <https://example.com|link>"}]}`
	parent := "@Fixture Peer meets @Guest Person"
	reply := "@Fixture Peer thanks @Guest Person <#C1|room> <!here> <!channel> <!subteam^S1|group> <!date^1700000000^{date}|today> <https://example.com|link>"
	for read := 0; read < 2; read++ {
		h.teams["TTESTA"].cache.invalidateMethod("users.info")
		h.teams["TTESTA"].cache.invalidateChannel("C1")
		rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat)+"&limit=80", ""))
		if len(rows) != 2 {
			t.Fatalf("mention rows %#v", rows)
		}
		for i, want := range []struct{ text, display string }{{reply, "> " + parent + "\n" + reply}, {parent, parent}} {
			for field, expected := range map[string]string{"Text": want.text, "DisplayText": want.display} {
				text, ok := rows[i][field].(string)
				if !ok || text != expected || strings.Contains(text, "<@") {
					t.Fatalf("read %d row %d %s = %q, want %q", read, i, field, text, expected)
				}
			}
		}
	}
	f.mu.Lock()
	infoCalls := f.calls["users.info"]
	historyCalls := f.calls["conversations.history"]
	userPages := len(f.forms["users.list"])
	f.mu.Unlock()
	if infoCalls != 1 || historyCalls != 2 || userPages != 2 {
		t.Fatalf("users.info calls %d, history calls %d, users.list pages %d", infoCalls, historyCalls, userPages)
	}
	t.Run("no name", func(t *testing.T) {
		h, f := newFixtureHub(t)
		f.usersPages = map[string]string{
			"": `{"ok":true,"members":[{"id":"UNONAME"}]}`,
		}
		f.historyBody = `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"<@UNONAME> hi"}]}`
		rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat), ""))
		if len(rows) != 1 || rows[0]["Text"] != "<@UNONAME> hi" || rows[0]["DisplayText"] != "<@UNONAME> hi" {
			t.Fatalf("nameless mention rows %#v", rows)
		}
	})
	t.Run("unknown", func(t *testing.T) {
		h, f := newFixtureHub(t)
		f.historyBody = `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"<@UNKNOWN> <@UNKNOWN|label>"}]}`
		rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat), ""))
		if len(rows) != 1 || rows[0]["Text"] != "<@UNKNOWN> <@UNKNOWN|label>" || rows[0]["DisplayText"] != "<@UNKNOWN> <@UNKNOWN|label>" {
			t.Fatalf("unknown mention rows %#v", rows)
		}
	})
}

func TestSlackHistoryThreadsReactionsAndBefore(t *testing.T) {
	h, f := newFixtureHub(t)
	rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat)+"&limit=80", ""))
	if len(rows) != 4 {
		t.Fatalf("message rows %#v", rows)
	}
	if rows[0]["MsgID"] != "1700000002.000002" || rows[0]["ChatJID"] != slackChat || rows[0]["FromMe"] != true {
		t.Fatal("message identity mapping")
	}
	if rows[1]["quoted_msg_id"] != "1700000001.000001" || rows[1]["SenderName"] != "Fixture Peer" || rows[1]["DisplayText"] != "> fixture parent\nfixture reply" || rows[1]["quoted_sender_jid"] != "U1" {
		t.Fatal("thread mapping")
	}
	if rows[3]["ReactionToID"] != "1700000001.000001" || rows[3]["ReactionEmoji"] != "👀" || rows[3]["FromMe"] != true {
		t.Fatal("reaction mapping")
	}
	before := "1700000002.000002:2023-11-14T22:13:22.000002Z"
	rows = decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat)+"&before="+url.QueryEscape(before), ""))
	if len(rows) != 3 || rows[0]["MsgID"] != "1700000001.500001" {
		t.Fatal("exclusive pagination")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	forms := f.forms[historyMethod]
	if forms[len(forms)-1].Get("latest") != "1700000002.000002" || forms[len(forms)-1].Get("inclusive") != "false" {
		t.Fatal("Slack pagination request")
	}
}

func TestSlackSendClientIDDedupeAndRouting(t *testing.T) {
	h, f := newFixtureHub(t)
	var waCalls int
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		waCalls++
		writeJSON(w, 200, map[string]string{"status": "sent"})
	})
	payload := `{"chat":"slack:TTESTA:C1","text":"fixture send","reply_to":"1700000001.000001","client_id":"fixture-send-a"}`
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := request(h, "POST", "send", payload)
			var res sendReply
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.ClientID != "fixture-send-a" || res.Status != "sent" || res.MsgID != "1700000003.000003" {
				t.Error("send confirmation")
			}
		}()
	}
	wg.Wait()
	f.mu.Lock()
	if f.calls["chat.postMessage"] != 1 {
		t.Error("duplicate upstream send")
	}
	form := f.forms["chat.postMessage"][0]
	if form.Get("channel") != "C1" || form.Get("text") != "fixture send" || form.Get("thread_ts") != "1700000001.000001" || form.Get("client_msg_id") != "fixture-send-a" {
		t.Error("Slack send form")
	}
	f.mu.Unlock()
	if waCalls != 0 {
		t.Fatal("Slack write routed to WhatsApp")
	}
	if w := request(h, "GET", "messages?chat=slack:TUNKNOWN:C1", ""); w.Code != 404 {
		t.Fatal("unknown Slack team routed to WA")
	}
}

func TestAmbiguousSlackSendDoesNotRetryOrLeak(t *testing.T) {
	h, f := newFixtureHub(t)
	f.mu.Lock()
	f.failSend = true
	f.mu.Unlock()
	payload := `{"chat":"slack:TTESTA:C1","text":"fixture private body","client_id":"fixture-unknown"}`
	for range 2 {
		w := request(h, "POST", "send", payload)
		if w.Code != 409 || strings.Contains(w.Body.String(), "fixture private") {
			t.Fatal("ambiguous failure response")
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["chat.postMessage"] != 1 {
		t.Fatal("ambiguous send repeated")
	}
}

func TestSlackMarkReadReactionsAndUnsupportedActions(t *testing.T) {
	h, f := newFixtureHub(t)
	if w := request(h, "POST", "mark-read", `{"chat":"slack:TTESTA:C1","message_id":""}`); w.Code != 200 {
		t.Fatal("mark-read")
	}
	f.mu.Lock()
	markedTS := f.forms["conversations.mark"][0].Get("ts")
	f.mu.Unlock()
	if markedTS != "1700000002.000002" {
		t.Fatal("mark-read newest message")
	}
	if w := request(h, "POST", "react", `{"chat":"slack:TTESTA:C1","msg":"1700000001.000001","emoji":"👀","client_id":"fixture-react"}`); w.Code != 200 {
		t.Fatal("react")
	}
	f.mu.Lock()
	reactedName := f.forms["reactions.add"][0].Get("name")
	f.mu.Unlock()
	if reactedName != "eyes" {
		t.Fatal("reaction shortcode")
	}
	if w := request(h, "POST", "archive", `{"chat":"slack:TTESTA:C1","archived":true}`); w.Code != 502 {
		t.Fatal("unsupported archive")
	}
	f.mu.Lock()
	f.unsupportedMark = true
	f.mu.Unlock()
	if w := request(h, "POST", "mark-read", `{"chat":"slack:TTESTA:C1","message_id":"1700000002.000002"}`); w.Code != 502 || strings.Contains(w.Body.String(), "missing_scope") {
		t.Fatal("unsupported mark-read")
	}
}

func TestSlackMultipleTeamsAndCredentialIsolation(t *testing.T) {
	h, f := newFixtureHub(t)
	var otherMu sync.Mutex
	var otherTeamInfoToken string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.PostFormValue("token") != "fixture-token-b" || r.Header.Get("Cookie") != "d=fixture-cookie-b" {
			t.Error("cross-team credentials")
		}
		switch strings.TrimPrefix(r.URL.Path, "/api/") {
		case "team.info":
			otherMu.Lock()
			otherTeamInfoToken = r.PostFormValue("token")
			otherMu.Unlock()
			io.WriteString(w, `{"ok":true,"team":{"name":"Fixture Workspace B"}}`)
		case "users.list":
			io.WriteString(w, `{"ok":true,"members":[]}`)
		case "auth.test":
			io.WriteString(w, `{"ok":true,"user_id":"SELF_B"}`)
		case "client.counts":
			io.WriteString(w, `{"ok":true}`)
		case "users.counts":
			io.WriteString(w, `{"ok":true,"channels":[{"id":"C1","latest":"1700000000.000001"}]}`)
		case "conversations.list":
			io.WriteString(w, `{"ok":true,"channels":[{"id":"C1","name":"fixture-b","is_member":true}]}`)
		case "conversations.history":
			io.WriteString(w, `{"ok":true,"messages":[{"ts":"1700000000.000001","text":"fixture b"}]}`)
		default:
			t.Error("unexpected second team route")
		}
	}))
	defer other.Close()
	team := newSlackTeam("TTESTB", slack.WorkspaceToken{XOXC: "fixture-token-b"}, "fixture-cookie-b")
	team.apiBase = other.URL + "/api/"
	team.client = other.Client()
	team.limit = newLimiter(0)
	h.teams["TTESTB"] = team
	h.teamIDs = append(h.teamIDs, "TTESTB")
	rows := decodeRows(t, request(h, "GET", "chats?archived=false", ""))
	wantNames := map[string]string{"TTESTA": "Fixture Workspace", "TTESTB": "Fixture Workspace B"}
	ids := map[string]bool{}
	for _, row := range rows {
		id := row["jid"].(string)
		if ids[id] {
			t.Fatal("duplicate chat id")
		}
		ids[id] = true
		if want, ok := wantNames[strings.Split(id, ":")[1]]; !ok || row["team_name"] != want {
			t.Fatalf("multi-team workspace name: %#v", row)
		}
	}
	if !ids[slackChat] || !ids["slack:TTESTB:C1"] {
		t.Fatal("multi-team stable ids")
	}
	f.mu.Lock()
	teamInfoForms := f.forms["team.info"]
	f.mu.Unlock()
	if len(teamInfoForms) != 1 || teamInfoForms[0].Get("token") != "fixture-token-a" {
		t.Fatal("first team.info credentials")
	}
	otherMu.Lock()
	token := otherTeamInfoToken
	otherMu.Unlock()
	if token != "fixture-token-b" {
		t.Fatal("second team.info credentials")
	}
	rows = decodeRows(t, request(h, "GET", "messages?chat=slack:TTESTB:C1", ""))
	if len(rows) != 1 || rows[0]["Text"] != "fixture b" || rows[0]["ChatJID"] != "slack:TTESTB:C1" {
		t.Fatal("multi-team history routing")
	}
}

func TestWhatsAppPassThrough(t *testing.T) {
	h := newHub(testKey)
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/messages":
			if r.URL.Query().Get("account") != "fixture" || r.URL.Query().Get("chat") != "peer@s.whatsapp.net" || r.URL.Query().Get("before") != "fixture-id:2026-01-01T00:00:00Z" {
				t.Error("WA message query")
			}
			io.WriteString(w, `[{"MsgID":"fixture:fixture-id","ChatJID":"fixture:peer@s.whatsapp.net"}]`)
		case "/v1/accounts":
			io.WriteString(w, `[{"account":"fixture","state":"linked"}]`)
		case "/v1/statuses":
			io.WriteString(w, `[{"MsgID":"fixture:status-id"}]`)
		case "/v1/groups":
			io.WriteString(w, `[{"JID":"fixture:group@g.us"}]`)
		case "/v1/health":
			io.WriteString(w, `{"ok":true}`)
		case "/v1/media/fixture/peer@s.whatsapp.net/fixture-id":
			if r.Header.Get("Range") != "bytes=0-3" {
				t.Error("Range not preserved")
			}
			w.Header().Set("ETag", `"fixture-etag"`)
			w.Header().Set("Content-Range", "bytes 0-3/10")
			w.WriteHeader(206)
			io.WriteString(w, "data")
		case "/v1/avatar/fixture/peer@s.whatsapp.net":
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, "fixture-image")
		case "/v1/send", "/v1/react", "/v1/mark-read", "/v1/archive":
			var data map[string]any
			if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
				if r.ParseMultipartForm(8<<20) != nil {
					t.Error("multipart forwarding")
					return
				}
				defer r.MultipartForm.RemoveAll()
				if r.FormValue("account") != "fixture" || r.FormValue("chat") != "peer@s.whatsapp.net" {
					t.Error("multipart chat")
				}
				file, _, err := r.FormFile("file")
				if err != nil {
					t.Error("multipart file")
					return
				}
				defer file.Close()
				content, _ := io.ReadAll(file)
				if string(content) != "fixture-file" {
					t.Error("multipart bytes")
				}
			} else if json.NewDecoder(r.Body).Decode(&data) != nil || data["account"] != "fixture" || data["chat"] != "peer@s.whatsapp.net" {
				t.Error("WA JSON forwarding")
			}
			io.WriteString(w, `{"client_id":"fixture-write","status":"sent"}`)
		default:
			t.Errorf("unexpected WA path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	for _, path := range []string{"accounts", "statuses?limit=200", "groups", "health", "messages?chat=fixture%3Apeer%40s.whatsapp.net&before=fixture-id%3A2026-01-01T00%3A00%3A00Z"} {
		if w := request(h, "GET", path, ""); w.Code != 200 {
			t.Fatalf("pass-through %s: %d", path, w.Code)
		}
	}
	for _, path := range []string{"send", "react", "mark-read", "archive"} {
		if w := request(h, "POST", path, `{"chat":"fixture:peer@s.whatsapp.net","client_id":"fixture-write","text":"fixture"}`); w.Code != 200 {
			t.Fatalf("write forwarding %s", path)
		}
	}
	for _, path := range []string{"media/fixture%3Apeer%40s.whatsapp.net/fixture%3Afixture-id", "media/fixture/peer%40s.whatsapp.net/fixture%3Afixture-id"} {
		r := httptest.NewRequest("GET", "/v1/wazig/"+path, nil)
		r.Header.Set("Authorization", "Bearer "+testKey)
		r.Header.Set("Range", "bytes=0-3")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 206 || w.Body.String() != "data" || w.Header().Get("ETag") != `"fixture-etag"` || w.Header().Get("Content-Range") != "bytes 0-3/10" {
			t.Fatal("WA media response")
		}
	}
	if w := request(h, "GET", "avatar/fixture%3Apeer%40s.whatsapp.net", ""); w.Code != 200 || w.Body.String() != "fixture-image" {
		t.Fatal("WA avatar")
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	writer.WriteField("chat", "fixture:peer@s.whatsapp.net")
	writer.WriteField("client_id", "fixture-write")
	part, err := writer.CreateFormFile("file", "fixture.txt")
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(part, "fixture-file")
	writer.Close()
	r := httptest.NewRequest("POST", "/v1/wazig/send", &body)
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("Content-Type", writer.FormDataContentType())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal("WA multipart")
	}
	if w := request(newHub(testKey), "GET", "accounts", ""); w.Code != 404 {
		t.Fatal("WhatsApp not disabled")
	}
}

func TestWhatsAppJSONWritesSplitAccount(t *testing.T) {
	for _, tc := range []struct {
		path string
		body string
		want string
	}{
		{"send", `{"chat":"personal:123@s.whatsapp.net","account":"hub","text":"fixture send","reply_to":"personal:M0","client_id":"fixture-send","ptt":false,"extra":{"n":9007199254740993,"values":[true,null,"x"],"decimal":1.25}}`, `{"chat":"123@s.whatsapp.net","account":"personal","text":"fixture send","reply_to":"personal:M0","client_id":"fixture-send","ptt":false,"extra":{"n":9007199254740993,"values":[true,null,"x"],"decimal":1.25}}`},
		{"react", `{"chat":"personal:123@s.whatsapp.net","msg":"personal:M1","emoji":"👀","client_id":"fixture-react"}`, `{"account":"personal","chat":"123@s.whatsapp.net","msg":"personal:M1","emoji":"👀","client_id":"fixture-react"}`},
		{"mark-read", `{"chat":"personal:123@s.whatsapp.net","message_id":"personal:M1"}`, `{"account":"personal","chat":"123@s.whatsapp.net","message_id":"personal:M1"}`},
		{"archive", `{"chat":"personal:123@s.whatsapp.net","archived":true}`, `{"account":"personal","chat":"123@s.whatsapp.net","archived":true}`},
		{"first-colon", `{"chat":"personal:peer:device","extra":null}`, `{"account":"personal","chat":"peer:device","extra":null}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			h := newHub(testKey)
			calls := 0
			attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != http.MethodPost || r.URL.Path != "/v1/"+tc.path {
					t.Error("WA write route")
				}
				var got, want any
				decoder := json.NewDecoder(r.Body)
				decoder.UseNumber()
				expected := json.NewDecoder(strings.NewReader(tc.want))
				expected.UseNumber()
				if decoder.Decode(&got) != nil || expected.Decode(&want) != nil || !reflect.DeepEqual(got, want) {
					t.Error("WA exact JSON body mismatch")
				}
				writeJSON(w, 200, map[string]string{"status": "sent"})
			})
			if w := request(h, "POST", tc.path, tc.body); w.Code != 200 || calls != 1 {
				t.Fatal("WA JSON write not forwarded once")
			}
		})
	}
}

func TestWhatsAppMultipartWritesSplitAccount(t *testing.T) {
	for _, withAccount := range []bool{true, false} {
		for _, encoded := range []bool{false, true} {
			t.Run(fmt.Sprintf("account=%t/encoded=%t", withAccount, encoded), func(t *testing.T) {
				type formPart struct {
					header textproto.MIMEHeader
					body   []byte
				}
				field := func(name, value string) formPart {
					return formPart{textproto.MIMEHeader{"Content-Disposition": {`form-data; name="` + name + `"`}}, []byte(value)}
				}
				file := formPart{textproto.MIMEHeader{
					"Content-Disposition": {`form-data; name="file"; filename="fixture.bin"`},
					"Content-Type":        {"application/octet-stream"},
					"X-Fixture":           {"first", "second"},
				}, []byte{0, 255, 1, '\r', '\n', 128, '='}}
				if encoded {
					file.header.Set("Content-Transfer-Encoding", "quoted-printable")
					file.body = []byte("=00=FF=01\r\nfixture=3Dfile\r\n")
				}
				parts := []formPart{field("text", "fixture caption"), file, field("chat", "personal:123@s.whatsapp.net"), field("reply_to", "personal:M0"), field("client_id", "fixture-file"), field("ptt", "true"), field("extra", "one"), field("extra", "two")}
				if withAccount {
					parts = append([]formPart{field("account", "hub")}, parts...)
				}
				var body bytes.Buffer
				writer := multipart.NewWriter(&body)
				for _, part := range parts {
					out, err := writer.CreatePart(part.header)
					if err != nil {
						t.Fatal("create multipart fixture")
					}
					if _, err := out.Write(part.body); err != nil {
						t.Fatal("write multipart fixture")
					}
				}
				if writer.Close() != nil {
					t.Fatal("close multipart fixture")
				}
				want := append([]formPart(nil), parts...)
				for i := range want {
					switch want[i].header.Get("Content-Disposition") {
					case `form-data; name="account"`:
						want[i].body = []byte("personal")
					case `form-data; name="chat"`:
						want[i].body = []byte("123@s.whatsapp.net")
					}
				}
				if !withAccount {
					want = append(want, field("account", "personal"))
				}
				h := newHub(testKey)
				calls := 0
				attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
					calls++
					if r.Method != http.MethodPost || r.URL.Path != "/v1/send" {
						t.Error("WA multipart route")
					}
					reader, err := r.MultipartReader()
					if err != nil {
						t.Error("WA multipart reader")
						return
					}
					for _, expected := range want {
						part, err := reader.NextRawPart()
						if err != nil {
							t.Error("WA multipart missing ordered part")
							return
						}
						data, err := io.ReadAll(part)
						if err != nil || !reflect.DeepEqual(part.Header, expected.header) || !bytes.Equal(data, expected.body) {
							t.Error("WA multipart exact headers or bytes mismatch")
						}
					}
					if _, err := reader.NextRawPart(); err != io.EOF {
						t.Error("WA multipart extra part")
					}
					writeJSON(w, 200, map[string]string{"status": "sent"})
				})
				r := httptest.NewRequest("POST", "/v1/wazig/send", &body)
				r.Header.Set("Authorization", "Bearer "+testKey)
				r.Header.Set("Content-Type", writer.FormDataContentType())
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != 200 || calls != 1 {
					t.Fatal("WA multipart write not forwarded once")
				}
			})
		}
	}
}

func TestWhatsAppRejectsUnprefixedChat(t *testing.T) {
	h := newHub(testKey)
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid chat reached wa-bridge")
	})
	for _, chat := range []string{"123@s.whatsapp.net", ":123@s.whatsapp.net", "personal:", ""} {
		for _, path := range []string{"send", "react", "mark-read", "archive"} {
			w := request(h, "POST", path, fmt.Sprintf(`{"chat":%q,"text":"fixture private body"}`, chat))
			if w.Code != 400 || w.Body.String() != "{\"error\":\"account-prefixed chat required\"}\n" {
				t.Fatal("invalid WA chat fixed error")
			}
		}
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		writer.WriteField("account", "hub")
		writer.WriteField("chat", chat)
		writer.Close()
		r := httptest.NewRequest("POST", "/v1/wazig/send", &body)
		r.Header.Set("Authorization", "Bearer "+testKey)
		r.Header.Set("Content-Type", writer.FormDataContentType())
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 400 || w.Body.String() != "{\"error\":\"account-prefixed chat required\"}\n" {
			t.Fatal("invalid multipart chat fixed error")
		}
		w = request(h, "GET", "messages?chat="+url.QueryEscape(chat), "")
		if w.Code != 400 || w.Body.String() != "{\"error\":\"account-prefixed chat required\"}\n" {
			t.Fatal("invalid message chat fixed error")
		}
	}
}

func TestWhatsAppUpstreamHeaders(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, body, response string
	}{
		{"messages", "GET", "messages?chat=personal%3A123%40s.whatsapp.net", "", `[{"MsgID":"M1","ChatJID":"123@s.whatsapp.net","ReactionToID":"M0"}]`},
		{"chats", "GET", "chats", "", `[{"jid":"personal:123@s.whatsapp.net","name":"Fixture"}]`},
		{"send", "POST", "send", `{"chat":"personal:123@s.whatsapp.net","text":"fixture"}`, `{"MsgID":"personal:M1","ChatJID":"personal:123@s.whatsapp.net","status":"sent"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHub(testKey)
			seen := make(chan http.Header, 1)
			attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
				seen <- r.Header.Clone()
				w.Header().Set("Content-Type", "application/json")
				var out io.Writer = w
				if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
					w.Header().Set("Content-Encoding", "gzip")
					compressed := gzip.NewWriter(w)
					defer compressed.Close()
					out = compressed
				}
				io.WriteString(out, tc.response)
			})
			r := httptest.NewRequest(tc.method, "/v1/wazig/"+tc.path, strings.NewReader(tc.body))
			r.Header.Set("Authorization", "Bearer "+testKey)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept-Encoding", "gzip")
			r.Header.Set("User-Agent", "caller-browser")
			proxyHeaders := []string{"CF-Connecting-IP", "CF-Ray", "CF-IPCountry", "CF-Visitor", "CDN-Loop", "X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Host", "X-Real-IP", "True-Client-IP"}
			for _, name := range proxyHeaders {
				r.Header.Set(name, "caller-value")
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			select {
			case headers := <-seen:
				for _, name := range append(proxyHeaders, "Accept-Encoding") {
					if values, ok := headers[http.CanonicalHeaderKey(name)]; ok {
						t.Errorf("upstream %s = %q, want absent", name, values)
					}
				}
				if headers.Get("User-Agent") != "triage-hub" {
					t.Errorf("upstream User-Agent = %q, want triage-hub", headers.Get("User-Agent"))
				}
			default:
				t.Fatal("wa-bridge was not called")
			}
			if w.Code != http.StatusOK {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			if !json.Valid(w.Body.Bytes()) {
				t.Fatalf("invalid JSON: %q", w.Body.String())
			}
			if tc.name == "chats" {
				rows := decodeRows(t, w)
				if len(rows) != 1 || rows[0]["jid"] != "personal:123@s.whatsapp.net" {
					t.Fatalf("chat IDs: %#v", rows)
				}
			} else {
				var row map[string]any
				if tc.name == "messages" {
					rows := decodeRows(t, w)
					if len(rows) != 1 || rows[0]["ReactionToID"] != "personal:M0" {
						t.Fatalf("message IDs: %#v", rows)
					}
					row = rows[0]
				} else if err := json.Unmarshal(w.Body.Bytes(), &row); err != nil {
					t.Fatal(err)
				}
				if row["MsgID"] != "personal:M1" || row["ChatJID"] != "personal:123@s.whatsapp.net" {
					t.Fatalf("response IDs: %#v", row)
				}
			}
		})
	}
}

func TestWhatsAppMessagesPrefixBareIDs(t *testing.T) {
	h := newHub(testKey)
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		want := url.Values{"account": {"personal"}, "chat": {"123@s.whatsapp.net"}, "limit": {"80"}, "before": {"personal:M0:2026-01-01T00:00:00Z"}}
		if r.URL.Path != "/v1/messages" || !reflect.DeepEqual(r.URL.Query(), want) {
			t.Error("WA exact messages query")
		}
		io.WriteString(w, `[{"MsgID":"M1","ChatJID":"123@s.whatsapp.net","ReactionToID":"M0","FromMe":true,"extra":9007199254740993},{"MsgID":"personal:M2","ChatJID":"personal:123@s.whatsapp.net","ReactionToID":"personal:M0"}]`)
	})
	w := request(h, "GET", "messages?account=hub&chat=personal%3A123%40s.whatsapp.net&limit=80&before=personal%3AM0%3A2026-01-01T00%3A00%3A00Z", "")
	rows := decodeRows(t, w)
	if len(rows) != 2 || rows[0]["ChatJID"] != "personal:123@s.whatsapp.net" || rows[0]["MsgID"] != "personal:M1" || rows[1]["ChatJID"] != "personal:123@s.whatsapp.net" || rows[1]["MsgID"] != "personal:M2" || rows[0]["FromMe"] != true || rows[0]["ReactionToID"] != "personal:M0" || rows[1]["ReactionToID"] != "personal:M0" || !strings.Contains(w.Body.String(), `"extra":9007199254740993`) {
		t.Fatal("WA response IDs or other fields changed")
	}
}

func TestWhatsAppSSEPrefixesBareChatOnly(t *testing.T) {
	for _, chat := range []string{"123@s.whatsapp.net", "personal:123@s.whatsapp.net", ""} {
		h := newHub(testKey)
		attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "id: 10\ndata: {\"id\":10,\"account\":\"personal\",\"chat\":%q,\"kind\":\"msg\"}\n\n", chat)
		})
		last := ""
		h.waEventSession(context.Background(), &last)
		want := chat
		if want != "" {
			want = "personal:123@s.whatsapp.net"
		}
		h.events.mu.Lock()
		if len(h.events.ring) != 1 || h.events.ring[0].Chat != want || h.events.ring[0].Account != "personal" || last != "10" {
			t.Error("WA SSE chat prefix or resume mismatch")
		}
		h.events.mu.Unlock()
	}
}

func readEvent(t *testing.T, reader *bufio.Reader) sseEvent {
	t.Helper()
	id := ""
	data := ""
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal("SSE read failed")
			return sseEvent{}
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "id:") {
			id = strings.TrimSpace(line[3:])
		}
		if strings.HasPrefix(line, "data:") {
			data = strings.TrimSpace(line[5:])
		}
		if line == "" && data != "" {
			var e sseEvent
			if json.Unmarshal([]byte(data), &e) != nil || strconv.FormatInt(e.ID, 10) != id || e.Kind == "" {
				t.Fatal("SSE format incompatible with Wazig")
			}
			return e
		}
	}
}

func TestSSEMergeLiveAndReplay(t *testing.T) {
	h, f := newFixtureHub(t)
	h.pollSlack(context.Background())
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/events" {
			t.Error("WA event route")
		}
		if r.Header.Get("Last-Event-ID") != "998" {
			t.Error("upstream resume id")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "id: 999\ndata: {\"id\":999,\"account\":\"fixture\",\"chat\":\"peer@s.whatsapp.net\",\"kind\":\"msg\"}\n\n")
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	open := func(last string) *http.Response {
		req, _ := http.NewRequest("GET", srv.URL+"/v1/wazig/events", nil)
		req.Header.Set("Authorization", "Bearer "+testKey)
		req.Header.Set("Last-Event-ID", last)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal("open SSE")
		}
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			t.Fatal("SSE headers")
		}
		return resp
	}
	resp := open("")
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	baseline := readEvent(t, reader)
	if baseline.Kind != "reset" {
		t.Fatal("initial reset")
	}
	last := "998"
	h.waEventSession(context.Background(), &last)
	if last != "999" {
		t.Fatal("WA resume tracking")
	}
	f.mu.Lock()
	f.latest = "1700000004.000004"
	f.unread = 0
	f.mu.Unlock()
	h.pollSlack(context.Background())
	wa := readEvent(t, reader)
	msg := readEvent(t, reader)
	read := readEvent(t, reader)
	if wa.Chat != "fixture:peer@s.whatsapp.net" || wa.Kind != "msg" || msg.Chat != slackChat || msg.Kind != "msg" || read.Kind != "read" {
		t.Fatal("merged live events")
	}
	if !(baseline.ID < wa.ID && wa.ID < msg.ID && msg.ID < read.ID) || wa.ID == 999 {
		t.Fatal("hub monotonic ids")
	}
	resp.Body.Close()
	replayed := open(strconv.FormatInt(baseline.ID, 10))
	defer replayed.Body.Close()
	replayReader := bufio.NewReader(replayed.Body)
	for _, want := range []sseEvent{wa, msg, read} {
		got := readEvent(t, replayReader)
		if got.ID != want.ID || got.Chat != want.Chat || got.Kind != want.Kind {
			t.Fatal("Last-Event-ID replay")
		}
	}
}

func TestPollSlackClientCountsLatestEmitsMessage(t *testing.T) {
	h, f := newFixtureHub(t)
	f.mu.Lock()
	f.usersCounts = `{"ok":true,"channels":[{"id":"C1","unread_count":2,"mention_count":1}]}`
	f.clientCounts = `{"ok":true,"channels":[{"id":"C1","latest":"1700000002.000002"}]}`
	f.mu.Unlock()
	h.pollSlack(context.Background())
	rows := decodeRows(t, request(h, "GET", "chats", ""))
	if len(rows) == 0 || rows[0]["jid"] != slackChat || rows[0]["last_message_ts"] != "2023-11-14T22:13:22.000002Z" {
		t.Fatalf("baseline chat timestamp: %#v", rows)
	}
	team := h.teams["TTESTA"]
	historyKey := cacheKey(historyMethod, url.Values{"channel": {"C1"}})
	team.cache.put(historyKey, []byte(`{"ok":true,"messages":[]}`))
	f.mu.Lock()
	f.clientCounts = `{"ok":true,"channels":[{"id":"C1","latest":"1700000004.000004"}]}`
	f.mu.Unlock()
	h.pollSlack(context.Background())
	h.events.mu.Lock()
	events := append([]sseEvent(nil), h.events.ring...)
	h.events.mu.Unlock()
	if len(events) != 2 || events[0].Kind != "reset" || events[1].Kind != "msg" || events[1].Chat != slackChat || events[1].TS != "2023-11-14T22:13:24.000004Z" {
		t.Fatalf("client.counts message event: %#v", events)
	}
	if _, ok := team.cache.fresh(historyKey); ok {
		t.Fatal("message event left history cached")
	}
	rows = decodeRows(t, request(h, "GET", "chats", ""))
	if len(rows) == 0 || rows[0]["jid"] != slackChat || rows[0]["last_message_ts"] != "2023-11-14T22:13:24.000004Z" || rows[0]["unread_count"] != float64(2) {
		t.Fatalf("chat timestamp after message event: %#v", rows)
	}
	f.mu.Lock()
	usersCalls, clientCalls := f.calls["users.counts"], f.calls["client.counts"]
	f.mu.Unlock()
	if usersCalls != 2 || clientCalls != 2 {
		t.Fatalf("chats refetched polled counts: users=%d client=%d", usersCalls, clientCalls)
	}
	h.pollSlack(context.Background())
	h.events.mu.Lock()
	defer h.events.mu.Unlock()
	if len(h.events.ring) != len(events) {
		t.Fatal("unchanged client.counts emitted an event")
	}
}

func TestSSEReplayGapsExpiryAndSlowConsumer(t *testing.T) {
	h := newEventHub()
	base := h.nextID
	first := h.emit(sseEvent{Kind: "msg", TS: "2000-01-01T00:00:00Z"})
	ch, replay := h.join(strconv.FormatInt(base, 10))
	h.leave(ch)
	if len(replay) != 1 || replay[0].ID != first.ID {
		t.Fatal("receipt-time retention or exact boundary replay")
	}
	for _, last := range []string{"invalid", strconv.FormatInt(base-1, 10), strconv.FormatInt(first.ID+1, 10)} {
		ch, rows := h.join(last)
		h.leave(ch)
		if len(rows) != 1 || rows[0].Kind != "reset" {
			t.Fatal("gap reset")
		}
	}
	h.mu.Lock()
	h.ring[0].at = time.Now().Add(-ringWindow - time.Second)
	h.mu.Unlock()
	ch, replay = h.join(strconv.FormatInt(base, 10))
	h.leave(ch)
	if len(replay) != 1 || replay[0].Kind != "reset" {
		t.Fatal("expired reset")
	}
	ch, _ = h.join(strconv.FormatInt(first.ID, 10))
	for range clientBuffer + 1 {
		h.emit(sseEvent{Kind: "msg"})
	}
	for range ch {
	}
	h.mu.Lock()
	_, exists := h.clients[ch]
	h.mu.Unlock()
	if exists {
		t.Fatal("slow subscriber still registered")
	}
}

func TestSlackCacheRateLimitAndInvalidation(t *testing.T) {
	h, f := newFixtureHub(t)
	path := "messages?chat=" + url.QueryEscape(slackChat)
	decodeRows(t, request(h, "GET", path, ""))
	decodeRows(t, request(h, "GET", path, ""))
	f.mu.Lock()
	firstCalls := f.calls[historyMethod]
	f.rateHistory = true
	f.mu.Unlock()
	if firstCalls != 1 {
		t.Fatal("history not cached")
	}
	team := h.teams["TTESTA"]
	team.cache.mu.Lock()
	for _, entry := range team.cache.m {
		entry.at = time.Now().Add(-defaultCacheTTL - time.Second)
	}
	team.cache.mu.Unlock()
	decodeRows(t, request(h, "GET", path, ""))
	decodeRows(t, request(h, "GET", path, ""))
	f.mu.Lock()
	limitedCalls := f.calls[historyMethod]
	f.rateHistory = false
	f.mu.Unlock()
	if limitedCalls != 2 {
		t.Fatal("rate limit not honored or stale cache missing")
	}
	team.mu.Lock()
	delete(team.retryUntil, historyMethod)
	team.mu.Unlock()
	payload := fmt.Sprintf(`{"chat":%q,"text":"fixture invalidation","client_id":"fixture-cache"}`, slackChat)
	if w := request(h, "POST", "send", payload); w.Code != 200 {
		t.Fatal("cache invalidating write")
	}
	decodeRows(t, request(h, "GET", path, ""))
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls[historyMethod] != 3 {
		t.Fatal("send did not invalidate history")
	}
}

func TestSlackNewConversationInvalidatesListAfterEmptyBaseline(t *testing.T) {
	h, _ := newFixtureHub(t)
	team := h.teams["TTESTA"]
	team.seen = map[string]convState{}
	form := url.Values{"types": {"im,mpim,public_channel,private_channel"}, "exclude_archived": {"false"}, "limit": {"500"}, "cursor": {""}}
	key := cacheKey("conversations.list", form)
	team.cache.put(key, []byte(`{"ok":true,"channels":[]}`))
	h.pollSlack(context.Background())
	if _, ok := team.cache.fresh(key); ok {
		t.Fatal("new conversation left list cached")
	}
	h.events.mu.Lock()
	defer h.events.mu.Unlock()
	found := false
	for _, event := range h.events.ring {
		if event.Chat == slackChat && event.Kind == "msg" {
			found = true
		}
	}
	if !found {
		t.Fatal("new conversation missing event")
	}
}

func TestReactionMenuShortcodes(t *testing.T) {
	for _, emoji := range []string{"👍", "❤️", "😂", "😮", "😢", "🙏", "🥴"} {
		name := reactionName(emoji)
		if name == emoji || reactionEmoji(name) != emoji {
			t.Fatal("Wazig reaction menu mapping")
		}
	}
}

func TestSlackPagination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cursor := r.PostFormValue("cursor")
		switch r.URL.Path {
		case "/api/team.info":
			io.WriteString(w, `{"ok":true,"team":{"name":"Fixture Workspace"}}`)
		case "/api/users.list":
			if cursor == "" {
				io.WriteString(w, `{"ok":true,"members":[{"id":"U1","name":"fixture-first"}],"response_metadata":{"next_cursor":"users-next"}}`)
			} else if cursor == "users-next" {
				io.WriteString(w, `{"ok":true,"members":[{"id":"U2","name":"fixture-second"}]}`)
			} else {
				t.Error("users cursor")
			}
		case "/api/client.counts":
			io.WriteString(w, `{"ok":true}`)
		case "/api/users.counts":
			io.WriteString(w, `{"ok":true,"ims":[{"id":"D1","latest":"1700000001.000001"},{"id":"D2","latest":"1700000002.000002"}]}`)
		case "/api/conversations.list":
			if cursor == "" {
				io.WriteString(w, `{"ok":true,"channels":[{"id":"D1","user":"U1","is_im":true}],"response_metadata":{"next_cursor":"chats-next"}}`)
			} else if cursor == "chats-next" {
				io.WriteString(w, `{"ok":true,"channels":[{"id":"D2","user":"U2","is_im":true}]}`)
			} else {
				t.Error("conversations cursor")
			}
		default:
			t.Error("unexpected pagination route")
		}
	}))
	defer srv.Close()
	team := newSlackTeam("TTESTA", slack.WorkspaceToken{XOXC: "fixture-token-a"}, "fixture-cookie-shared")
	team.apiBase = srv.URL + "/api/"
	team.client = srv.Client()
	team.limit = newLimiter(0)
	rows, err := team.chats(context.Background(), url.Values{})
	if err != nil || len(rows) != 2 || rows[0]["name"] != "fixture-first" || rows[1]["name"] != "fixture-second" {
		t.Fatal("paginated users and conversations")
	}
	for _, row := range rows {
		if row["team_name"] != "Fixture Workspace" {
			t.Fatalf("paginated chat workspace name: %#v", row)
		}
	}
}

type workspaceIconTransport func(*http.Request) (*http.Response, error)

func (f workspaceIconTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newWorkspaceIconHub(t *testing.T) (*hub, *slackFixture) {
	t.Helper()
	h, f := newFixtureHub(t)
	f.icon = map[string]any{
		"image_88":  "https://icons.slack-edge.com/88",
		"image_68":  "https://icons.slack-edge.com/68",
		"image_44":  "https://icons.slack-edge.com/44",
		"image_132": "https://icons.slack-edge.com/132",
	}
	f.imageBody = "fixture-workspace-icon"
	f.imageType = "image/png"
	f.imageStatus = http.StatusOK
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != f.imageAuth || r.Header.Get("Cookie") != f.imageCookie {
			t.Error("unexpected CDN request method or credentials")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.imagePaths = append(f.imagePaths, r.URL.Path)
		w.Header().Set("Content-Type", f.imageType)
		if f.imageRetryAfter != "" {
			w.Header().Set("Retry-After", f.imageRetryAfter)
		}
		if f.imageRedirect != "" {
			w.Header().Set("Location", f.imageRedirect)
		}
		w.WriteHeader(f.imageStatus)
		io.WriteString(w, f.imageBody)
	}))
	t.Cleanup(srv.Close)
	cdn, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	team := h.teams["TTESTA"]
	apiTransport := team.client.Transport
	if apiTransport == nil {
		apiTransport = http.DefaultTransport
	}
	cdnTransport := srv.Client().Transport
	team.client.Transport = workspaceIconTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.String(), team.apiBase) {
			return apiTransport.RoundTrip(r)
		}
		if r.URL.Scheme != "https" || (r.URL.Host != "icons.slack-edge.com" && r.URL.Host != "files.slack.com") {
			t.Error("unexpected icon download destination")
			return nil, fmt.Errorf("unexpected fixture destination")
		}
		req := r.Clone(r.Context())
		req.URL.Scheme = cdn.Scheme
		req.URL.Host = cdn.Host
		return cdnTransport.RoundTrip(req)
	})
	return h, f
}

func TestChatsWorkspaceNameSharesTeamInfo(t *testing.T) {
	for _, iconFirst := range []bool{false, true} {
		t.Run(strconv.FormatBool(iconFirst), func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			icon := func() {
				if w := request(h, "GET", "workspace-icon/TTESTA", ""); w.Code != http.StatusOK {
					t.Fatal("workspace icon unavailable")
				}
			}
			if iconFirst {
				icon()
			}
			for range 2 {
				rows := decodeRows(t, request(h, "GET", "chats", ""))
				if len(rows) == 0 {
					t.Fatal("missing Slack chats")
				}
				for _, row := range rows {
					if row["provider"] != "slack" || row["team_name"] != "Fixture Workspace" {
						t.Fatal("Slack chat missing workspace name")
					}
				}
			}
			icon()
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.calls["team.info"] != 1 {
				t.Fatal("chats and workspace icon did not share team.info")
			}
		})
	}
}

func TestChatsOmitWorkspaceNameWhenTeamInfoFails(t *testing.T) {
	h, f := newFixtureHub(t)
	f.iconError = true
	for range 2 {
		rows := decodeRows(t, request(h, "GET", "chats", ""))
		if len(rows) == 0 {
			t.Fatal("team.info failure hid Slack chats")
		}
		for _, row := range rows {
			if _, present := row["team_name"]; present {
				t.Fatal("failed team.info supplied a workspace name")
			}
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["team.info"] != 1 {
		t.Fatal("failed team.info not cached")
	}
}

func TestWorkspaceIconServedAndCached(t *testing.T) {
	h, f := newWorkspaceIconHub(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := request(h, "GET", "workspace-icon/TTESTA", "")
			if w.Code != http.StatusOK || w.Body.String() != "fixture-workspace-icon" || w.Header().Get("Content-Type") != "image/png" || w.Header().Get("Cache-Control") != "private, max-age=86400" {
				t.Error("workspace icon response mismatch")
			}
		}()
	}
	wg.Wait()
	if w := request(h, "GET", "workspace-icon/TTESTA", ""); w.Code != http.StatusOK {
		t.Fatal("cached workspace icon unavailable")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["team.info"] != 1 || !reflect.DeepEqual(f.imagePaths, []string{"/88"}) {
		t.Fatal("workspace icon cache did not coalesce Slack and CDN calls")
	}
	team := h.teams["TTESTA"]
	team.iconMu.Lock()
	defer team.iconMu.Unlock()
	remaining := time.Until(team.icon.until)
	if remaining < 24*time.Hour-time.Minute || remaining > 24*time.Hour {
		t.Fatal("positive workspace icon TTL is not one day")
	}
}

func TestWorkspaceIconDefaultServed(t *testing.T) {
	h, f := newWorkspaceIconHub(t)
	f.mu.Lock()
	f.icon["image_default"] = true
	f.icon["image_88"] = "https://icons.slack-edge.com/avatars-teams/ava_0014-88.png"
	f.imageBody = "fixture-default-workspace-icon"
	f.mu.Unlock()
	w := request(h, "GET", "workspace-icon/TTESTA", "")
	if w.Code != http.StatusOK || w.Body.String() != "fixture-default-workspace-icon" || w.Header().Get("Content-Type") != "image/png" {
		t.Fatal("default workspace icon not served")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !reflect.DeepEqual(f.imagePaths, []string{"/avatars-teams/ava_0014-88.png"}) {
		t.Fatal("default workspace icon URL not fetched")
	}
}

func TestWorkspaceIconFallbacks(t *testing.T) {
	for _, size := range []string{"88", "68", "44", "132"} {
		t.Run(size, func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			f.mu.Lock()
			for _, prior := range []string{"88", "68", "44", "132"} {
				if prior == size {
					break
				}
				delete(f.icon, "image_"+prior)
			}
			f.imageType = "image/jpeg"
			f.mu.Unlock()
			w := request(h, "GET", "workspace-icon/TTESTA", "")
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/jpeg" {
				t.Fatal("fallback workspace icon not served")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if !reflect.DeepEqual(f.imagePaths, []string{"/" + size}) {
				t.Fatal("workspace icon size priority mismatch")
			}
		})
	}
}

func TestWorkspaceIconFailuresNegativelyCached(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*slackFixture)
		downloads int
	}{
		{"no-icon", func(f *slackFixture) { f.icon = nil }, 0},
		{"slack-error", func(f *slackFixture) { f.iconError = true }, 0},
		{"foreign-host", func(f *slackFixture) { f.icon["image_88"] = "https://example.invalid/icon" }, 0},
		{"suffix-spoof", func(f *slackFixture) { f.icon["image_88"] = "https://not-slack-edge.com/icon" }, 0},
		{"prefix-spoof", func(f *slackFixture) { f.icon["image_88"] = "https://icons.slack.com.example.invalid/icon" }, 0},
		{"http", func(f *slackFixture) { f.icon["image_88"] = "http://icons.slack-edge.com/icon" }, 0},
		{"userinfo", func(f *slackFixture) { f.icon["image_88"] = "https://user@icons.slack-edge.com/icon" }, 0},
		{"port", func(f *slackFixture) { f.icon["image_88"] = "https://icons.slack-edge.com:8443/icon" }, 0},
		{"bad-url", func(f *slackFixture) { f.icon["image_88"] = "https://icons.slack-edge.com/%zz" }, 0},
		{"not-image", func(f *slackFixture) { f.imageType = "text/html" }, 1},
		{"upstream-status", func(f *slackFixture) { f.imageStatus = http.StatusNotFound }, 1},
		{"empty-image", func(f *slackFixture) { f.imageBody = "" }, 1},
		{"oversized", func(f *slackFixture) { f.imageBody = strings.Repeat("x", (512<<10)+1) }, 1},
		{"redirect", func(f *slackFixture) {
			f.imageStatus = http.StatusFound
			f.imageRedirect = "https://example.invalid/private"
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			f.mu.Lock()
			tc.configure(f)
			f.mu.Unlock()
			for range 2 {
				w := request(h, "GET", "workspace-icon/TTESTA", "")
				if w.Code != http.StatusNotFound || w.Body.String() != "{\"error\":\"workspace icon unavailable\"}\n" || w.Header().Get("Content-Type") != "application/json; charset=utf-8" {
					t.Fatal("workspace icon failure not a safe JSON 404")
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.calls["team.info"] != 1 || len(f.imagePaths) != tc.downloads {
				t.Fatal("workspace icon failure not negatively cached")
			}
			team := h.teams["TTESTA"]
			team.iconMu.Lock()
			defer team.iconMu.Unlock()
			remaining := time.Until(team.icon.until)
			if remaining < 9*time.Minute || remaining > 10*time.Minute {
				t.Fatal("negative workspace icon TTL is not ten minutes")
			}
		})
	}
}

func TestWorkspaceIconAuthAndUnknownTeam(t *testing.T) {
	h, f := newWorkspaceIconHub(t)
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		t.Error("workspace icon request reached WhatsApp")
	})
	r := httptest.NewRequest("GET", "/v1/wazig/workspace-icon/TTESTA", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatal("workspace icon missing auth accepted")
	}
	for _, team := range []string{"TUNKNOWN", "", "TTESTA/extra"} {
		w := request(h, "GET", "workspace-icon/"+team, "")
		if w.Code != http.StatusNotFound || w.Body.String() != "{\"error\":\"unknown Slack team\"}\n" {
			t.Fatal("unknown workspace icon team not rejected")
		}
	}
	if w := request(h, "POST", "workspace-icon/TTESTA", "{}"); w.Code != http.StatusNotFound {
		t.Fatal("workspace icon accepted POST")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["team.info"] != 0 || len(f.imagePaths) != 0 {
		t.Fatal("unauthorized or unknown workspace icon reached Slack")
	}
}

func TestWorkspaceIconCacheExpiry(t *testing.T) {
	for _, negative := range []bool{false, true} {
		t.Run(strconv.FormatBool(negative), func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			f.mu.Lock()
			if negative {
				f.icon = nil
			}
			f.mu.Unlock()
			want := http.StatusOK
			if negative {
				want = http.StatusNotFound
			}
			if w := request(h, "GET", "workspace-icon/TTESTA", ""); w.Code != want {
				t.Fatal("unexpected initial workspace icon status")
			}
			f.mu.Lock()
			f.icon = map[string]any{"image_88": "https://icons.slack-edge.com/88"}
			f.imageBody = "refreshed-workspace-icon"
			f.mu.Unlock()
			team := h.teams["TTESTA"]
			team.iconMu.Lock()
			team.icon.until = time.Now().Add(-time.Second)
			team.info.until = team.icon.until
			team.iconMu.Unlock()
			w := request(h, "GET", "workspace-icon/TTESTA", "")
			if w.Code != http.StatusOK || w.Body.String() != "refreshed-workspace-icon" {
				t.Fatal("expired workspace icon cache not refreshed")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.calls["team.info"] != 2 {
				t.Fatal("expired workspace icon metadata not refreshed")
			}
		})
	}
}

func TestWorkspaceIconSlackHostAndSizeLimit(t *testing.T) {
	h, f := newWorkspaceIconHub(t)
	f.mu.Lock()
	f.icon["image_88"] = "https://files.slack.com/icon"
	f.imageBody = strings.Repeat("x", 512<<10)
	f.mu.Unlock()
	w := request(h, "GET", "workspace-icon/TTESTA", "")
	if w.Code != http.StatusOK || w.Body.Len() != 512<<10 {
		t.Fatal("Slack host or exact workspace icon size limit rejected")
	}
}

func TestWorkspaceIconCacheIsPerTeam(t *testing.T) {
	h, f := newWorkspaceIconHub(t)
	first := h.teams["TTESTA"]
	second := newSlackTeam("TTESTB", first.workspace, first.cookie)
	second.apiBase = first.apiBase
	second.client = first.client
	second.limit = newLimiter(0)
	h.teams["TTESTB"] = second
	if w := request(h, "GET", "workspace-icon/TTESTA", ""); w.Code != http.StatusOK || w.Body.String() != "fixture-workspace-icon" {
		t.Fatal("first workspace icon missing")
	}
	f.mu.Lock()
	f.imageBody = "second-workspace-icon"
	f.mu.Unlock()
	if w := request(h, "GET", "workspace-icon/TTESTB", ""); w.Code != http.StatusOK || w.Body.String() != "second-workspace-icon" {
		t.Fatal("second workspace icon used first team's cache")
	}
	if w := request(h, "GET", "workspace-icon/TTESTA", ""); w.Code != http.StatusOK || w.Body.String() != "fixture-workspace-icon" {
		t.Fatal("second workspace replaced first team's cached icon")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["team.info"] != 2 || len(f.imagePaths) != 2 {
		t.Fatal("workspace icon cache is not per team")
	}
}

func TestSlackHistoryImageFile(t *testing.T) {
	h, f := newFixtureHub(t)
	f.historyBody = `{"ok":true,"messages":[{"ts":"1700000002.000002","user":"U1","text":"","files":[{"name":"fixture.png","mimetype":"image/png","size":13,"url_private_download":"https://files.slack.com/fixture.png"},{"name":"ignored.pdf","mimetype":"application/pdf","size":7}]}]}`
	rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat), ""))
	if len(rows) != 1 {
		t.Fatal("file-only message missing")
	}
	row := rows[0]
	if row["MediaType"] != "image" || row["MimeType"] != "image/png" || row["Filename"] != "fixture.png" || row["MediaSize"] != float64(13) || row["Text"] != "" {
		t.Fatal("first-file image metadata missing")
	}
}

func TestSlackMediaFile(t *testing.T) {
	h, f := newWorkspaceIconHub(t)
	f.historyBody = `{"ok":true,"messages":[{"ts":"1700000002.000002","files":[{"name":"../fixture.png","mimetype":"image/png","size":13,"url_private_download":"https://files.slack.com/fixture.png"}]}]}`
	f.imageBody = "fixture-image"
	f.imageType = "application/octet-stream"
	f.imageAuth = "Bearer fixture-token-a"
	f.imageCookie = "d=fixture-cookie-override"
	w := request(h, "GET", "media/"+url.PathEscape(slackChat)+"/1700000002.000002", "")
	if w.Code != http.StatusOK || w.Body.String() != "fixture-image" || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("Slack media bytes or MIME mismatch: status %d", w.Code)
	}
	if w.Header().Get("Content-Disposition") != `attachment; filename=fixture.png` || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("Slack media response headers missing")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !reflect.DeepEqual(f.imagePaths, []string{"/fixture.png"}) {
		t.Fatal("first file not downloaded")
	}
	forms := f.forms[historyMethod]
	if len(forms) != 1 || forms[0].Get("channel") != "C1" || forms[0].Get("oldest") != "1700000002.000002" || forms[0].Get("latest") != "1700000002.000002" || forms[0].Get("inclusive") != "true" {
		t.Fatal("media lookup did not select the requested message")
	}
}

func TestSlackMediaRefusesForeignURL(t *testing.T) {
	h, f := newWorkspaceIconHub(t)
	f.historyBody = `{"ok":true,"messages":[{"ts":"1700000002.000002","files":[{"name":"fixture.png","mimetype":"image/png","size":13,"url_private_download":"https://example.invalid/fixture.png"}]}]}`
	w := request(h, "GET", "media/"+url.PathEscape(slackChat)+"/1700000002.000002", "")
	if w.Code != http.StatusNotFound || w.Body.String() != "{\"error\":\"Slack media unavailable\"}\n" {
		t.Fatalf("untrusted file URL not safely refused: status %d", w.Code)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.imagePaths) != 0 || f.calls[historyMethod] != 1 {
		t.Fatal("untrusted file URL fetched or message not resolved")
	}
}

func TestSlackFileMediaTypes(t *testing.T) {
	for _, tc := range []struct{ mime, kind string }{
		{"image/jpeg", "image"},
		{"video/mp4", "video"},
		{"audio/ogg", "audio"},
		{"application/pdf", "document"},
		{"text/plain", "document"},
		{"", "document"},
	} {
		t.Run(tc.kind+"-"+tc.mime, func(t *testing.T) {
			h, f := newFixtureHub(t)
			f.historyBody = fmt.Sprintf(`{"ok":true,"messages":[{"ts":"1700000002.000002","files":[{"name":"fixture","mimetype":%q,"size":3}]}]}`, tc.mime)
			rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat), ""))
			if len(rows) != 1 || rows[0]["MediaType"] != tc.kind || rows[0]["MimeType"] != tc.mime || rows[0]["MediaSize"] != float64(3) {
				t.Fatal("file media classification mismatch")
			}
		})
	}
}

func TestSlackMediaDownloadFailures(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		status    int
		redirect  string
		size      int64
		bodySize  int
		downloads int
	}{
		{name: "http", raw: "http://files.slack.com/file"},
		{name: "suffix-spoof", raw: "https://files.slack.com.example.invalid/file"},
		{name: "other-slack-host", raw: "https://icons.slack.com/file"},
		{name: "userinfo", raw: "https://fixture@files.slack.com/file"},
		{name: "port", raw: "https://files.slack.com:8443/file"},
		{name: "bad-url", raw: "https://files.slack.com/%zz"},
		{name: "declared-oversized", size: (64 << 20) + 1},
		{name: "redirect", status: http.StatusFound, redirect: "https://example.invalid/file", downloads: 1},
		{name: "upstream-status", status: http.StatusNotFound, downloads: 1},
		{name: "stream-oversized", bodySize: (64 << 20) + 1, downloads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			if tc.raw == "" {
				tc.raw = "https://files.slack.com/file"
			}
			f.historyBody = fmt.Sprintf(`{"ok":true,"messages":[{"ts":"1700000002.000002","files":[{"name":"fixture.png","mimetype":"image/png","size":%d,"url_private_download":%q}]}]}`, tc.size, tc.raw)
			f.imageAuth = "Bearer fixture-token-a"
			f.imageCookie = "d=fixture-cookie-override"
			if tc.status != 0 {
				f.imageStatus = tc.status
			}
			f.imageRedirect = tc.redirect
			if tc.bodySize > 0 {
				f.imageBody = strings.Repeat("x", tc.bodySize)
			}
			w := request(h, "GET", "media/"+slackChat+"/1700000002.000002", "")
			want := http.StatusNotFound
			if tc.downloads > 0 {
				want = http.StatusBadGateway
			}
			if w.Code != want || w.Body.String() != "{\"error\":\"Slack media unavailable\"}\n" {
				t.Fatalf("unsafe media response: status %d", w.Code)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.imagePaths) != tc.downloads {
				t.Fatal("unexpected file download count")
			}
		})
	}
}

func TestSlackMediaRangeAndSizeLimit(t *testing.T) {
	h, f := newWorkspaceIconHub(t)
	f.historyBody = `{"ok":true,"messages":[{"ts":"1700000002.000002","files":[{"name":"fixture.png","mimetype":"image/png","size":67108864,"url_private_download":"https://files.slack.com/file"}]}]}`
	f.imageBody = strings.Repeat("x", 64<<20)
	f.imageAuth = "Bearer fixture-token-a"
	f.imageCookie = "d=fixture-cookie-override"
	r := httptest.NewRequest("GET", "/v1/wazig/media/"+slackChat+"/1700000002.000002", nil)
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("Range", "bytes=0-3")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusPartialContent || w.Body.String() != "xxxx" || w.Header().Get("Content-Range") != "bytes 0-3/67108864" {
		t.Fatal("exact size limit or range request rejected")
	}
}

func TestSlackMediaRequiresMatchingMessage(t *testing.T) {
	for _, messages := range []string{
		`[]`,
		`[{"ts":"1700000002.000002"}]`,
		`[{"ts":"1700000001.000001","files":[{"url_private_download":"https://files.slack.com/file"}]}]`,
	} {
		h, f := newWorkspaceIconHub(t)
		f.historyBody = `{"ok":true,"messages":` + messages + `}`
		w := request(h, "GET", "media/"+slackChat+"/1700000002.000002", "")
		if w.Code != http.StatusNotFound {
			t.Fatal("missing attachment or mismatched message accepted")
		}
		f.mu.Lock()
		if len(f.imagePaths) != 0 {
			t.Error("missing attachment or mismatched message downloaded")
		}
		f.mu.Unlock()
	}
}

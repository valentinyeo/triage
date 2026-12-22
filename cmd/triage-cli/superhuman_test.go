package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/superhuman"
)

type fakeSH struct {
	calls  []fakeSHCall
	reply  string
	listed int
}

type fakeSHCall struct {
	Tool       string
	Args       map[string]any
	Idempotent bool
}

func (f *fakeSH) CallTool(_ context.Context, name string, args map[string]any, idempotent bool) (json.RawMessage, error) {
	f.calls = append(f.calls, fakeSHCall{name, args, idempotent})
	if f.reply == "" {
		return json.RawMessage(`{}`), nil
	}
	return json.RawMessage(f.reply), nil
}

func (f *fakeSH) ListTools(context.Context) ([]superhuman.Tool, error) {
	f.listed++
	return []superhuman.Tool{{Name: "send_draft", Description: "Send it."}, {Name: "list_threads", Description: "Search threads."}}, nil
}

var shTestNow = time.Date(2026, 12, 2, 15, 30, 0, 0, time.UTC)

func useTestSHAccounts(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "superhuman-accounts.json")
	cfg := `{"aliases":{"work":"work@example.com","personal":"alex@example.com","client":"client@example.com"},"retired":["retired@example.com"]}`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TRIAGE_SUPERHUMAN_ACCOUNTS", path)
}

func runSH(t *testing.T, stdin string, args ...string) (*fakeSH, string, error) {
	t.Helper()
	f := &fakeSH{}
	var out bytes.Buffer
	err := superhumanMain(context.Background(), args[0], args[1:], shEnv{Stdin: strings.NewReader(stdin), Now: shTestNow}, &out, func() shCaller { return f })
	return f, out.String(), err
}

func onlyCall(t *testing.T, f *fakeSH) fakeSHCall {
	t.Helper()
	if len(f.calls) != 1 {
		t.Fatalf("calls = %+v, want exactly one", f.calls)
	}
	return f.calls[0]
}

func jsonEqual(t *testing.T, got map[string]any, want string) {
	t.Helper()
	var w map[string]any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	g, _ := json.Marshal(got)
	var gg map[string]any
	json.Unmarshal(g, &gg)
	if !reflect.DeepEqual(gg, w) {
		t.Fatalf("args = %s, want %s", g, want)
	}
}

func TestSuperhumanToolMapping(t *testing.T) {
	useTestSHAccounts(t)
	cases := []struct {
		name  string
		stdin string
		args  []string
		tool  string
		want  string
		write bool
	}{
		{"accounts", "", []string{"accounts"}, "list_accounts", `{}`, false},
		{"inbox default", "", []string{"inbox"}, "list_threads", `{"labels":["INBOX"],"limit":25}`, false},
		{"inbox alias unread", "", []string{"inbox", "--account", "work", "--unread", "--limit", "5"}, "list_threads",
			`{"acting_email":"work@example.com","labels":["INBOX"],"limit":5,"is_unread":true}`, false},
		{"inbox split drops labels", "", []string{"inbox", "--split", "Important", "--account", "someone@example.com"}, "list_threads",
			`{"acting_email":"someone@example.com","split":"Important","limit":25}`, false},
		{"search", "", []string{"search", "invoice", "march", "--from", "a@x.com,b@x.com", "--label", "INBOX", "--label", "STARRED", "--subject", "Re", "--start", "2026-01-01", "--account", "client"}, "list_threads",
			`{"acting_email":"client@example.com","body_contains":"invoice march","from":["a@x.com","b@x.com"],"labels":["INBOX","STARRED"],"subject_contains":"Re","start_date":"2026-01-01","limit":25}`, false},
		{"ask", "", []string{"ask", "what", "did", "Sam", "say?", "--account", "personal"}, "query_email_and_calendar",
			`{"acting_email":"alex@example.com","question":"what did Sam say?"}`, false},
		{"read", "", []string{"read", "t1", "--limit", "3", "--comments"}, "get_thread",
			`{"thread_id":"t1","message_limit":3,"include_drafts":false,"include_comments":true}`, false},
		{"message", "", []string{"message", "m1", "--html"}, "get_message", `{"message_id":"m1","include_raw_html":true}`, false},
		{"drafts", "", []string{"drafts", "--thread", "t1", "--limit", "10"}, "list_drafts", `{"thread_id":"t1","limit":10}`, false},
		{"draft new", "", []string{"draft", "--to", "a@x.com,b@x.com", "--subject", "Hi", "--body", "line one\nline <two>"}, "create_or_update_draft",
			`{"type":"new","to":["a@x.com","b@x.com"],"subject":"Hi","body":"line one<br>line &lt;two&gt;"}`, true},
		{"draft reply inferred from thread", "", []string{"draft", "--thread", "t1", "--instructions", "say thanks"}, "create_or_update_draft",
			`{"type":"reply","thread_id":"t1","instructions":"say thanks"}`, true},
		{"draft reply inferred from message", "", []string{"draft", "--message", "m1", "--body", "ok"}, "create_or_update_draft",
			`{"type":"reply","message_id":"m1","body":"ok"}`, true},
		{"draft explicit type and stdin body", "hello\r\nworld\n", []string{"draft", "--type", "reply_all", "--thread", "t1", "--body-file", "-", "--cc", "c@x.com", "--account", "work"}, "create_or_update_draft",
			`{"acting_email":"work@example.com","type":"reply_all","thread_id":"t1","cc":["c@x.com"],"body":"hello<br>world"}`, true},
		{"draft html body", "", []string{"draft", "--draft", "d1", "--thread", "t1", "--body", "<p>x</p>", "--html"}, "create_or_update_draft",
			`{"type":"reply","thread_id":"t1","draft_id":"d1","body":"<p>x</p>"}`, true},
		{"discard", "", []string{"discard-draft", "d1"}, "discard_draft", `{"draft_id":"d1"}`, true},
		{"archive", "", []string{"archive", "t1", "--last-message", "m9"}, "update_thread", `{"thread_id":"t1","last_message_id":"m9","mark_done":true}`, false},
		{"calendar defaults", "", []string{"calendar"}, "list_calendar_events",
			`{"start_date":"2026-12-02T00:00:00Z","end_date":"2026-12-09T00:00:00Z","max_results":50}`, false},
		{"calendar explicit", "", []string{"calendar", "--start", "2026-12-05T00:00:00Z", "--query", "standup", "--limit", "5"}, "list_calendar_events",
			`{"start_date":"2026-12-05T00:00:00Z","end_date":"2026-12-12T00:00:00Z","query":"standup","max_results":5}`, false},
		{"call read tool", "", []string{"call", "list_labels", "--args", `{"x":1}`, "--account", "work"}, "list_labels",
			`{"x":1,"acting_email":"work@example.com"}`, false},
		{"call keeps explicit acting_email", "", []string{"call", "mcp__superhuman__get_draft", "--args", `{"draft_id":"d1","acting_email":"z@x.com"}`, "--account", "work"}, "get_draft",
			`{"draft_id":"d1","acting_email":"z@x.com"}`, false},
		{"call write tool from stdin", `{"thread_id":"t1"}`, []string{"call", "create_or_update_reminder", "--args-file", "-"}, "create_or_update_reminder",
			`{"thread_id":"t1"}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _, err := runSH(t, tc.stdin, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			c := onlyCall(t, f)
			if c.Tool != tc.tool {
				t.Fatalf("tool = %s, want %s", c.Tool, tc.tool)
			}
			if c.Idempotent == tc.write {
				t.Fatalf("idempotent = %v, want %v", c.Idempotent, !tc.write)
			}
			jsonEqual(t, c.Args, tc.want)
		})
	}
}

func TestSuperhumanDraftBodyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "body.txt")
	os.WriteFile(path, []byte("from a file & more\n"), 0o600)
	f, _, err := runSH(t, "", "draft", "--thread", "t1", "--body-file", path)
	if err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, onlyCall(t, f).Args, `{"type":"reply","thread_id":"t1","body":"from a file &amp; more"}`)
}

func TestSuperhumanProjectAccount(t *testing.T) {
	useTestSHAccounts(t)
	path := filepath.Join(t.TempDir(), "triage-channels.json")
	os.WriteFile(path, []byte(`{"projects":{"acme":{"gmail":{"account":"client"}},"ht":{"gmail":{"account":"work"}},"misc":{}}}`), 0o600)
	for project, want := range map[string]string{"acme": "client@example.com", "ht": "work@example.com", "misc": "alex@example.com"} {
		f, _, err := runSH(t, "", "inbox", "--project", project, "--channels", path)
		if err != nil {
			t.Fatal(err)
		}
		if got := onlyCall(t, f).Args["acting_email"]; got != want {
			t.Errorf("project %s acting_email = %v, want %s", project, got, want)
		}
	}
}

func TestSuperhumanParseErrorsMakeNoCall(t *testing.T) {
	cases := [][]string{
		{"read"},
		{"read", "a", "b"},
		{"ask"},
		{"draft", "--thread", "t1"},
		{"draft", "--body", "x", "--type", "send"},
		{"draft", "--body", "x", "--body-file", "y"},
		{"archive", "t1"},
		{"inbox", "--account", "nobody"},
		{"inbox", "--limit", "0"},
		{"inbox", "--bogus"},
		{"search", "word", "--body", "other"},
		{"call", "list_labels", "--args", "[1]"},
		{"call"},
		{"nope"},
	}
	for _, args := range cases {
		f, _, err := runSH(t, "", args...)
		if err == nil {
			t.Errorf("%v: expected an error", args)
		}
		if len(f.calls) != 0 {
			t.Errorf("%v: made a call despite the error", args)
		}
	}
	if _, _, err := runSH(t, "", "inbox", "-h"); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-h = %v, want flag.ErrHelp", err)
	}
}

func TestSuperhumanCallDenylistBeforeNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "should not be reached", http.StatusTeapot)
	}))
	defer srv.Close()
	t.Setenv("SUPERHUMAN_MCP_URL", srv.URL)
	t.Setenv("SUPERHUMAN_ACCESS_TOKEN", "test-denylist")
	for _, tool := range []string{"send_draft", "trash_thread", "mark_spam", "share_thread", "unsubscribe", "remove_account",
		"invite_teammate", "delete_event", "create_shared_thread_comment", "update_settings", "set_default_account",
		"SEND_DRAFT", "mcp__superhuman__send_draft", "send-draft"} {
		var out bytes.Buffer
		err := superhumanMain(context.Background(), "call", []string{tool, "--args", `{"draft_id":"d1"}`}, shEnv{Stdin: strings.NewReader("")}, &out, shNewClient)
		if err == nil || !strings.Contains(err.Error(), "blocked in triage-cli") {
			t.Errorf("call %s: err = %v, want a refusal", tool, err)
		}
	}
	for _, args := range []string{`{"thread_id":"t","move_to_folder":"TRASH"}`, `{"thread_id":"t","add_labels":["trash"]}`, `{"thread_id":"t","add_labels":["SPAM"]}`} {
		var out bytes.Buffer
		err := superhumanMain(context.Background(), "call", []string{"update_thread", "--args", args}, shEnv{Stdin: strings.NewReader("")}, &out, shNewClient)
		if err == nil || !strings.Contains(err.Error(), "blocked in triage-cli") {
			t.Errorf("call update_thread %s: err = %v, want a refusal", args, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("denied tools reached the network %d times", n)
	}
}

func TestSuperhumanEndToEndOverMCP(t *testing.T) {
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-e2e" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &req)
		methods = append(methods, req.Method)
		w.Header().Set("Mcp-Session-Id", "s1")
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := `{}`
		if req.Method == "tools/call" {
			result = `{"structuredContent":{"accounts":[{"accountEmail":"a@example.com","isPrimary":true},{"accountEmail":"b@example.com","isPrimary":false}]}}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":"+string(req.ID)+",\"result\":"+result+"}\n\n")
	}))
	defer srv.Close()
	t.Setenv("SUPERHUMAN_MCP_URL", srv.URL)
	t.Setenv("SUPERHUMAN_ACCESS_TOKEN", "test-e2e")

	var out bytes.Buffer
	if err := superhumanMain(context.Background(), "accounts", nil, shEnv{}, &out, shNewClient); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "a@example.com  (primary)\nb@example.com\n" {
		t.Fatalf("accounts output = %q", got)
	}
	if strings.Join(methods, ",") != "initialize,notifications/initialized,tools/call" {
		t.Fatalf("methods = %v", methods)
	}

	res := superhumanStatusResult()
	if !res.OK || res.Detail != "2 linked accounts, primary a@example.com" {
		t.Fatalf("status = %+v", res)
	}
	t.Setenv("SUPERHUMAN_ACCESS_TOKEN", "test-wrong")
	res = superhumanStatusResult()
	if res.OK || strings.Contains(res.Detail, "test-wrong") {
		t.Fatalf("failed status = %+v, want not ok and no token", res)
	}
}

func TestSuperhumanJSONIsRaw(t *testing.T) {
	f := &fakeSH{reply: `{"threads":[{"thread_id":"t1"}],"next_cursor":"c2"}`}
	var out bytes.Buffer
	err := superhumanMain(context.Background(), "inbox", []string{"--json"}, shEnv{}, &out, func() shCaller { return f })
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got["next_cursor"] != "c2" {
		t.Fatalf("--json output = %s", out.String())
	}
}

func TestSuperhumanRenderers(t *testing.T) {
	threads := `{"threads":[{"thread_id":"t1","subject":"Hello","snippet":"<div>Hi &amp; bye</div>","labels":["UNREAD","INBOX"],"last_message_at":"2026-12-02T15:01:38Z","last_message_id":"m1","messages":[{"from":"sam@example.com"}]}],"next_cursor":"c2"}`
	var out bytes.Buffer
	if err := shRenderThreads(&out, json.RawMessage(threads)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"* 2026-12-02 15:01  sam@example.com  Hello", "thread t1  last m1", "Hi & bye", "--cursor c2"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("threads output missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	thread := `{"thread_id":"t1","subject":"S","last_message_id":"m2","messages":[{"message_id":"m2","from":"x@example.com","to":["y@example.com"],"sent_at":"2026-12-02T14:55:49Z","body":"<html><head><style>.a{}</style></head><body><p>First</p><p>Second &lt;3</p></body></html>"}]}`
	if err := shRenderThread(&out, json.RawMessage(thread)); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "First\nSecond <3") || strings.Contains(s, ".a{}") || !strings.Contains(s, "message m2") {
		t.Errorf("thread output:\n%s", s)
	}

	out.Reset()
	msg := `{"message":{"message_id":"m1","thread_id":"t1","subject":"Sub","from":"a@b.c","body":"plain <a@b.c> text"}}`
	if err := shRenderMessage(&out, json.RawMessage(msg)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "plain <a@b.c> text") {
		t.Errorf("plain text body was mangled:\n%s", out.String())
	}

	out.Reset()
	if err := shRenderDraftSaved(&out, json.RawMessage(`{"draft":{"draft_id":"d1","thread_id":"t1","to":["a@b.c"]}}`)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "draft saved, not sent: draft d1  thread t1") {
		t.Errorf("draft output:\n%s", out.String())
	}

	out.Reset()
	events := `{"events":[{"title":"London","start":"2026-11-22","end":"2026-12-09","is_all_day":true},{"title":"Standup","start":"2026-12-02T10:00:00+01:00","end":"2026-12-02T10:30:00+01:00","my_status":"accepted","meeting_url":"https://meet.example.com/x"}]}`
	if err := shRenderEvents(&out, json.RawMessage(events)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"2026-11-22 (all day)  London", "Standup  [accepted]", "https://meet.example.com/x"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("events output missing %q:\n%s", want, out.String())
		}
	}

	f, s, err := runSH(t, "", "tools")
	if err != nil || f.listed != 1 {
		t.Fatalf("tools: listed=%d err=%v", f.listed, err)
	}
	if !strings.Contains(s, "send_draft") || !strings.Contains(s, "[blocked]") {
		t.Errorf("tools output should mark blocked tools:\n%s", s)
	}
}

const shFiveAccounts = `{"accounts":[{"accountEmail":"work@example.com","isPrimary":true},{"accountEmail":"retired@example.com"},{"accountEmail":"alex@example.com"},{"accountEmail":"archive@example.com"},{"accountEmail":"client@example.com"}]}`

func TestSuperhumanRetiredAccountHiddenFromAccounts(t *testing.T) {
	useTestSHAccounts(t)
	f := &fakeSH{reply: shFiveAccounts}
	var out bytes.Buffer
	if err := superhumanMain(context.Background(), "accounts", nil, shEnv{}, &out, func() shCaller { return f }); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if strings.Contains(strings.ToLower(got), "retired@") {
		t.Fatalf("accounts output lists the retired account:\n%s", got)
	}
	for _, want := range []string{"work@example.com  (primary)", "alex@example.com", "archive@example.com", "client@example.com"} {
		if !strings.Contains(got, want) {
			t.Errorf("accounts output missing %q:\n%s", want, got)
		}
	}
	if n := strings.Count(strings.TrimSpace(got), "\n") + 1; n != 4 {
		t.Errorf("accounts output = %q, want 4 lines", got)
	}

	out.Reset()
	if err := superhumanMain(context.Background(), "accounts", []string{"--json"}, shEnv{}, &out, func() shCaller { return f }); err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Accounts []struct {
			AccountEmail string `json:"accountEmail"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	var emails []string
	for _, a := range decoded.Accounts {
		if strings.EqualFold(a.AccountEmail, "retired@example.com") {
			t.Fatalf("--json still lists the retired account:\n%s", out.String())
		}
		emails = append(emails, a.AccountEmail)
	}
	if len(emails) != 4 {
		t.Fatalf("--json accounts = %v, want the 4 live accounts", emails)
	}
}

func TestSuperhumanStatusCountsOnlyLiveAccounts(t *testing.T) {
	useTestSHAccounts(t)
	old := shNewClient
	shNewClient = func() shCaller { return &fakeSH{reply: shFiveAccounts} }
	defer func() { shNewClient = old }()
	if res := superhumanStatusResult(); !res.OK || res.Detail != "4 linked accounts, primary work@example.com" {
		t.Fatalf("status = %+v", res)
	}
}

func TestSuperhumanRetiredAccountIsRejected(t *testing.T) {
	useTestSHAccounts(t)
	for _, acc := range []string{"retired@example.com", "Retired@Example.com"} {
		f, _, err := runSH(t, "", "inbox", "--account", acc)
		if err == nil || !strings.Contains(err.Error(), "retired") {
			t.Fatalf("--account %s err = %v, want a retired account error", acc, err)
		}
		if len(f.calls) != 0 {
			t.Fatalf("--account %s still called Superhuman: %+v", acc, f.calls)
		}
	}
}

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

func readSSE(ctx context.Context, body io.Reader) <-chan ringEvent {
	out := make(chan ringEvent, 32)
	sc := bufio.NewScanner(body)
	go func() {
		defer close(out)
		var id int64
		for sc.Scan() {
			line := sc.Text()
			if v, ok := strings.CutPrefix(line, "id: "); ok {
				fmt.Sscanf(v, "%d", &id)
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				var ev ringEvent
				if json.Unmarshal([]byte(v), &ev) == nil {
					ev.ID = id
					select {
					case out <- ev:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()
	return out
}

func dialEvents(t *testing.T, srv *httptest.Server, lastEventID string) (*http.Response, <-chan ringEvent, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/events", nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+sendToken)
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("GET /v1/events = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		cancel()
		t.Fatalf("Content-Type = %q", ct)
	}
	return resp, readSSE(ctx, resp.Body), cancel
}

func nextEvent(t *testing.T, ch <-chan ringEvent) ringEvent {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("event stream closed")
		}
		return ev
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for an event")
		return ringEvent{}
	}
}

func TestSSEReplayNewerEvents(t *testing.T) {
	b, _, srv, _ := testBridge(t, nil)
	ev1 := b.events.emit("business", "chatA@s.whatsapp.net", kindMsg, "2026-01-02T03:04:05Z")
	ev2 := b.events.emit("business", "chatB@s.whatsapp.net", kindMsg, "2026-01-02T03:04:06Z")

	resp, events, cancel := dialEvents(t, srv, fmt.Sprintf("%d", ev1.ID))
	defer resp.Body.Close()
	defer cancel()

	got := nextEvent(t, events)
	if got.ID != ev2.ID || got.Kind != kindMsg || got.Chat != "chatB@s.whatsapp.net" {
		t.Errorf("first replayed event = %+v, want %+v", got, ev2)
	}
	ev3 := b.events.emit("personal", "chatC@s.whatsapp.net", kindMsg, "2026-01-02T03:04:07Z")
	got = nextEvent(t, events)
	if got.ID != ev3.ID {
		t.Errorf("live event = %+v, want %+v", got, ev3)
	}
}

func TestSSEResetWhenOlderThanRing(t *testing.T) {
	b, _, srv, _ := testBridge(t, nil)
	b.events.emit("business", "chatA@s.whatsapp.net", kindMsg, "2026-01-02T03:04:05Z")
	b.events.emit("business", "chatA@s.whatsapp.net", kindMsg, "2026-01-02T03:04:06Z")
	b.events.emit("business", "chatA@s.whatsapp.net", kindMsg, "2026-01-02T03:04:07Z")
	ev4 := b.events.emit("business", "chatA@s.whatsapp.net", kindMsg, "2026-01-02T03:04:08Z")

	b.events.mu.Lock()
	b.events.evs = b.events.evs[2:]
	b.events.mu.Unlock()

	resp, events, cancel := dialEvents(t, srv, "1")
	defer resp.Body.Close()
	defer cancel()
	got := nextEvent(t, events)
	if got.Kind != kindReset {
		t.Fatalf("first event = %+v, want a reset", got)
	}
	if got.ID != ev4.ID {
		t.Errorf("reset id = %d, want %d (the current max, so reconnects do not loop)", got.ID, ev4.ID)
	}

	ev5 := b.events.emit("business", "chatA@s.whatsapp.net", kindMsg, "2026-01-02T03:04:09Z")
	got = nextEvent(t, events)
	if got.ID != ev5.ID {
		t.Errorf("post-reset event = %+v, want %+v", got, ev5)
	}
	cancel()

	resp, events, cancel = dialEvents(t, srv, "9999999999999")
	defer resp.Body.Close()
	defer cancel()
	got = nextEvent(t, events)
	if got.Kind != kindReset {
		t.Fatalf("future Last-Event-ID = %+v, want a reset", got)
	}
}

func TestSSEReplayOffByOneNoReset(t *testing.T) {
	b, _, srv, _ := testBridge(t, nil)
	b.events.emit("business", "chatA@s.whatsapp.net", kindMsg, "2026-01-02T03:04:05Z")
	ev2 := b.events.emit("business", "chatA@s.whatsapp.net", kindMsg, "2026-01-02T03:04:06Z")

	b.events.mu.Lock()
	b.events.evs = b.events.evs[1:]
	b.events.mu.Unlock()

	resp, events, cancel := dialEvents(t, srv, fmt.Sprintf("%d", ev2.ID-1))
	defer resp.Body.Close()
	defer cancel()
	got := nextEvent(t, events)
	if got.Kind == kindReset {
		t.Fatalf("off-by-one Last-Event-ID got a reset, want a plain replay")
	}
	if got.ID != ev2.ID {
		t.Errorf("first replayed event = %+v, want %+v", got, ev2)
	}
}

func TestSSEFreshConnectGetsReset(t *testing.T) {
	b, _, srv, _ := testBridge(t, nil)
	ev1 := b.events.emit("business", "chatA@s.whatsapp.net", kindMsg, "2026-01-02T03:04:05Z")

	resp, events, cancel := dialEvents(t, srv, "")
	defer resp.Body.Close()
	defer cancel()
	got := nextEvent(t, events)
	if got.Kind != kindReset || got.ID != ev1.ID {
		t.Errorf("greeting = %+v, want a reset carrying the current max id %d", got, ev1.ID)
	}
}

func TestSSEHeartbeatComment(t *testing.T) {
	_, _, srv, _ := testBridge(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+sendToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	deadline := time.After(3 * time.Second)
	for sc.Scan() {
		select {
		case <-deadline:
			t.Fatalf("no heartbeat comment within the window, last line %q", sc.Text())
		default:
		}
		if strings.HasPrefix(sc.Text(), ": ") {
			return
		}
	}
	t.Error("no heartbeat comment observed")
}

func TestPollerEmitsMsgOnActivityChange(t *testing.T) {
	chat := "chatA@s.whatsapp.net"
	ts1 := "2026-01-02T03:04:05Z"
	ts2 := "2026-01-02T03:04:09Z"
	curTS := ts1
	b, _, _, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Read && len(args) >= 2 && args[0] == "chats" && args[1] == "list" {
			return envOK(fmt.Sprintf(`[{"jid":%q,"kind":"dm","last_message_ts":%q,"unread_count":0}]`, chat, curTS)), nil
		}
		return envOK(`null`), nil
	})

	b.pollAccount("business")
	if got := ringEvents(b); len(got) != 0 {
		t.Fatalf("baseline poll emitted %v, want none", got)
	}
	if b.lastActivity("business") != ts1 {
		t.Errorf("lastActivity = %q, want %q", b.lastActivity("business"), ts1)
	}

	curTS = ts2
	b.pollAccount("business")
	evs := ringEvents(b)
	if len(evs) != 1 {
		t.Fatalf("second poll emitted %d events, want 1", len(evs))
	}
	if evs[0].Kind != kindMsg || evs[0].Account != "business" || evs[0].Chat != chat || evs[0].TS != ts2 {
		t.Errorf("event = %+v", evs[0])
	}
	if b.lastActivity("business") != ts2 {
		t.Errorf("lastActivity = %q, want %q", b.lastActivity("business"), ts2)
	}

	b.pollAccount("business")
	if got := ringEvents(b); len(got) != 1 {
		t.Fatalf("third poll emitted %v, want no new events", got)
	}
}

func TestReactMarkReadArchive(t *testing.T) {
	var reactArgs, markReadArgs, archiveArgs []string
	row := envOK(`{"MsgID":"MREACT","ChatJID":"chatA@s.whatsapp.net","SenderJID":"15550100100@s.whatsapp.net"}`)
	help := "Usage:\n  wacli chats mark-read [flags]\n\nFlags:\n      --receipts   also send read receipts\n"
	b, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		switch {
		case len(args) >= 2 && args[0] == "messages" && args[1] == "show":
			return row, nil
		case mode == whatsapp.Send && len(args) >= 2 && args[0] == "send" && args[1] == "react":
			reactArgs = args
			return envOK(`{"id":"REACTED"}`), nil
		case mode == whatsapp.Read && len(args) >= 2 && args[0] == "chats" && args[1] == "mark-read" && lastIs(args, "--help"):
			return help, nil
		case mode == whatsapp.Send && len(args) >= 2 && args[0] == "chats" && args[1] == "mark-read":
			markReadArgs = args
			return envOK(`{"ok":true}`), nil
		case mode == whatsapp.Send && len(args) >= 2 && args[0] == "chats" && (args[1] == "archive" || args[1] == "unarchive"):
			archiveArgs = args
			return envOK(`null`), nil
		}
		return envOK(`null`), nil
	})

	status, body := postJSON(t, srv, sendToken, "/v1/react", `{"account":"business","chat":"business:chatA@s.whatsapp.net","msg":"business:MREACT","emoji":"👍","client_id":"react-1"}`)
	if status != 200 {
		t.Fatalf("react status %d: %s", status, body)
	}
	if got := strings.Join(reactArgs, " "); got != "send react --to chatA@s.whatsapp.net --id MREACT --reaction 👍 --sender 15550100100@s.whatsapp.net" {
		t.Errorf("react args = %q", got)
	}
	var res sendResult
	if err := json.Unmarshal(body, &res); err != nil || res.Status != "sent" || res.MsgID != "REACTED" {
		t.Errorf("react body = %s", body)
	}

	status, body = postJSON(t, srv, sendToken, "/v1/mark-read", `{"account":"business","chat":"chatA@s.whatsapp.net"}`)
	if status != 200 {
		t.Fatalf("mark-read status %d: %s", status, body)
	}
	if got := strings.Join(markReadArgs, " "); got != "chats mark-read --chat chatA@s.whatsapp.net --receipts" {
		t.Errorf("mark-read args = %q, want --receipts", got)
	}

	status, body = postJSON(t, srv, sendToken, "/v1/archive", `{"account":"business","chat":"chatA@s.whatsapp.net","archived":false}`)
	if status != 200 {
		t.Fatalf("archive status %d: %s", status, body)
	}
	if len(archiveArgs) < 2 || archiveArgs[1] != "unarchive" {
		t.Errorf("archive args = %v, want unarchive", archiveArgs)
	}

	kinds := map[string]int{}
	for _, ev := range ringEvents(b) {
		kinds[ev.Kind]++
	}
	if kinds[kindReact] != 1 || kinds[kindRead] != 1 || kinds[kindArchive] != 1 {
		t.Errorf("event kinds = %v, want one react, one read, one archive", kinds)
	}
}

func TestChatHash(t *testing.T) {
	for _, tc := range []struct{ chat, want string }{
		{"", "e3b0c44298fc"},
		{"abc", "ba7816bf8f01"},
		{"chatA@s.whatsapp.net", "7bbd2ccc4d19"},
	} {
		if got := chatHash(tc.chat); got != tc.want {
			t.Errorf("chatHash(%q) = %q, want %q", tc.chat, got, tc.want)
		}
	}
	t.Logf("hash=%s", chatHash("chatA@s.whatsapp.net"))
}

func TestHandleMarkReadSuccessLog(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		paused, queued, fail bool
	}{
		{name: "direct"},
		{name: "paused", paused: true},
		{name: "queued", paused: true, queued: true},
		{name: "failed", fail: true},
		{name: "paused-failed", paused: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := func(mode whatsapp.Mode, args []string) (string, error) {
				if mode == whatsapp.Send && tc.fail {
					return "", errors.New("mark-read failed")
				}
				return envOK(`{"ok":true}`), nil
			}
			var srv *httptest.Server
			var finished chan struct{}
			if tc.paused {
				b, units, server := testBridgePause(t, handler)
				srv = server
				finished = make(chan struct{})
				onStart := units.onStart
				units.onStart = func(unit string) {
					onStart(unit)
					close(finished)
				}
				if tc.queued {
					b.noQueuedReads = false
					b.pauser.respondWait = 0
				}
			} else {
				_, _, srv, _ = testBridge(t, handler)
			}
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			status, body := postJSON(t, srv, sendToken, "/v1/mark-read", `{"chat":"business:chatA@s.whatsapp.net"}`)
			wantStatus := http.StatusOK
			if tc.queued {
				wantStatus = http.StatusAccepted
			} else if tc.fail {
				wantStatus = http.StatusBadGateway
			}
			if status != wantStatus {
				t.Fatalf("mark-read status = %d, want %d: %s", status, wantStatus, body)
			}
			if finished != nil {
				select {
				case <-finished:
				case <-time.After(3 * time.Second):
					t.Fatal("paused mark-read did not finish")
				}
			}
			out := logs.String()
			want := "mark-read ok account=business chat=7bbd2ccc4d19\n"
			if tc.fail {
				if strings.Contains(out, "mark-read ok") {
					t.Errorf("failed mark-read logged success: %q", out)
				}
			} else if strings.Count(out, "mark-read ok") != 1 || !strings.Contains(out, want) {
				t.Errorf("success log = %q, want exactly one %q", out, want)
			}
			if strings.Contains(out, "chatA@s.whatsapp.net") {
				t.Errorf("mark-read log contains raw JID: %q", out)
			}
		})
	}
}

func lastIs(args []string, s string) bool {
	return len(args) > 0 && args[len(args)-1] == s
}

func TestMultipartSend(t *testing.T) {
	var sendFileArgs []string
	var fileContent []byte
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "send" && args[1] == "file" {
			sendFileArgs = args
			for i, a := range args {
				if a == "--file" && i+1 < len(args) {
					data, _ := os.ReadFile(args[i+1])
					fileContent = data
				}
			}
			return envOK(`{"id":"FILESENT"}`), nil
		}
		return envOK(`null`), nil
	})

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	w.WriteField("account", "business")
	w.WriteField("chat", "business:chatA@s.whatsapp.net")
	w.WriteField("text", "see attachment")
	w.WriteField("client_id", "file-1")
	w.WriteField("ptt", "true")
	fw, err := w.CreateFormFile("file", "report.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte("attachment bytes")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/send", &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+sendToken)
	req.Header.Set("Content-Type", w.FormDataContentType())
	status, body := doReq(t, req)
	if status != 200 {
		t.Fatalf("multipart send status %d: %s", status, body)
	}
	var res sendResult
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("parse %s: %v", body, err)
	}
	if res.MsgID != "FILESENT" || res.Status != "sent" || res.ClientID != "file-1" {
		t.Errorf("res = %+v", res)
	}
	if string(fileContent) != "attachment bytes" {
		t.Errorf("uploaded file content = %q", fileContent)
	}
	joined := strings.Join(sendFileArgs, " ")
	for _, want := range []string{"--to chatA@s.whatsapp.net", "--filename report.txt", "--caption see attachment", "--ptt"} {
		if !strings.Contains(joined, want) {
			t.Errorf("send file args %q missing %q", joined, want)
		}
	}
	var uploadPath string
	for i, a := range sendFileArgs {
		if a == "--file" {
			uploadPath = sendFileArgs[i+1]
		}
	}
	if uploadPath == "" {
		t.Fatal("no --file path recorded")
	}
	if _, err := os.Stat(uploadPath); !os.IsNotExist(err) {
		t.Errorf("temp upload %s still exists after the send", uploadPath)
	}
}

func TestAvatar404WithoutPictureURL(t *testing.T) {
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if len(args) >= 2 && args[0] == "profile" && args[1] == "picture-info" {
			return envOK(`{"id":"pic-id"}`), nil
		}
		return envOK(`null`), nil
	})
	status, _ := getJSON(t, srv, sendToken, "/v1/avatar/business/chatA@s.whatsapp.net")
	if status != 404 {
		t.Errorf("avatar without url = %d, want 404", status)
	}
}

func TestAvatarNoPictureIsCached(t *testing.T) {
	calls := 0
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if len(args) >= 2 && args[0] == "profile" && args[1] == "picture-info" {
			calls++
			return "", errors.New("exit status 1")
		}
		return envOK(`null`), nil
	})
	for i := 0; i < 2; i++ {
		if status, _ := getJSON(t, srv, sendToken, "/v1/avatar/business/chatA@s.whatsapp.net"); status != 404 {
			t.Fatalf("lookup %d = %d, want 404", i, status)
		}
	}
	if calls != 1 {
		t.Errorf("picture-info ran %d times, want 1", calls)
	}
}

func TestAccountsAndHealth(t *testing.T) {
	authed := true
	chats := envOK(`[{"jid":"chatA@s.whatsapp.net","kind":"dm","last_message_ts":"2026-01-02T03:04:05Z","unread_count":0}]`)
	b, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		switch {
		case len(args) >= 2 && args[0] == "auth" && args[1] == "status":
			if authed {
				return envOK(`{"authenticated":true,"linked_jid":"15550100200@s.whatsapp.net","phone":"15550100200"}`), nil
			}
			return envOK(`{"authenticated":false}`), nil
		case mode == whatsapp.Read && len(args) >= 2 && args[0] == "chats" && args[1] == "list":
			return chats, nil
		}
		return envOK(`null`), nil
	})
	b.pollAccount("business")

	status, body := getJSON(t, srv, sendToken, "/v1/accounts")
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	var accounts []map[string]any
	if err := json.Unmarshal(body, &accounts); err != nil {
		t.Fatalf("parse %s: %v", body, err)
	}
	var row map[string]any
	for _, a := range accounts {
		if a["account"] == "business" {
			row = a
		}
	}
	if row == nil {
		t.Fatalf("no business row in %s", body)
	}
	if row["state"] != "linked" || row["jid"] != "15550100200@s.whatsapp.net" {
		t.Errorf("business row = %v", row)
	}
	if row["last_event_at"] != "2026-01-02T03:04:05Z" {
		t.Errorf("last_event_at = %v, want the newest chat ts", row["last_event_at"])
	}

	status, body = getJSON(t, srv, sendToken, "/v1/health")
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	var health struct {
		OK       bool             `json:"ok"`
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(body, &health); err != nil {
		t.Fatalf("parse %s: %v", body, err)
	}
	if !health.OK || len(health.Accounts) == 0 {
		t.Fatalf("health = %s", body)
	}

	authed = false
	status, body = getJSON(t, srv, sendToken, "/v1/accounts")
	var loggedOut []map[string]any
	json.Unmarshal(body, &loggedOut)
	for _, a := range loggedOut {
		if a["account"] == "business" && a["state"] != "logged_out" {
			t.Errorf("after logout state = %v, want logged_out", a)
		}
	}
}

func TestGroupsPrefixing(t *testing.T) {
	_, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Read && len(args) >= 2 && args[0] == "groups" && args[1] == "list" {
			return envOK(`[{"JID":"120363@g.us","Name":"Testers","OwnerJID":"614@s.whatsapp.net"}]`), nil
		}
		return envOK(`null`), nil
	})
	status, body := getJSON(t, srv, sendToken, "/v1/groups?account=business")
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil || len(rows) != 1 {
		t.Fatalf("groups = %s", body)
	}
	if rows[0]["JID"] != "business:120363@g.us" || rows[0]["Name"] != "Testers" {
		t.Errorf("group row = %v", rows[0])
	}
}

func TestResolveIDAndPrefixHelpers(t *testing.T) {
	cases := []struct {
		account, id           string
		wantAccount, wantBare string
		wantErr               bool
	}{
		{"", "business:614@s.whatsapp.net", "business", "614@s.whatsapp.net", false},
		{"business", "614@s.whatsapp.net", "business", "614@s.whatsapp.net", false},
		{"business", "business:614@s.whatsapp.net", "business", "614@s.whatsapp.net", false},
		{"personal", "business:614@s.whatsapp.net", "", "", true},
		{"", "614@s.whatsapp.net", "", "", true},
	}
	for _, tc := range cases {
		gotAccount, gotBare, err := resolveID(tc.account, tc.id)
		if tc.wantErr {
			if err == nil {
				t.Errorf("resolveID(%q, %q): want an error", tc.account, tc.id)
			}
			continue
		}
		if err != nil {
			t.Errorf("resolveID(%q, %q): %v", tc.account, tc.id, err)
			continue
		}
		if gotAccount != tc.wantAccount || gotBare != tc.wantBare {
			t.Errorf("resolveID(%q, %q) = %q, %q; want %q, %q", tc.account, tc.id, gotAccount, gotBare, tc.wantAccount, tc.wantBare)
		}
	}
	if _, bare := splitPrefix("personal:3EB0.ID1"); bare != "3EB0.ID1" {
		t.Errorf("splitPrefix bare = %q", bare)
	}
	if a, _ := splitPrefix("not-a-prefix@s.whatsapp.net"); a != "" {
		t.Errorf("splitPrefix account = %q, want empty", a)
	}

	id, raw, ts, err := parseBefore("business:M2:2026-01-02T09:00:00Z")
	if err != nil || id != "business:M2" || raw != "2026-01-02T09:00:00Z" || ts.IsZero() {
		t.Errorf("parseBefore = %q %q %v %v", id, raw, ts, err)
	}
	if _, _, _, err := parseBefore("M2:not-a-time"); err == nil {
		t.Error("parseBefore accepted a malformed ts")
	}

	row := json.RawMessage(`{"MsgID":"M1","num":3,"flag":true,"nested":{"a":1}}`)
	p, err := prefixRow(row, "business", "MsgID")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if json.Unmarshal(p, &m); err != nil {
		t.Fatal(err)
	}
	if m["MsgID"] != "business:M1" || m["num"] != float64(3) || m["nested"].(map[string]any)["a"] != float64(1) {
		t.Errorf("prefixRow = %s", p)
	}
}

func TestPrintNewKey(t *testing.T) {
	saved := os.Stdout
	r, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = wr
	defer func() { os.Stdout = saved }()

	if err := printNewKey("device", "telepathy"); err == nil {
		t.Error("printNewKey accepted an unknown scope")
	}
	if err := printNewKey("device", scopeRead); err != nil {
		t.Errorf("printNewKey(read): %v", err)
	}
	if err := printNewKey("device", scopeSend); err != nil {
		t.Errorf("printNewKey(send): %v", err)
	}
	wr.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"key for device", `{"name":"device","sha256":`} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q missing %q", out, want)
		}
	}
	if n := strings.Count(out, "key for device (shown once"); n != 2 {
		t.Errorf("printed %d key blocks, want 2 (one per scope)", n)
	}
}

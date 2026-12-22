package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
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

type uploadTransport func(*http.Request) (*http.Response, error)

func (f uploadTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type uploadFixture struct {
	mu            sync.Mutex
	calls         map[string]int
	bytes         []byte
	lost          bool
	shared        bool
	block         chan struct{}
	started       chan struct{}
	blockNext     bool
	grantFailures int
	byteFailures  int
	infoRate      bool
	accepted      map[string]bool
	granted       map[string]bool
	uploaded      map[string]bool
	issues        []string
}

func (f *uploadFixture) client() *http.Client {
	return &http.Client{Transport: uploadTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		method := strings.TrimPrefix(r.URL.Path, "/api/")
		if r.URL.Host == "files.slack.com" {
			data, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.bytes = data
			if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
				f.issues = append(f.issues, "credentials leaked")
			}
			fail := f.byteFailures > 0
			if fail {
				f.byteFailures--
			} else {
				id := strings.TrimPrefix(r.URL.Path, "/upload/v1/")
				if !f.granted[id] {
					f.issues = append(f.issues, "bytes sent without grant")
				}
				if f.uploaded == nil {
					f.uploaded = map[string]bool{}
				}
				f.uploaded[id] = true
			}
			f.mu.Unlock()
			if fail {
				return nil, errors.New("byte transfer failed")
			}
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
		}
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		f.mu.Lock()
		f.calls[method]++
		var body string
		switch method {
		case "files.getUploadURLExternal":
			if r.Form.Get("filename") != "picture.png" || r.Form.Get("length") != "11" {
				f.issues = append(f.issues, "invalid grant fields")
			}
			if f.grantFailures > 0 {
				f.grantFailures--
				f.mu.Unlock()
				return nil, errors.New("grant failed")
			}
			id := fmt.Sprintf("F%06d", f.calls[method])
			if f.granted == nil {
				f.granted = map[string]bool{}
			}
			f.granted[id] = true
			body = fmt.Sprintf(`{"ok":true,"upload_url":"https://files.slack.com/upload/v1/%s","file_id":"%s"}`, id, id)
		case "files.completeUploadExternal":
			var files []struct {
				ID    string `json:"id"`
				Title string `json:"title"`
			}
			if json.Unmarshal([]byte(r.Form.Get("files")), &files) != nil || len(files) != 1 || !f.uploaded[files[0].ID] || files[0].Title != "picture.png" || r.Form.Get("channel_id") != "C1" || r.Form.Get("thread_ts") != "1700000000.000001" || r.Form.Get("initial_comment") != "caption" {
				f.issues = append(f.issues, "invalid completion fields")
				f.mu.Unlock()
				return nil, errors.New("invalid completion fields")
			}
			id := files[0].ID
			if f.started != nil && f.blockNext {
				f.blockNext = false
				started, block := f.started, f.block
				f.mu.Unlock()
				close(started)
				<-block
				f.mu.Lock()
			}
			if f.accepted == nil {
				f.accepted = map[string]bool{}
			}
			f.accepted[id] = true
			if f.lost {
				f.mu.Unlock()
				return nil, errors.New("lost completion")
			}
			body = `{"ok":true}`
		case "files.info":
			id := r.Form.Get("file")
			if f.infoRate {
				f.mu.Unlock()
				return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"60"}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			}
			if f.shared && f.accepted[id] {
				body = fmt.Sprintf(`{"ok":true,"file":{"id":%q,"shares":{"private":{"C1":[{"ts":"1700000001.000002","thread_ts":"1700000000.000001"}]}}}}`, id)
			} else {
				body = fmt.Sprintf(`{"ok":true,"file":{"id":%q,"shares":{}}}`, id)
			}
		default:
			f.issues = append(f.issues, "unexpected method "+method)
			f.mu.Unlock()
			return nil, errors.New("unexpected method")
		}
		f.mu.Unlock()
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
}

func uploadRequest(t *testing.T, h *hub, content string) *httptest.ResponseRecorder {
	return uploadRequestFor(t, h, slackChat, "stable-id", content, context.Background())
}

func uploadRequestFor(t *testing.T, h *hub, chat, id, content string, ctx context.Context) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for key, value := range map[string]string{"account": "hub", "chat": chat, "text": "caption", "reply_to": "1700000000.000001", "client_id": id, "ptt": "false"} {
		if err := form.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	part, err := form.CreateFormFile("file", "picture.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(part, content); err != nil {
		t.Fatal(err)
	}
	if err = form.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/wazig/send", &body).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("Content-Type", form.FormDataContentType())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func uploadLedgerDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "slack-uploads")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func uploadHub(t *testing.T, f *uploadFixture, dir string) *hub {
	t.Helper()
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.issues) != 0 {
			t.Errorf("fixture contract: %v", f.issues)
		}
	})
	h, _ := newFixtureHub(t)
	h.uploadLedger = &slackUploadLedger{dir: dir}
	team := h.teams["TTESTA"]
	team.client = f.client()
	team.uploadClient = f.client()
	return h
}

func TestSlackUploadCreatesPrivateLedger(t *testing.T) {
	f := &uploadFixture{calls: map[string]int{}, shared: true}
	dir := filepath.Join(t.TempDir(), "slack-uploads")
	h := uploadHub(t, f, dir)
	w := uploadRequest(t, h, "image-bytes")
	if w.Code != http.StatusOK {
		t.Fatalf("new upload status %d %s", w.Code, w.Body.String())
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("ledger directory permissions: %v %v", info, err)
	}
	if f.calls["files.getUploadURLExternal"] != 1 || f.calls["files.completeUploadExternal"] != 1 || f.calls["files.info"] != 1 || string(f.bytes) != "image-bytes" {
		t.Fatal("new upload did not complete the multipart contract")
	}
}

func TestSlackUploadCanonicalAndConflict(t *testing.T) {
	f := &uploadFixture{calls: map[string]int{}, shared: true}
	h := uploadHub(t, f, uploadLedgerDir(t))
	w := uploadRequest(t, h, "image-bytes")
	var reply sendReply
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Status != "sent" || reply.MsgID != "1700000001.000002" || reply.ClientID != "stable-id" {
		t.Fatalf("unexpected reply %d %s", w.Code, w.Body.String())
	}
	if string(f.bytes) != "image-bytes" {
		t.Fatal("upload bytes changed")
	}
	data, err := os.ReadFile(h.uploadLedger.path("TTESTA", "stable-id") + ".json")
	var saved slackUploadRecord
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.Stage != "sent" || saved.Checks < 1 || saved.Checks > 3 {
		t.Fatalf("old-reader incompatible record: %s, %v", data, err)
	}
	if w = uploadRequest(t, h, "image-bytes"); w.Code != 200 {
		t.Fatalf("duplicate status %d", w.Code)
	}
	if w = uploadRequest(t, h, "changed"); w.Code != http.StatusConflict {
		t.Fatalf("changed payload status %d", w.Code)
	}
	if f.calls["files.completeUploadExternal"] != 1 {
		t.Fatal("completion repeated")
	}
}

func TestSlackUploadLostCompletionRestart(t *testing.T) {
	f := &uploadFixture{calls: map[string]int{}, lost: true}
	dir := uploadLedgerDir(t)
	h := uploadHub(t, f, dir)
	w := uploadRequest(t, h, "image-bytes")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"status":"unknown"`) {
		t.Fatalf("unknown status %d %s", w.Code, w.Body.String())
	}
	f.shared = true
	h = uploadHub(t, f, dir)
	w = uploadRequest(t, h, "image-bytes")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"msg_id":"1700000001.000002"`) {
		t.Fatalf("recovery %d %s", w.Code, w.Body.String())
	}
	if f.calls["files.completeUploadExternal"] != 1 {
		t.Fatal("completion repeated after restart")
	}
}

func TestSlackUploadConcurrentDuplicate(t *testing.T) {
	f := &uploadFixture{calls: map[string]int{}, shared: true, started: make(chan struct{}), block: make(chan struct{}), blockNext: true}
	h := uploadHub(t, f, uploadLedgerDir(t))
	done := make(chan *httptest.ResponseRecorder, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := sync.OnceFunc(func() { close(f.block) })
	defer release()
	go func() { done <- uploadRequestFor(t, h, slackChat, "stable-id", "image-bytes", ctx) }()
	select {
	case <-f.started:
	case w := <-done:
		t.Fatalf("first request ended before completion: %d %s", w.Code, w.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not reach completion")
	}
	duplicate := make(chan *httptest.ResponseRecorder, 1)
	go func() { duplicate <- uploadRequestFor(t, h, slackChat, "stable-id", "image-bytes", ctx) }()
	select {
	case w := <-duplicate:
		if w.Code != http.StatusConflict {
			t.Fatalf("in-flight status %d", w.Code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("duplicate request did not finish")
	}
	release()
	select {
	case w := <-done:
		if w.Code != 200 {
			t.Fatalf("first status %d", w.Code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not finish after release")
	}
	if f.calls["files.completeUploadExternal"] != 1 {
		t.Fatal("concurrent completion repeated")
	}
}

func TestSlackUploadURLSafety(t *testing.T) {
	for _, raw := range []string{"http://files.slack.com/upload/v1/a", "https://files.slack.com.evil.invalid/upload/v1/a", "https://user@files.slack.com/upload/v1/a", "https://files.slack.com:443/upload/v1/a", "https://files.slack.com/upload/v1/../a", "https://files.slack.com/upload/v1/%2e%2e/a", "https://127.0.0.1/upload/v1/a", "https://files.slack.com/upload/v1/a#fragment"} {
		if slackUploadURL(raw) {
			t.Fatalf("accepted unsafe URL %q", raw)
		}
	}
	if !slackUploadURL("https://files.slack.com/upload/v1/a?token=opaque") {
		t.Fatal("rejected Slack URL")
	}
}

func TestSlackUploadMalformedAndOversized(t *testing.T) {
	f := &uploadFixture{calls: map[string]int{}, shared: true}
	dir := uploadLedgerDir(t)
	h := uploadHub(t, f, dir)
	for _, item := range []struct{ contentType, body string }{
		{"multipart/form-data; boundary=abc", "--abc\r\nmalformed"},
		{"multipart/form-data; boundary=abc", "--abc\r\nContent-Disposition: form-data; name=\"file\"; filename=\"../escape\"\r\n\r\nx\r\n--abc--\r\n"},
	} {
		if _, err := parseSlackUpload(item.contentType, []byte(item.body)); err == nil {
			t.Fatal("accepted invalid multipart")
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/wazig/send", io.LimitReader(strings.NewReader(strings.Repeat("x", (64<<20)+1)), (64<<20)+1))
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("Content-Type", "multipart/form-data; boundary=abc")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status %d", w.Code)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("unexpected temporary files: %v %v", entries, err)
	}
	if len(f.calls) != 0 {
		t.Fatal("invalid request reached Slack")
	}
}

func TestSlackUploadThreadShareValidation(t *testing.T) {
	var file slackUploadFile
	if err := json.Unmarshal([]byte(`{"id":"F123","shares":{"public":{"C1":[{"ts":"1700000001.000002","thread_ts":"1700000000.000009"}]}}}`), &file); err != nil {
		t.Fatal(err)
	}
	if slackUploadSharedTS(file, "C1", "1700000000.000001") != "" || slackUploadSharedTS(file, "C2", "1700000000.000009") != "" {
		t.Fatal("accepted wrong share")
	}
	if slackUploadSharedTS(file, "C1", "1700000000.000009") != "1700000001.000002" {
		t.Fatal("missing thread message timestamp")
	}
}

func TestSlackUploadRejectsRedirectAndCredentials(t *testing.T) {
	client := newSlackUploadClient()
	calls := 0
	client.Transport = uploadTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("credentials leaked")
		}
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"https://private.invalid/"}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})
	if uploadSlackBytes(context.Background(), client, "https://files.slack.com/upload/v1/opaque", []byte("data")) == nil || calls != 1 {
		t.Fatal("redirect followed or accepted")
	}
}

func TestSlackUploadJSONClientIDConflict(t *testing.T) {
	f := &uploadFixture{calls: map[string]int{}, shared: true}
	dir := uploadLedgerDir(t)
	h := uploadHub(t, f, dir)
	if w := uploadRequest(t, h, "image-bytes"); w.Code != http.StatusOK {
		t.Fatalf("upload status %d", w.Code)
	}
	h = uploadHub(t, f, dir)
	w := request(h, http.MethodPost, "send", `{"chat":"slack:TTESTA:C1","text":"different","client_id":"stable-id"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("JSON reuse status %d", w.Code)
	}
}

func TestSlackUploadRejectsTraversal(t *testing.T) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for key, value := range map[string]string{"account": "hub", "chat": slackChat, "client_id": "stable-id"} {
		if err := form.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	part, err := form.CreateFormFile("file", "../secret.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write([]byte("image")); err != nil {
		t.Fatal(err)
	}
	if err = form.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = parseSlackUpload(form.FormDataContentType(), body.Bytes()); err == nil {
		t.Fatal("accepted traversal filename")
	}
}

func TestSlackUploadPrecompletionResumesAfterFailuresAndRestart(t *testing.T) {
	for _, failure := range []string{"grant", "bytes"} {
		t.Run(failure, func(t *testing.T) {
			f := &uploadFixture{calls: map[string]int{}, shared: true}
			if failure == "grant" {
				f.grantFailures = 1
			} else {
				f.byteFailures = 1
			}
			dir := uploadLedgerDir(t)
			h := uploadHub(t, f, dir)
			if w := uploadRequest(t, h, "image-bytes"); w.Code != http.StatusConflict {
				t.Fatalf("failure status %d", w.Code)
			}
			if f.calls["files.completeUploadExternal"] != 0 {
				t.Fatal("completed before retry")
			}
			h = uploadHub(t, f, dir)
			if w := uploadRequest(t, h, "image-bytes"); w.Code != http.StatusOK {
				t.Fatalf("retry status %d: %s", w.Code, w.Body.String())
			}
			if f.calls["files.completeUploadExternal"] != 1 {
				t.Fatal("expected one completion")
			}
		})
	}
}

func TestSlackUploadReconcileAfterRepeatedMissesAndRateLimit(t *testing.T) {
	f := &uploadFixture{calls: map[string]int{}, lost: true, infoRate: true}
	dir := uploadLedgerDir(t)
	h := uploadHub(t, f, dir)
	if w := uploadRequest(t, h, "image-bytes"); w.Code != http.StatusConflict {
		t.Fatal("expected unknown")
	}
	for i := 0; i < 4; i++ {
		if w := uploadRequest(t, h, "image-bytes"); w.Code != http.StatusConflict {
			t.Fatal("expected rate-limited unknown")
		}
	}
	if f.calls["files.info"] != 1 {
		t.Fatalf("backoff ignored: %d", f.calls["files.info"])
	}
	team := h.teams["TTESTA"]
	team.mu.Lock()
	team.retryUntil["files.info"] = time.Now().Add(-time.Second)
	team.mu.Unlock()
	f.mu.Lock()
	f.infoRate = false
	f.mu.Unlock()
	for i := 0; i < 4; i++ {
		if w := uploadRequest(t, h, "image-bytes"); w.Code != http.StatusConflict {
			t.Fatal("unshared file accepted")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if w := uploadRequestFor(t, h, slackChat, "stable-id", "image-bytes", ctx); w.Code != http.StatusConflict {
		t.Fatal("cancelled lookup accepted")
	}
	f.mu.Lock()
	f.shared = true
	f.mu.Unlock()
	h = uploadHub(t, f, dir)
	if w := uploadRequest(t, h, "image-bytes"); w.Code != http.StatusOK {
		t.Fatalf("late share status %d %s", w.Code, w.Body.String())
	}
	if f.calls["files.getUploadURLExternal"] != 1 || f.calls["files.completeUploadExternal"] != 1 {
		t.Fatal("reconciliation repeated upload or completion")
	}
}

func TestSlackUploadIndependentOperations(t *testing.T) {
	f := &uploadFixture{calls: map[string]int{}, shared: true}
	h := uploadHub(t, f, uploadLedgerDir(t))
	if w := uploadRequestFor(t, h, slackChat, "sent", "image-bytes", context.Background()); w.Code != http.StatusOK {
		t.Fatal("initial send failed")
	}
	other := newSlackTeam("TTESTB", h.teams["TTESTA"].workspace, h.teams["TTESTA"].cookie)
	other.apiBase = h.teams["TTESTA"].apiBase
	other.limit = newLimiter(0)
	other.client = f.client()
	other.uploadClient = f.client()
	h.teams["TTESTB"] = other
	f.mu.Lock()
	f.started = make(chan struct{})
	f.block = make(chan struct{})
	f.blockNext = true
	started, block := f.started, f.block
	f.mu.Unlock()
	done := make(chan *httptest.ResponseRecorder, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := sync.OnceFunc(func() { close(block) })
	defer release()
	go func() { done <- uploadRequestFor(t, h, slackChat, "blocked", "image-bytes", ctx) }()
	select {
	case <-started:
	case w := <-done:
		t.Fatalf("blocked request ended before completion: %d %s", w.Code, w.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("blocked request did not reach completion")
	}
	if w := uploadRequestFor(t, h, slackChat, "new", "image-bytes", context.Background()); w.Code != http.StatusOK {
		t.Errorf("independent send status %d", w.Code)
	}
	if w := uploadRequestFor(t, h, "slack:TTESTB:C1", "workspace", "image-bytes", context.Background()); w.Code != http.StatusOK {
		t.Errorf("other workspace status %d", w.Code)
	}
	if w := uploadRequestFor(t, h, slackChat, "sent", "image-bytes", context.Background()); w.Code != http.StatusOK {
		t.Errorf("sent replay status %d", w.Code)
	}
	if w := uploadRequestFor(t, h, slackChat, "blocked", "image-bytes", context.Background()); w.Code != http.StatusConflict {
		t.Errorf("same id status %d", w.Code)
	}
	release()
	select {
	case w := <-done:
		if w.Code != http.StatusOK {
			t.Fatalf("blocked send status %d", w.Code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked request did not finish after release")
	}
	if f.calls["files.completeUploadExternal"] != 4 {
		t.Fatalf("completion count %d", f.calls["files.completeUploadExternal"])
	}
}

func TestSlackUploadFixtureRejectsBadContracts(t *testing.T) {
	f := &uploadFixture{calls: map[string]int{}}
	client := f.client()
	call := func(method string, values url.Values) {
		t.Helper()
		r, err := http.NewRequest(http.MethodPost, "https://slack.invalid/api/"+method, strings.NewReader(values.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, _ := client.Do(r)
		if resp != nil {
			resp.Body.Close()
		}
	}
	call("files.getUploadURLExternal", url.Values{"filename": {"wrong"}, "length": {"11"}})
	call("files.getUploadURLExternal", url.Values{"filename": {"picture.png"}, "length": {"12"}})
	f.uploaded = map[string]bool{"F1": true}
	base := url.Values{"files": {`[{"id":"F1","title":"picture.png"}]`}, "channel_id": {"C1"}, "thread_ts": {"1700000000.000001"}, "initial_comment": {"caption"}}
	for _, change := range []struct{ key, value string }{{"files", `[{"id":"F2","title":"picture.png"}]`}, {"channel_id", "C2"}, {"thread_ts", "wrong"}, {"initial_comment", "wrong"}} {
		form := url.Values{}
		for k, v := range base {
			form[k] = append([]string(nil), v...)
		}
		form.Set(change.key, change.value)
		call("files.completeUploadExternal", form)
	}
	if len(f.issues) != 6 || len(f.accepted) != 0 {
		t.Fatalf("fixture failed to reject bad requests: %v", f.issues)
	}
}

func TestSlackUploadLedgerIsolationAndPermissions(t *testing.T) {
	dir := uploadLedgerDir(t)
	ledger := &slackUploadLedger{dir: dir}
	fp := strings.Repeat("a", 64)
	a, _, err := ledger.lock("team", "a", fp)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := ledger.lock("team", "b", fp)
	if err != nil {
		a.close()
		t.Fatal(err)
	}
	staleA := filepath.Join(dir, ".upload-"+filepath.Base(a.path)+"-stale")
	activeB := filepath.Join(dir, ".upload-"+filepath.Base(b.path)+"-active")
	if err := os.WriteFile(staleA, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(activeB, []byte("active"), 0600); err != nil {
		t.Fatal(err)
	}
	a.close()
	a, _, err = ledger.lock("team", "a", fp)
	if err != nil {
		b.close()
		t.Fatal(err)
	}
	if _, err := os.Stat(staleA); !os.IsNotExist(err) {
		t.Error("stale operation temp not removed")
	}
	if _, err := os.Stat(activeB); err != nil {
		t.Error("active operation temp removed")
	}
	info, err := os.Stat(a.path + ".json")
	if err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("record permissions: %v %v", info, err)
	}
	a.close()
	b.close()
	if err := os.WriteFile(ledger.path("team", "a")+".json", []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if lock, _, err := ledger.lock("team", "a", fp); err == nil {
		lock.close()
		t.Fatal("corrupt record accepted")
	}
	badDir := filepath.Join(t.TempDir(), "insecure")
	if err := os.Mkdir(badDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(badDir, 0755); err != nil {
		t.Fatal(err)
	}
	if lock, _, err := (&slackUploadLedger{dir: badDir}).lock("team", "a", fp); err == nil {
		lock.close()
		t.Fatal("insecure directory accepted")
	}
}

func TestSlackUploadLedgerQuotaFailsClosed(t *testing.T) {
	dir := uploadLedgerDir(t)
	for i := 0; i < slackUploadLedgerMax; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%064x.json", i)), []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ledger := &slackUploadLedger{dir: dir}
	if lock, _, err := ledger.lock("team", "new", strings.Repeat("a", 64)); err == nil {
		lock.close()
		t.Fatal("full ledger accepted new operation")
	}
}

func TestSlackUploadLedgerReclaimsOwnReservationAtCapacity(t *testing.T) {
	dir := uploadLedgerDir(t)
	ledger := &slackUploadLedger{dir: dir}
	for i := 0; i < slackUploadLedgerMax-1; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%064x.json", i)), []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	path := ledger.path("team", "target")
	temp := filepath.Join(dir, ".upload-"+filepath.Base(path)+"-crashed")
	if err := os.WriteFile(temp, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	lock, record, err := ledger.lock("team", "target", strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	if record.Stage != "starting" {
		t.Fatalf("unexpected stage %q", record.Stage)
	}
	lock.close()
	if _, err := os.Stat(temp); !os.IsNotExist(err) {
		t.Fatal("abandoned reservation remains")
	}
	if _, err := os.Stat(path + ".json"); err != nil {
		t.Fatal("reservation not persisted")
	}
	if lock, _, err := ledger.lock("team", "unrelated", strings.Repeat("b", 64)); err == nil {
		lock.close()
		t.Fatal("unrelated operation exceeded capacity")
	}
}

func TestSlackUploadOldExhaustedRecordReconciles(t *testing.T) {
	f := &uploadFixture{calls: map[string]int{}, shared: true, accepted: map[string]bool{"F123": true}}
	dir := uploadLedgerDir(t)
	h := uploadHub(t, f, dir)
	input := slackUploadInput{Chat: slackChat, Text: "caption", ReplyTo: "1700000000.000001", ClientID: "stable-id", Filename: "picture.png", Bytes: []byte("image-bytes"), PTT: "false"}
	record := slackUploadRecord{Version: 1, Fingerprint: slackUploadFingerprint(input), Stage: "completing", FileID: "F123", Checks: 3}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	path := h.uploadLedger.path("TTESTA", "stable-id") + ".json"
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	w := uploadRequest(t, h, "image-bytes")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"msg_id":"1700000001.000002"`) {
		t.Fatalf("old record not reconciled: %d %s", w.Code, w.Body.String())
	}
	data, err = os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &record) != nil || record.Stage != "sent" || record.Checks < 1 || record.Checks > 3 {
		t.Fatalf("old-reader incompatible record: %s, %v", data, err)
	}
	if f.calls["files.completeUploadExternal"] != 0 || f.calls["files.info"] != 1 {
		t.Fatal("reconciliation repeated completion")
	}
}

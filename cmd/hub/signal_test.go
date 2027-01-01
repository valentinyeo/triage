package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/boombuler/barcode"
	"github.com/boombuler/barcode/qr"
)

const signalFixtureAccount = "fake-account"
const signalFixtureSelf = "fake-self-aci"
const signalFixturePeer = "fake-peer-aci"
const signalFixtureChat = "signal:" + signalFixturePeer
const signalFixtureURI = "sgnl://linkdevice?uuid=fake-link&pub_key=fake-key"
const signalFixtureTS int64 = 1700000000123

type signalFixture struct {
	mu       sync.Mutex
	linked   bool
	down     bool
	failure  string
	calls    map[string][]map[string]any
	frames   chan string
	sessions chan struct{}
	finish   chan struct{}
	finished chan struct{}
	sends    int64
	url      string
}

func newSignalFixtureHub(t *testing.T) (*hub, *signalFixture) {
	t.Helper()
	f := &signalFixture{linked: true, calls: map[string][]map[string]any{}, frames: make(chan string, 16), sessions: make(chan struct{}, 16), finish: make(chan struct{}, 16), finished: make(chan struct{}, 16)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events" {
			if r.Method != http.MethodGet || r.URL.Query().Get("account") != signalFixtureAccount {
				t.Error("Signal SSE request mismatch")
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select {
			case f.sessions <- struct{}{}:
			case <-r.Context().Done():
				return
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case frame := <-f.frames:
					if frame == "disconnect" {
						return
					}
					fmt.Fprintf(w, "event: receive\ndata: %s\n\n", frame)
					w.(http.Flusher).Flush()
				}
			}
		}
		if r.URL.Path != "/api/v1/rpc" || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Error("Signal RPC request mismatch")
			w.WriteHeader(400)
			return
		}
		var call struct {
			Version string         `json:"jsonrpc"`
			ID      int64          `json:"id"`
			Method  string         `json:"method"`
			Params  map[string]any `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&call) != nil || call.Version != "2.0" || call.ID <= 0 {
			t.Error("invalid Signal RPC envelope")
			return
		}
		f.mu.Lock()
		f.calls[call.Method] = append(f.calls[call.Method], call.Params)
		linked, down, failure := f.linked, f.down, f.failure
		f.mu.Unlock()
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if call.Method != "listAccounts" && call.Method != "startLink" && call.Method != "finishLink" && call.Params["account"] != signalFixtureAccount {
			t.Error("missing multi-account RPC parameter")
		}
		var result any
		switch call.Method {
		case "listAccounts":
			result = []any{}
			if linked {
				result = []any{map[string]any{"number": signalFixtureAccount}}
			}
		case "getUserStatus":
			result = []any{map[string]any{"uuid": signalFixtureSelf}}
		case "listContacts":
			result = []any{map[string]any{"uuid": signalFixturePeer, "name": "Fixture contact"}}
		case "listGroups":
			result = []any{map[string]any{"id": "+/8=", "name": "Fixture group", "members": []any{map[string]any{"uuid": "member-a"}, map[string]any{"uuid": "member-b"}, map[string]any{"uuid": signalFixturePeer}}}}
		case "startLink":
			result = map[string]any{"deviceLinkUri": signalFixtureURI}
		case "finishLink":
			if call.Params["deviceLinkUri"] != signalFixtureURI || call.Params["deviceName"] != "Wazig hub" {
				t.Error("finishLink parameters mismatch")
			}
			select {
			case <-r.Context().Done():
				return
			case <-f.finish:
			}
			f.mu.Lock()
			f.linked = true
			f.mu.Unlock()
			result = map[string]any{"deviceLinkUri": signalFixtureURI}
			defer func() { f.finished <- struct{}{} }()
		case "send", "sendReaction", "sendReceipt":
			if failure != "" {
				entry := map[string]any{"type": "RATE_LIMIT_FAILURE", "retryAfterSeconds": 17}
				if failure == "captcha" {
					entry["token"] = "fake-challenge-private"
				}
				response := map[string]any{"timestamp": signalFixtureTS, "results": []any{entry}}
				if failure == "result-rate" || failure == "result-captcha" {
					if failure == "result-captcha" {
						entry["token"] = "fake-challenge-private"
					}
					json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": response})
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "error": map[string]any{"code": -5, "message": "fixture failure", "data": map[string]any{"response": response}}})
				return
			}
			f.mu.Lock()
			f.sends++
			ts := signalFixtureTS + f.sends
			f.mu.Unlock()
			result = map[string]any{"timestamp": ts, "results": []any{map[string]any{"type": "SUCCESS"}}}
		default:
			t.Error("unexpected Signal RPC method")
			w.WriteHeader(400)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
	}))
	f.url = srv.URL
	t.Cleanup(srv.Close)
	h := newHub(testKey)
	var err error
	h.signal, err = newSignalProvider(srv.URL, filepath.Join(t.TempDir(), "signal.sqlite"), h.events)
	if err != nil {
		t.Fatal("Signal provider initialization failed")
	}
	h.signal.attachments = t.TempDir()
	h.signal.reconnect = time.Millisecond
	t.Cleanup(h.signal.close)
	return h, f
}

func (f *signalFixture) last(t *testing.T, method string) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls[method]
	if len(calls) == 0 {
		t.Fatalf("Signal %s not called", method)
	}
	return calls[len(calls)-1]
}

func (f *signalFixture) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls[method])
}

func startSignalReceiver(t *testing.T, h *hub, f *signalFixture) <-chan sseEvent {
	t.Helper()
	ch, _ := h.events.join(strconv.FormatInt(h.events.nextID, 10))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.signal.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Signal receiver failed to stop")
		}
		h.events.leave(ch)
	})
	select {
	case <-f.sessions:
	case <-time.After(5 * time.Second):
		t.Fatal("Signal SSE subscription missing")
	}
	return ch
}

func waitSignalEvent(t *testing.T, ch <-chan sseEvent, chat, kind string) sseEvent {
	t.Helper()
	select {
	case e := <-ch:
		if e.Chat != chat || e.Kind != kind || e.ID == 0 || e.TS == "" {
			t.Fatal("Signal merged event mismatch")
		}
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("Signal merged event missing")
	}
	return sseEvent{}
}

func signalFixtureFrame(author string, ts int64, data map[string]any) string {
	data["timestamp"] = ts
	raw, _ := json.Marshal(map[string]any{"account": signalFixtureAccount, "envelope": map[string]any{"sourceUuid": author, "sourceName": "Fixture sender", "timestamp": ts, "dataMessage": data}})
	return string(raw)
}

func receiveSignalFixture(t *testing.T, h *hub, f *signalFixture, ch <-chan sseEvent, ts int64, data map[string]any, chat, kind string) {
	t.Helper()
	f.frames <- signalFixtureFrame(signalFixturePeer, ts, data)
	waitSignalEvent(t, ch, chat, kind)
}

func signalHistory(t *testing.T, h *hub, chat string) []map[string]any {
	t.Helper()
	return decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(chat), ""))
}

func TestSignalChats(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	ch := startSignalReceiver(t, h, f)
	receiveSignalFixture(t, h, f, ch, signalFixtureTS, map[string]any{"message": "fixture incoming"}, signalFixtureChat, "msg")
	rows := decodeRows(t, request(h, "GET", "chats", ""))
	if len(rows) != 1 {
		t.Fatal("Signal chat missing")
	}
	row := rows[0]
	if row["provider"] != "signal" || row["jid"] != signalFixtureChat || row["name"] != "Fixture contact" || row["kind"] != "direct" || row["unread_count"] != float64(1) || row["unread"] != true || row["archived"] != false || row["last_message_ts"] != signalTime(signalFixtureTS) {
		t.Fatal("Signal chat contract mismatch")
	}
	for _, q := range []string{"archived=true", "unread=false"} {
		if len(decodeRows(t, request(h, "GET", "chats?"+q, ""))) != 0 {
			t.Fatal("Signal chat filter ignored")
		}
	}
	if f.count("listContacts") == 0 || f.count("listGroups") == 0 {
		t.Fatal("Signal metadata not fetched")
	}
}

func TestSignalHistoryPersistsAfterReceive(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	ch := startSignalReceiver(t, h, f)
	for i := range 3 {
		receiveSignalFixture(t, h, f, ch, signalFixtureTS+int64(i), map[string]any{"message": fmt.Sprintf("fixture message %d", i), "quote": map[string]any{"authorUuid": signalFixturePeer, "id": signalFixtureTS - 1}}, signalFixtureChat, "msg")
	}
	rows := signalHistory(t, h, signalFixtureChat)
	if len(rows) != 3 || rows[0]["Text"] != "fixture message 2" || rows[0]["DisplayText"] != "fixture message 2" || rows[0]["MsgID"] != signalMessageID(signalFixturePeer, signalFixtureTS+2) || rows[0]["SenderJID"] != signalFixturePeer || rows[0]["FromMe"] != false || rows[0]["quoted_msg_id"] != signalMessageID(signalFixturePeer, signalFixtureTS-1) {
		t.Fatal("Signal received history mismatch")
	}
	limited := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(signalFixtureChat)+"&limit=1&before="+url.QueryEscape(signalMessageID(signalFixturePeer, signalFixtureTS+2)), ""))
	if len(limited) != 1 || limited[0]["MsgID"] != signalMessageID(signalFixturePeer, signalFixtureTS+1) {
		t.Fatal("Signal history cursor or limit ignored")
	}
	var dbPath string
	if h.signal.store.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&dbPath) != nil {
		t.Fatal("Signal DB path unavailable")
	}
	reopened, err := openSignalStore(dbPath)
	if err != nil {
		t.Fatal("Signal database reopen failed")
	}
	defer reopened.db.Close()
	persisted, err := reopened.messages(signalFixtureChat, "", 80)
	if err != nil || len(persisted) != 3 || persisted[0]["MsgID"] != rows[0]["MsgID"] {
		t.Fatal("Signal history not durable")
	}
	info, err := os.Stat(dbPath)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("Signal history permissions unsafe")
	}
	synced, _ := json.Marshal(map[string]any{"account": signalFixtureAccount, "envelope": map[string]any{"sourceUuid": signalFixtureSelf, "syncMessage": map[string]any{"sentMessage": map[string]any{"destinationUuid": signalFixturePeer, "timestamp": signalFixtureTS + 10, "message": "fixture primary-device send"}}}})
	f.frames <- string(synced)
	waitSignalEvent(t, ch, signalFixtureChat, "msg")
	if history := signalHistory(t, h, signalFixtureChat); len(history) != 4 || history[0]["FromMe"] != true || history[0]["MsgID"] != signalMessageID(signalFixtureSelf, signalFixtureTS+10) {
		t.Fatal("Signal primary-device sent history missing")
	}
	f.frames <- signalFixtureFrame(signalFixturePeer, signalFixtureTS, map[string]any{"message": "fixture message 0"})
	f.frames <- "disconnect"
	waitSignalEvent(t, ch, "", "reset")
	if len(signalHistory(t, h, signalFixtureChat)) != 4 {
		t.Fatal("Signal duplicate receive inserted twice")
	}
}

func TestSignalSendText(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	w := request(h, "POST", "send", `{"chat":"signal:fake-peer-aci","text":"fixture outgoing","reply_to":"fake-peer-aci:1700000000000","client_id":"fake-send"}`)
	if w.Code != http.StatusOK {
		t.Fatal("Signal text send failed")
	}
	var result sendReply
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ClientID != "fake-send" || result.Status != "sent" || result.MsgID != signalMessageID(signalFixtureSelf, signalFixtureTS+1) || result.TS != signalTime(signalFixtureTS+1) {
		t.Fatal("Signal send response mismatch")
	}
	call := f.last(t, "send")
	if call["message"] != "fixture outgoing" || !reflect.DeepEqual(call["recipient"], []any{signalFixturePeer}) || call["quoteAuthor"] != signalFixturePeer || call["quoteTimestamp"] != float64(1700000000000) {
		t.Fatal("Signal text RPC mismatch")
	}
	rows := signalHistory(t, h, signalFixtureChat)
	if len(rows) != 1 || rows[0]["FromMe"] != true || rows[0]["Text"] != "fixture outgoing" {
		t.Fatal("Signal outgoing history missing")
	}
}

func TestSignalSendFile(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	form.WriteField("chat", signalFixtureChat)
	form.WriteField("text", "fixture caption")
	form.WriteField("client_id", "fake-upload")
	part, err := form.CreateFormFile("file", "fixture.txt")
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(part, "fixture file bytes")
	form.Close()
	r := httptest.NewRequest("POST", "/v1/wazig/send", &body)
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("Content-Type", form.FormDataContentType())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatal("Signal multipart send failed")
	}
	call := f.last(t, "send")
	attachments, ok := call["attachments"].([]any)
	if !ok || len(attachments) != 1 || call["message"] != "fixture caption" {
		t.Fatal("Signal file RPC missing attachment")
	}
	attachment, ok := attachments[0].(string)
	if !ok || !strings.HasPrefix(attachment, "data:application/octet-stream;filename=fixture.txt;base64,") {
		t.Fatal("Signal data URI metadata mismatch")
	}
	_, encoded, _ := strings.Cut(attachment, ",")
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || string(data) != "fixture file bytes" {
		t.Fatal("Signal attachment bytes corrupted")
	}
	var result sendReply
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ClientID != "fake-upload" || result.Status != "sent" {
		t.Fatal("Signal file send response mismatch")
	}
	media := request(h, "GET", "media/"+signalFixtureChat+"/"+result.MsgID, "")
	if media.Code != 200 || media.Body.String() != "fixture file bytes" {
		t.Fatal("Signal outgoing file history unavailable")
	}
}

func TestSignalReact(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	w := request(h, "POST", "react", `{"chat":"signal:fake-peer-aci","msg":"fake-peer-aci:1700000000123","emoji":"👍","client_id":"fake-react"}`)
	if w.Code != http.StatusOK {
		t.Fatal("Signal reaction failed")
	}
	call := f.last(t, "sendReaction")
	if call["targetAuthor"] != signalFixturePeer || call["targetTimestamp"] != float64(signalFixtureTS) || call["emoji"] != "👍" {
		t.Fatal("Signal reaction RPC mismatch")
	}
	rows := signalHistory(t, h, signalFixtureChat)
	if len(rows) != 1 || rows[0]["ReactionToID"] != signalMessageID(signalFixturePeer, signalFixtureTS) || rows[0]["ReactionEmoji"] != "👍" {
		t.Fatal("Signal reaction history missing")
	}
}

func TestSignalMarkRead(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	ch := startSignalReceiver(t, h, f)
	for i := range 2 {
		receiveSignalFixture(t, h, f, ch, signalFixtureTS+int64(i), map[string]any{"message": "fixture unread"}, signalFixtureChat, "msg")
	}
	body := fmt.Sprintf(`{"chat":%q,"message_id":%q}`, signalFixtureChat, signalMessageID(signalFixturePeer, signalFixtureTS+1))
	if request(h, "POST", "mark-read", body).Code != http.StatusOK {
		t.Fatal("Signal mark-read failed")
	}
	waitSignalEvent(t, ch, signalFixtureChat, "read")
	call := f.last(t, "sendReceipt")
	if call["type"] != "read" || call["recipient"] != signalFixturePeer || !reflect.DeepEqual(call["targetTimestamp"], []any{float64(signalFixtureTS), float64(signalFixtureTS + 1)}) {
		t.Fatal("Signal read receipt RPC mismatch")
	}
	rows := decodeRows(t, request(h, "GET", "chats", ""))
	if len(rows) != 1 || rows[0]["unread_count"] != float64(0) || rows[0]["unread"] != false {
		t.Fatal("Signal unread state not cleared")
	}
	if request(h, "POST", "mark-read", body).Code != http.StatusOK || f.count("sendReceipt") != 1 {
		t.Fatal("Signal marked-read messages resent receipts")
	}
}

func TestSignalRateLimit(t *testing.T) {
	for _, failure := range []string{"rate", "result-rate"} {
		t.Run(failure, func(t *testing.T) {
			h, f := newSignalFixtureHub(t)
			f.mu.Lock()
			f.failure = failure
			f.mu.Unlock()
			w := request(h, "POST", "send", `{"chat":"signal:fake-peer-aci","text":"fixture limited","client_id":"fake-rate"}`)
			if w.Code != 429 || w.Body.String() != "{\"error\":\"signal rate limited\",\"retry_after\":17}\n" || w.Header().Get("Retry-After") != "17" || f.count("send") != 1 {
				t.Fatal("Signal rate limit not surfaced exactly once")
			}
			if len(signalHistory(t, h, signalFixtureChat)) != 0 {
				t.Fatal("rate-limited send stored as sent")
			}
		})
	}
}

func TestSignalCaptcha(t *testing.T) {
	for _, failure := range []string{"captcha", "result-captcha"} {
		t.Run(failure, func(t *testing.T) {
			h, f := newSignalFixtureHub(t)
			f.mu.Lock()
			f.failure = failure
			f.mu.Unlock()
			w := request(h, "POST", "send", `{"chat":"signal:fake-peer-aci","text":"fixture challenged","client_id":"fake-captcha"}`)
			if w.Code != 403 || w.Body.String() != "{\"error\":\"signal captcha required\"}\n" || strings.Contains(w.Body.String(), "fake-challenge") || f.count("send") != 1 {
				t.Fatal("Signal captcha not safely surfaced exactly once")
			}
			if len(signalHistory(t, h, signalFixtureChat)) != 0 {
				t.Fatal("challenged send stored as sent")
			}
		})
	}
}

func TestSignalDisabledUnchanged(t *testing.T) {
	h := newHub(testKey)
	if h.signal != nil {
		t.Fatal("Signal enabled by default")
	}
	for _, tc := range []struct {
		method, path, body, want string
		status                   int
	}{
		{"GET", "chats", "", "[]\n", 200},
		{"GET", "messages?chat=signal:fake-peer-aci", "", "{\"error\":\"WhatsApp disabled\"}\n", 404},
		{"GET", "signal/link", "", "{\"error\":\"WhatsApp disabled\"}\n", 404},
		{"GET", "signal/link.png", "", "{\"error\":\"WhatsApp disabled\"}\n", 404},
	} {
		w := request(h, tc.method, tc.path, tc.body)
		if w.Code != tc.status || w.Body.String() != tc.want {
			t.Fatal("Signal disabled changed existing response")
		}
	}
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "fixture unchanged pass-through") })
	if w := request(h, "GET", "signal/link", ""); w.Code != 200 || w.Body.String() != "fixture unchanged pass-through" {
		t.Fatal("Signal disabled intercepted WhatsApp pass-through")
	}
}

func TestSignalLinkUnlinkedPNG(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	f.mu.Lock()
	f.linked = false
	f.mu.Unlock()
	w := request(h, "GET", "signal/link", "")
	var status map[string]string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &status) != nil || status["status"] != "unlinked" || status["uri"] != signalFixtureURI {
		t.Fatal("Signal link URI missing")
	}
	w = request(h, "GET", "signal/link.png", "")
	img, err := png.Decode(bytes.NewReader(w.Body.Bytes()))
	expected, qrErr := qr.Encode(signalFixtureURI, qr.M, qr.Auto)
	if qrErr != nil {
		t.Fatal(qrErr)
	}
	side := expected.Bounds().Dx() * 6
	expected, qrErr = barcode.Scale(expected, side, side)
	if qrErr != nil {
		t.Fatal(qrErr)
	}
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || w.Header().Get("Cache-Control") != "no-store" || err != nil || img.Bounds().Dx() != side+48 || img.Bounds().Dy() != side+48 {
		t.Fatal("Signal link QR PNG invalid")
	}
	for y := range side {
		for x := range side {
			r, g, b, _ := img.At(x+24, y+24).RGBA()
			er, eg, eb, _ := expected.At(x, y).RGBA()
			if r != er || g != eg || b != eb {
				t.Fatal("Signal QR does not encode pending URI")
			}
		}
	}
	var black, white bool
	for y := range img.Bounds().Dy() {
		for x := range img.Bounds().Dx() {
			r, g, b, _ := img.At(x, y).RGBA()
			black = black || r == 0 && g == 0 && b == 0
			white = white || r == 65535 && g == 65535 && b == 65535
		}
	}
	if !black || !white || f.count("startLink") != 1 {
		t.Fatal("Signal QR blank or pending link not reused")
	}
	f.finish <- struct{}{}
	select {
	case <-f.finished:
	case <-time.After(5 * time.Second):
		t.Fatal("Signal finishLink not called in background")
	}
	if f.count("finishLink") != 1 {
		t.Fatal("Signal pending finishLink duplicated")
	}
}

func TestSignalLinkLinkedPNG404(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	if w := request(h, "GET", "signal/link", ""); w.Code != 200 || w.Body.String() != "{\"status\":\"linked\"}\n" {
		t.Fatal("Signal linked status mismatch")
	}
	if w := request(h, "GET", "signal/link.png", ""); w.Code != 404 || w.Header().Get("Content-Type") == "image/png" {
		t.Fatal("Signal linked QR not hidden")
	}
	if f.count("startLink") != 0 || f.count("finishLink") != 0 {
		t.Fatal("Signal linked account provisioned again")
	}
}

func TestSignalGroupAndNoteToSelf(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	ch := startSignalReceiver(t, h, f)
	group := "signal:group:-_8"
	receiveSignalFixture(t, h, f, ch, signalFixtureTS, map[string]any{"message": "fixture group message", "groupInfo": map[string]any{"groupId": "+/8="}}, group, "msg")
	rows := decodeRows(t, request(h, "GET", "chats", ""))
	if len(rows) != 1 || rows[0]["jid"] != group || rows[0]["name"] != "Fixture group" || rows[0]["kind"] != "group" || strings.Contains(group, "/") {
		t.Fatal("Signal group chat encoding mismatch")
	}
	if request(h, "POST", "send", fmt.Sprintf(`{"chat":%q,"text":"fixture group send","client_id":"fake-group"}`, group)).Code != 200 || f.last(t, "send")["groupId"] != "+/8=" {
		t.Fatal("Signal group target not decoded")
	}
	if request(h, "POST", "send", `{"chat":"signal:fake-self-aci","text":"fixture self send","client_id":"fake-self"}`).Code != 200 || f.last(t, "send")["noteToSelf"] != true {
		t.Fatal("Signal Note to Self target mismatch")
	}
}

func TestSignalMedia(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	ch := startSignalReceiver(t, h, f)
	if os.WriteFile(filepath.Join(h.signal.attachments, "fake-attachment.txt"), []byte("fixture attachment bytes"), 0600) != nil {
		t.Fatal("fixture attachment creation failed")
	}
	receiveSignalFixture(t, h, f, ch, signalFixtureTS, map[string]any{"attachments": []any{map[string]any{"id": "fake-attachment.txt", "filename": "fixture.txt", "contentType": "text/plain", "size": 24}}}, signalFixtureChat, "msg")
	path := "media/" + signalFixtureChat + "/" + signalMessageID(signalFixturePeer, signalFixtureTS)
	w := request(h, "GET", path, "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/plain" || w.Body.String() != "fixture attachment bytes" {
		t.Fatal("Signal media bytes or content type mismatch")
	}
	rows := signalHistory(t, h, signalFixtureChat)
	if len(rows) != 1 || rows[0]["MimeType"] != "text/plain" || rows[0]["Filename"] != "fixture.txt" || strings.Contains(w.Body.String(), h.signal.attachments) {
		t.Fatal("Signal media history metadata missing")
	}
	if err := os.Remove(filepath.Join(h.signal.attachments, "fake-attachment.txt")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "private.txt")
	os.WriteFile(outside, []byte("fixture private bytes"), 0600)
	os.Symlink(outside, filepath.Join(h.signal.attachments, "fake-attachment.txt"))
	if request(h, "GET", path, "").Code != 404 {
		t.Fatal("Signal media escaped attachments directory")
	}
}

func TestSignalReceiveReactionAndReadSync(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	ch := startSignalReceiver(t, h, f)
	receiveSignalFixture(t, h, f, ch, signalFixtureTS, map[string]any{"message": "fixture original"}, signalFixtureChat, "msg")
	receiveSignalFixture(t, h, f, ch, signalFixtureTS+1, map[string]any{"reaction": map[string]any{"emoji": "👍", "targetAuthorUuid": signalFixturePeer, "targetSentTimestamp": signalFixtureTS}}, signalFixtureChat, "reaction")
	rows := signalHistory(t, h, signalFixtureChat)
	if len(rows) != 2 || rows[0]["ReactionToID"] != signalMessageID(signalFixturePeer, signalFixtureTS) || rows[0]["ReactionEmoji"] != "👍" {
		t.Fatal("Signal incoming reaction not stored")
	}
	receiveSignalFixture(t, h, f, ch, signalFixtureTS+2, map[string]any{"reaction": map[string]any{"emoji": "❤️", "targetAuthorUuid": signalFixturePeer, "targetSentTimestamp": signalFixtureTS}}, signalFixtureChat, "reaction")
	if history := signalHistory(t, h, signalFixtureChat); len(history) != 2 || history[0]["ReactionEmoji"] != "❤️" {
		t.Fatal("Signal replacement reaction not authoritative")
	}
	receiveSignalFixture(t, h, f, ch, signalFixtureTS+3, map[string]any{"reaction": map[string]any{"emoji": "❤️", "targetAuthorUuid": signalFixturePeer, "targetSentTimestamp": signalFixtureTS, "isRemove": true}}, signalFixtureChat, "reaction")
	if len(signalHistory(t, h, signalFixtureChat)) != 1 {
		t.Fatal("Signal removed reaction remains stored")
	}
	frame, _ := json.Marshal(map[string]any{"account": signalFixtureAccount, "envelope": map[string]any{"syncMessage": map[string]any{"readMessages": []any{map[string]any{"senderUuid": signalFixturePeer, "timestamp": signalFixtureTS}}}}})
	f.frames <- string(frame)
	waitSignalEvent(t, ch, signalFixtureChat, "read")
	rows = decodeRows(t, request(h, "GET", "chats", ""))
	if len(rows) != 1 || rows[0]["unread_count"] != float64(0) {
		t.Fatal("Signal synced read state not persisted")
	}
}

func TestSignalSSEReconnectAndMergedStream(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	ch := startSignalReceiver(t, h, f)
	f.frames <- "disconnect"
	waitSignalEvent(t, ch, "", "reset")
	select {
	case <-f.sessions:
	case <-time.After(5 * time.Second):
		t.Fatal("Signal SSE did not reconnect")
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/wazig/events", nil)
	r.Header.Set("Authorization", "Bearer "+testKey)
	h.events.mu.Lock()
	lastID := h.events.nextID
	h.events.mu.Unlock()
	r.Header.Set("Last-Event-ID", strconv.FormatInt(lastID, 10))
	resp, err := srv.Client().Do(r)
	if err != nil {
		t.Fatal("merged SSE unavailable")
	}
	defer resp.Body.Close()
	f.frames <- signalFixtureFrame(signalFixturePeer, signalFixtureTS, map[string]any{"message": "fixture after reconnect"})
	waitSignalEvent(t, ch, signalFixtureChat, "msg")
	done := make(chan bool, 1)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		id := ""
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "id: ") {
				id = strings.TrimPrefix(line, "id: ")
			}
			if strings.HasPrefix(line, "data: ") {
				var e sseEvent
				ok := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &e) == nil && e.Chat == signalFixtureChat && e.Kind == "msg" && strconv.FormatInt(e.ID, 10) == id
				done <- ok
				return
			}
		}
		done <- false
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("Signal wire SSE shape mismatch")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Signal event absent from merged wire SSE")
	}
}

func TestSignalUnavailableDoesNotBreakChats(t *testing.T) {
	for _, state := range []string{"unlinked", "down"} {
		t.Run(state, func(t *testing.T) {
			h, f := newSignalFixtureHub(t)
			if state == "unlinked" {
				f.mu.Lock()
				f.linked = false
				f.mu.Unlock()
			} else {
				f.mu.Lock()
				f.down = true
				f.mu.Unlock()
			}
			attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, `[{"jid":"fixture:wa-chat","last_message_ts":"2000-01-01T00:00:00Z"}]`)
			})
			rows := decodeRows(t, request(h, "GET", "chats", ""))
			if len(rows) != 1 || rows[0]["provider"] != "whatsapp" {
				t.Fatal("unavailable Signal broke other provider chats")
			}
		})
	}
}

func TestSignalUnsupportedAndNoSensitiveLogs(t *testing.T) {
	for _, raw := range []string{"http://example.invalid:8820", "http://0.0.0.0:8820", "https://127.0.0.1:8820", "http://127.0.0.1:8820/private"} {
		if provider, err := newSignalProvider(raw, filepath.Join(t.TempDir(), "unused.sqlite"), newEventHub()); err == nil {
			provider.close()
			t.Fatal("non-loopback or non-origin Signal URL accepted")
		}
	}
	h, f := newSignalFixtureHub(t)
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	if request(h, "POST", "archive", `{"chat":"signal:fake-peer-aci"}`).Code != 502 {
		t.Fatal("Signal archive not unsupported")
	}
	if request(h, "POST", "send", `{"chat":"signal:fake-peer-aci","text":"fixture-sensitive-text","client_id":"fake-sensitive-client"}`).Code != 200 {
		t.Fatal("Signal log fixture send failed")
	}
	f.mu.Lock()
	f.failure = "captcha"
	f.mu.Unlock()
	request(h, "POST", "send", `{"chat":"signal:fake-peer-aci","text":"fixture-sensitive-text","client_id":"fake-sensitive-client"}`)
	request(h, "GET", "media/signal:fake-peer-aci/fake-sensitive-id", "")
	for _, private := range []string{signalFixturePeer, signalFixtureAccount, signalFixtureSelf, "fixture-sensitive-text", "fake-sensitive-client", "fake-sensitive-id", "fake-challenge-private"} {
		if strings.Contains(output.String(), private) {
			t.Fatal("Signal private data logged")
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		if !strings.Contains(line, "req method=") || !strings.Contains(line, " path=") || !strings.Contains(line, " status=") || !strings.Contains(line, " rows=") || !strings.Contains(line, " ms=") {
			t.Fatal("Signal log format mismatch")
		}
	}
}

func putSignalUnread(t *testing.T, h *hub, chat, author string, timestamps ...int64) {
	t.Helper()
	for _, ts := range timestamps {
		if err := h.signal.store.put(signalMessage{Chat: chat, ID: signalMessageID(author, ts), Author: author, TS: ts, Text: "fixture unread", Unread: true}); err != nil {
			t.Fatal(err)
		}
	}
}

func wantSignalUnread(t *testing.T, store *signalStore, chat string, want ...int64) {
	t.Helper()
	messages, err := store.unread(chat, "")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]int64, 0, len(messages))
	for _, m := range messages {
		got = append(got, m.TS)
	}
	if len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
		t.Fatalf("Signal unread timestamps = %v, want %v", got, want)
	}
}

func receiveSignalSync(t *testing.T, h *hub, sync map[string]any) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"account": signalFixtureAccount, "envelope": map[string]any{"sourceUuid": signalFixtureSelf, "syncMessage": sync}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.signal.receive(signalFixtureAccount, signalFixtureSelf, raw); err != nil {
		t.Fatal(err)
	}
}

func TestSignalOutgoingClearsUnread(t *testing.T) {
	for _, tc := range []struct{ name, path, body string }{
		{"send", "send", `{"chat":"signal:fake-peer-aci","text":"fixture reply","client_id":"fake-clear-send"}`},
		{"react", "react", `{"chat":"signal:fake-peer-aci","msg":"fake-peer-aci:1700000000123","emoji":"👍","client_id":"fake-clear-react"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newSignalFixtureHub(t)
			other := "signal:fake-other-aci"
			putSignalUnread(t, h, signalFixtureChat, signalFixturePeer, signalFixtureTS, signalFixtureTS+1, signalFixtureTS+100)
			putSignalUnread(t, h, other, "fake-other-aci", signalFixtureTS)
			if w := request(h, "POST", tc.path, tc.body); w.Code != http.StatusOK {
				t.Fatalf("Signal %s status = %d", tc.path, w.Code)
			}
			wantSignalUnread(t, h.signal.store, signalFixtureChat, signalFixtureTS+100)
			wantSignalUnread(t, h.signal.store, other, signalFixtureTS)
		})
	}
}

func TestSignalSyncedSentClearsUnread(t *testing.T) {
	reaction := func(remove bool) map[string]any {
		return map[string]any{"reaction": map[string]any{"emoji": "👍", "targetAuthorUuid": signalFixturePeer, "targetSentTimestamp": signalFixtureTS, "isRemove": remove}}
	}
	for _, tc := range []struct {
		name string
		sent map[string]any
	}{
		{"text", map[string]any{"message": "fixture phone reply"}},
		{"reaction", reaction(false)},
		{"reaction removal", reaction(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newSignalFixtureHub(t)
			putSignalUnread(t, h, signalFixtureChat, signalFixturePeer, signalFixtureTS, signalFixtureTS+10, signalFixtureTS+100)
			tc.sent["destinationUuid"] = signalFixturePeer
			tc.sent["timestamp"] = signalFixtureTS + 10
			receiveSignalSync(t, h, map[string]any{"sentMessage": tc.sent})
			wantSignalUnread(t, h.signal.store, signalFixtureChat, signalFixtureTS+100)
		})
	}
}

func TestSignalStoreBackfillsUnread(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signal.sqlite")
	store, err := openSignalStore(path)
	if err != nil {
		t.Fatal(err)
	}
	other := "signal:fake-other-aci"
	for _, m := range []signalMessage{
		{Chat: signalFixtureChat, ID: signalMessageID(signalFixturePeer, signalFixtureTS), Author: signalFixturePeer, TS: signalFixtureTS, Unread: true},
		{Chat: signalFixtureChat, ID: signalMessageID(signalFixtureSelf, signalFixtureTS+1), Author: signalFixtureSelf, TS: signalFixtureTS + 1, FromMe: true},
		{Chat: signalFixtureChat, ID: signalMessageID(signalFixturePeer, signalFixtureTS+2), Author: signalFixturePeer, TS: signalFixtureTS + 2, Unread: true},
		{Chat: other, ID: signalMessageID("fake-other-aci", signalFixtureTS), Author: "fake-other-aci", TS: signalFixtureTS, Unread: true},
	} {
		if err := store.put(m); err != nil {
			store.db.Close()
			t.Fatal(err)
		}
	}
	_, err = store.db.Exec("UPDATE signal_messages SET unread=1 WHERE from_me=0")
	store.db.Close()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		reopened, err := openSignalStore(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { reopened.db.Close() })
		wantSignalUnread(t, reopened, signalFixtureChat, signalFixtureTS+2)
		wantSignalUnread(t, reopened, other, signalFixtureTS)
		reopened.db.Close()
	}
}

func TestSignalReadSyncClearsUnread(t *testing.T) {
	for _, kind := range []string{"readMessages", "viewedMessages"} {
		for _, field := range []string{"senderUuid", "senderNumber", "sender"} {
			for _, offset := range []int64{0, 5} {
				t.Run(fmt.Sprintf("%s/%s/%d", kind, field, offset), func(t *testing.T) {
					h, _ := newSignalFixtureHub(t)
					putSignalUnread(t, h, signalFixtureChat, signalFixturePeer, signalFixtureTS, signalFixtureTS+100)
					item := map[string]any{"timestamp": signalFixtureTS + offset}
					if field != "senderUuid" {
						item["senderUuid"] = "fake-unknown-aci"
					}
					item[field] = signalFixturePeer
					receiveSignalSync(t, h, map[string]any{kind: []any{item}})
					wantSignalUnread(t, h.signal.store, signalFixtureChat, signalFixtureTS+100)
				})
			}
		}
	}
}

func TestSignalReadSyncPrefersExactGroup(t *testing.T) {
	h, _ := newSignalFixtureHub(t)
	group := "signal:group:-_8"
	putSignalUnread(t, h, signalFixtureChat, signalFixturePeer, signalFixtureTS)
	putSignalUnread(t, h, group, signalFixturePeer, signalFixtureTS+1)
	receiveSignalSync(t, h, map[string]any{"readMessages": []any{map[string]any{"senderUuid": signalFixturePeer, "timestamp": signalFixtureTS + 1}}})
	wantSignalUnread(t, h.signal.store, group)
	wantSignalUnread(t, h.signal.store, signalFixtureChat, signalFixtureTS)
}

func TestSignalMarkReadBoundaries(t *testing.T) {
	boundary := time.UnixMilli(signalFixtureTS + 5)
	for _, tc := range []struct {
		name, id string
		status   int
		want     []int64
	}{
		{"missing reaction", signalMessageID(signalFixturePeer, signalFixtureTS+5), http.StatusOK, []int64{signalFixtureTS + 100}},
		{"prefixed", "signal:" + signalMessageID(signalFixturePeer, signalFixtureTS), http.StatusOK, []int64{signalFixtureTS + 100}},
		{"utc time", boundary.UTC().Format(time.RFC3339Nano), http.StatusOK, []int64{signalFixtureTS + 100}},
		{"offset time", boundary.In(time.FixedZone("", 19800)).Format(time.RFC3339Nano), http.StatusOK, []int64{signalFixtureTS + 100}},
		{"empty", "", http.StatusOK, nil},
		{"garbage", "fake-garbage", http.StatusBadGateway, []int64{signalFixtureTS, signalFixtureTS + 100}},
		{"zero timestamp", signalFixturePeer + ":0", http.StatusBadGateway, []int64{signalFixtureTS, signalFixtureTS + 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newSignalFixtureHub(t)
			putSignalUnread(t, h, signalFixtureChat, signalFixturePeer, signalFixtureTS, signalFixtureTS+100)
			w := request(h, "POST", "mark-read", fmt.Sprintf(`{"chat":%q,"message_id":%q}`, signalFixtureChat, tc.id))
			if w.Code != tc.status {
				t.Fatalf("Signal mark-read status = %d, want %d", w.Code, tc.status)
			}
			wantSignalUnread(t, h.signal.store, signalFixtureChat, tc.want...)
		})
	}
}

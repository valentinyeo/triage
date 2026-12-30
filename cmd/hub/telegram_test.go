package main

import (
	"bufio"
	"bytes"
	"context"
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
	"unicode"
	"unicode/utf8"

	"github.com/boombuler/barcode"
	"github.com/boombuler/barcode/qr"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const telegramFixtureChat = "telegram:user:2"
const telegramFixtureSelf = "telegram:user:1"
const telegramFixtureURI = "tg://login?token=fixture-qr-token"
const telegramFixtureTS = "2024-01-01T00:00:00Z"

type telegramCall struct {
	Method string
	Chat   string
	Text   string
	ID     int
	Cursor telegramCursor
	Limit  int
	File   *telegramFile
}

type telegramFixture struct {
	mu        sync.Mutex
	link      telegramLink
	readState telegramReadState
	calls     []telegramCall
	failure   error
	frames    chan telegramEvent
	started   chan struct{}
	finished  chan struct{}
}

var _ telegramClient = (*telegramFixture)(nil)

func newTelegramFixtureHub(t *testing.T) (*hub, *telegramFixture) {
	t.Helper()
	f := &telegramFixture{link: telegramLink{Status: "linked"}, frames: make(chan telegramEvent, 16), started: make(chan struct{}), finished: make(chan struct{})}
	h := newHub(testKey)
	h.telegram = &telegramProvider{client: f, events: h.events}
	return h, f
}

func (f *telegramFixture) record(call telegramCall) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	return f.failure
}

func (f *telegramFixture) last(t *testing.T, method string) telegramCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].Method == method {
			return f.calls[i]
		}
	}
	t.Fatalf("Telegram %s not called", method)
	return telegramCall{}
}

func (f *telegramFixture) Run(ctx context.Context, emit func(telegramEvent)) error {
	close(f.started)
	defer close(f.finished)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-f.frames:
			emit(e)
		}
	}
}

func (f *telegramFixture) Link(context.Context) (telegramLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, telegramCall{Method: "link"})
	return f.link, f.failure
}

func (f *telegramFixture) Password(ctx context.Context, password string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, telegramCall{Method: "password"})
	if f.failure != nil {
		return f.failure
	}
	if f.link.Status != "password" || password != "fixture-password" {
		return errTelegramPassword
	}
	f.link = telegramLink{Status: "linked"}
	return nil
}

func (f *telegramFixture) Chats(context.Context) ([]map[string]any, error) {
	if err := f.record(telegramCall{Method: "chats"}); err != nil {
		return nil, err
	}
	return []map[string]any{
		{"provider": "telegram", "jid": telegramFixtureSelf, "name": "Saved Messages", "kind": "direct", "saved": true, "unread_count": 0, "unread": false, "archived": false, "last_message_ts": "2024-01-02T00:00:00Z"},
		{"provider": "telegram", "jid": telegramFixtureChat, "name": "Fixture peer", "kind": "direct", "unread_count": 2, "unread": true, "archived": false, "last_message_ts": telegramFixtureTS},
		{"provider": "telegram", "jid": "telegram:chat:3", "name": "Fixture group", "kind": "group", "unread_count": 0, "unread": false, "archived": true, "last_message_ts": "2023-01-01T00:00:00Z"},
		{"provider": "telegram", "jid": "telegram:channel:4", "name": "Fixture channel", "kind": "group", "unread_count": 0, "unread": false, "archived": false, "last_message_ts": "2022-01-01T00:00:00Z"},
	}, nil
}

func (f *telegramFixture) History(ctx context.Context, chat string, before telegramCursor, limit int) ([]map[string]any, error) {
	if err := f.record(telegramCall{Method: "history", Chat: chat, Cursor: before, Limit: limit}); err != nil {
		return nil, err
	}
	rows := make([]map[string]any, 0)
	for id := 3; id > 0 && len(rows) < limit; id-- {
		date := time.Date(2024, 1, id, 0, 0, 0, 0, time.UTC)
		if before.ID > 0 && id >= before.ID || before.Date > 0 && date.Unix() >= int64(before.Date) {
			continue
		}
		rows = append(rows, map[string]any{"MsgID": strconv.Itoa(id), "ChatJID": chat, "SenderJID": telegramFixtureChat, "SenderName": "Fixture peer", "Text": "fixture incoming", "DisplayText": "fixture incoming", "Timestamp": date.Format(time.RFC3339Nano), "FromMe": false, "quoted_msg_id": "1"})
	}
	return rows, nil
}

func (f *telegramFixture) Send(ctx context.Context, chat, text string, reply int, file *telegramFile) (telegramSent, error) {
	if err := f.record(telegramCall{Method: "send", Chat: chat, Text: text, ID: reply, File: file}); err != nil {
		return telegramSent{}, err
	}
	return telegramSent{ID: 4, TS: telegramFixtureTS}, nil
}

func (f *telegramFixture) React(ctx context.Context, chat string, id int, emoji string) error {
	return f.record(telegramCall{Method: "react", Chat: chat, ID: id, Text: emoji})
}

func (f *telegramFixture) Read(ctx context.Context, chat string, id int) error {
	return f.record(telegramCall{Method: "read", Chat: chat, ID: id})
}

func (f *telegramFixture) ReadState(ctx context.Context, chat string) (telegramReadState, error) {
	if err := f.record(telegramCall{Method: "read-state", Chat: chat}); err != nil {
		return telegramReadState{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.readState, nil
}

func (f *telegramFixture) Download(ctx context.Context, chat string, id int, output io.Writer) (telegramFile, error) {
	if err := f.record(telegramCall{Method: "download", Chat: chat, ID: id}); err != nil {
		return telegramFile{}, err
	}
	_, err := io.WriteString(output, "fixture file bytes")
	return telegramFile{Name: "fixture.txt", MIME: "text/plain", Size: 18}, err
}

func (f *telegramFixture) Avatar(ctx context.Context, chat string) ([]byte, int64, bool, error) {
	if err := f.record(telegramCall{Method: "avatar", Chat: chat}); err != nil {
		return nil, 0, false, err
	}
	if chat != telegramFixtureChat {
		return nil, 0, false, nil
	}
	return []byte("fixture avatar bytes"), 42, true, nil
}

func TestTelegramAvatar(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	path := "avatar/" + telegramFixtureChat
	for range 2 {
		w := request(h, "GET", path, "")
		if w.Code != 200 || w.Body.String() != "fixture avatar bytes" || w.Header().Get("Content-Type") != "image/jpeg" || w.Header().Get("ETag") != `"42"` {
			t.Fatal("Telegram avatar response mismatch")
		}
	}
	if len(f.calls) != 1 || f.calls[0].Method != "avatar" || f.calls[0].Chat != telegramFixtureChat {
		t.Fatal("Telegram avatar downloaded more than once")
	}
	h.telegram.avatarMu.Lock()
	key := telegramAvatarKey{chat: telegramFixtureChat, photoID: 42}
	cached := h.telegram.avatars[key]
	remaining := time.Until(cached.expires)
	cached.expires = time.Now().Add(-time.Second)
	h.telegram.avatars[key] = cached
	h.telegram.avatarMu.Unlock()
	if remaining < 23*time.Hour || remaining > 24*time.Hour {
		t.Fatal("Telegram avatar cache lifetime mismatch")
	}
	if w := request(h, "GET", path, ""); w.Code != 200 || len(f.calls) != 2 {
		t.Fatal("expired Telegram avatar not refreshed")
	}
	for range 2 {
		w := request(h, "GET", "avatar/telegram:chat:3", "")
		if w.Code != 404 || w.Body.String() != "{\"error\":\"no avatar\"}\n" {
			t.Fatal("Telegram missing avatar response mismatch")
		}
	}
	if len(f.calls) != 3 {
		t.Fatal("Telegram missing avatar not cached")
	}
	for _, chat := range []string{telegramFixtureChat, "telegram:chat:3"} {
		r := httptest.NewRequest("GET", "/v1/wazig/avatar/"+chat, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 || len(f.calls) != 3 {
			t.Fatal("Telegram avatar bypasses bearer auth")
		}
	}
}

func TestTelegramAvatarForbidden(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   string
		result tg.MessagesChatsClass
		err    error
		status int
		class  string
	}{
		{name: "channel forbidden", kind: "channel", result: &tg.MessagesChats{Chats: []tg.ChatClass{&tg.ChannelForbidden{ID: 4}}}, status: 404},
		{name: "chat forbidden", kind: "chat", result: &tg.MessagesChats{Chats: []tg.ChatClass{&tg.ChatForbidden{ID: 4}}}, status: 404},
		{name: "slice forbidden", kind: "channel", result: &tg.MessagesChatsSlice{Chats: []tg.ChatClass{&tg.ChannelForbidden{ID: 4}}}, status: 404},
		{name: "empty photo", kind: "channel", result: &tg.MessagesChats{Chats: []tg.ChatClass{&tg.Channel{ID: 4, Photo: &tg.ChatPhotoEmpty{}}}}, status: 404},
		{name: "min without photo", kind: "channel", result: &tg.MessagesChatsSlice{Chats: []tg.ChatClass{&tg.Channel{ID: 4, Min: true}}}, status: 404},
		{name: "private", kind: "channel", err: tgerr.New(400, "CHANNEL_PRIVATE"), status: 404, class: "CHANNEL_PRIVATE"},
		{name: "invalid channel", kind: "channel", err: tgerr.New(400, "CHANNEL_INVALID"), status: 404, class: "CHANNEL_INVALID"},
		{name: "invalid chat", kind: "chat", err: tgerr.New(400, "CHAT_ID_INVALID"), status: 404, class: "CHAT_ID_INVALID"},
		{name: "invalid peer", kind: "user", err: tgerr.New(400, "PEER_ID_INVALID"), status: 404, class: "PEER_ID_INVALID"},
		{name: "invalid photo", kind: "channel", err: tgerr.New(400, "PHOTO_INVALID"), status: 404, class: "PHOTO_INVALID"},
		{name: "expired reference", kind: "channel", err: tgerr.New(400, "FILE_REFERENCE_EXPIRED"), status: 502, class: "FILE_REFERENCE_EXPIRED"},
		{name: "flood wait", kind: "channel", err: tgerr.New(420, "FLOOD_WAIT_17"), status: 429, class: "FLOOD_WAIT"},
		{name: "other RPC", kind: "channel", err: tgerr.New(500, "INTERNAL"), status: 502, class: "INTERNAL"},
		{name: "non RPC", kind: "channel", err: fmt.Errorf("fixture-private-name access-hash file-bytes private-message"), status: 502, class: "*fmt.wrapError"},
		{name: "unexpected result", kind: "channel", status: 502, class: "*errors.errorString"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&output)
			defer log.SetOutput(previous)
			calls := 0
			step := "channels.getChannels"
			var peer tg.InputPeerClass = &tg.InputPeerChannel{ChannelID: 4, AccessHash: 987654321}
			switch tc.kind {
			case "chat":
				step, peer = "messages.getChats", &tg.InputPeerChat{ChatID: 4}
			case "user":
				step, peer = "users.getUsers", &tg.InputPeerUser{UserID: 4, AccessHash: 987654321}
			}
			client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
				telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
					return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
						calls++
						switch input.(type) {
						case *tg.ChannelsGetChannelsRequest:
							if tc.kind != "channel" {
								t.Fatal("unexpected channel lookup")
							}
						case *tg.MessagesGetChatsRequest:
							if tc.kind != "chat" {
								t.Fatal("unexpected chat lookup")
							}
						case *tg.UsersGetUsersRequest:
							if tc.kind != "user" {
								t.Fatal("unexpected user lookup")
							}
						default:
							t.Fatal("unexpected avatar RPC")
						}
						if tc.err != nil {
							return fmt.Errorf("fixture-private-name access-hash file-bytes private-message: %w", tc.err)
						}
						result.(*tg.MessagesChatsBox).Chats = tc.result
						return nil
					}
				}),
			}})
			chat := telegramChat(tc.kind, 4)
			h, _ := newTelegramFixtureHub(t)
			h.telegram.client = &gotdTelegramClient{client: client, link: telegramLink{Status: "linked"}, peers: map[string]tg.InputPeerClass{chat: peer}}
			for range 2 {
				w := request(h, "GET", "avatar/"+chat, "")
				if w.Code != tc.status {
					t.Fatalf("avatar status = %d, want %d", w.Code, tc.status)
				}
				if tc.status == 404 && w.Body.String() != "{\"error\":\"no avatar\"}\n" {
					t.Fatal("forbidden avatar did not return no photo")
				}
				if tc.status == 429 && w.Header().Get("Retry-After") != "17" {
					t.Fatal("avatar flood wait lost retry delay")
				}
			}
			wantCalls := 2
			if tc.status == 404 {
				wantCalls = 1
				cached := h.telegram.avatars[telegramAvatarKey{chat: chat}]
				if remaining := time.Until(cached.expires); remaining < 23*time.Hour || remaining > 24*time.Hour {
					t.Fatal("forbidden avatar cache lifetime mismatch")
				}
			}
			if calls != wantCalls {
				t.Fatalf("avatar RPC calls = %d, want %d", calls, wantCalls)
			}
			wantLogs := 0
			if tc.class != "" {
				wantLogs = wantCalls
				if tc.err == nil {
					step += ".result"
				}
				line := "telegram avatar step=" + step + " kind=" + tc.kind + " err=" + tc.class + "\n"
				if strings.Count(output.String(), line) != wantLogs {
					t.Fatal("avatar diagnostic format mismatch")
				}
			}
			if strings.Count(output.String(), "telegram avatar step=") != wantLogs {
				t.Fatal("avatar failure diagnostic count mismatch")
			}
			for _, private := range []string{chat, "987654321", "fixture-private-name", "access-hash", "file-bytes", "private-message", "FLOOD_WAIT_17"} {
				if strings.Contains(output.String(), private) {
					t.Fatal("avatar diagnostic leaked private data or RPC arguments")
				}
			}
		})
	}
}

func TestTelegramChats(t *testing.T) {
	h, _ := newTelegramFixtureHub(t)
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"jid":"fixture:wa-chat","last_message_ts":"2024-01-01T12:00:00Z"}]`)
	})
	rows := decodeRows(t, request(h, "GET", "chats", ""))
	if len(rows) != 5 || rows[0]["jid"] != telegramFixtureSelf || rows[0]["saved"] != true || rows[1]["provider"] != "whatsapp" || rows[2]["jid"] != telegramFixtureChat || rows[2]["unread_count"] != float64(2) || rows[2]["unread"] != true {
		t.Fatal("Telegram saved flag, dialog shape or merged ordering mismatch")
	}
	h.waURL = nil
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"unread=true", 1}, {"archived=true", 1}, {"archived=false", 3}, {"limit=1", 1},
	} {
		if rows := decodeRows(t, request(h, "GET", "chats?"+tc.query, "")); len(rows) != tc.want {
			t.Fatal("Telegram chat filtering mismatch")
		}
	}
}

func TestTelegramChatsIGSH705KeepsLastGoodList(t *testing.T) {
	for _, failure := range []error{&telegramFailure{retry: 17}, errTelegramUnavailable} {
		h, f := newTelegramFixtureHub(t)
		ctx := context.Background()
		want := h.telegram.chats(ctx, nil)
		if len(want) != 4 {
			t.Fatal("initial Telegram list missing rows")
		}
		f.failure = failure
		if got := h.telegram.chats(ctx, nil); !reflect.DeepEqual(got, want) {
			t.Fatal("Telegram error lost the last good list")
		}
		for _, tc := range []struct {
			query string
			want  int
		}{
			{"archived=true", 1},
			{"archived=false", 3},
			{"unread=true", 1},
			{"unread=false", 3},
			{"archived=true&unread=true", 0},
			{"archived=false&unread=true", 1},
		} {
			query, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			if got := h.telegram.chats(ctx, query); len(got) != tc.want {
				t.Fatal("cached Telegram chat filtering mismatch")
			}
		}
	}
}

func TestTelegramChatsIGSH705FloodWindow(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	ctx := context.Background()
	now := time.Unix(0, 0)
	h.telegram.chatsNow = func() time.Time { return now }
	want := h.telegram.chats(ctx, nil)
	if len(want) != 4 {
		t.Fatal("initial Telegram list missing rows")
	}
	f.failure = &telegramFailure{retry: 17}
	if got := h.telegram.chats(ctx, nil); !reflect.DeepEqual(got, want) {
		t.Fatal("Telegram flood wait lost cached rows")
	}
	f.failure = nil
	for _, advance := range []time.Duration{0, 17*time.Second - time.Nanosecond} {
		now = now.Add(advance)
		if got := h.telegram.chats(ctx, nil); !reflect.DeepEqual(got, want) {
			t.Fatal("Telegram flood window lost cached rows")
		}
		if len(f.calls) != 2 {
			t.Fatal("Telegram client called during flood window")
		}
	}
	now = now.Add(time.Nanosecond)
	if got := h.telegram.chats(ctx, nil); !reflect.DeepEqual(got, want) || len(f.calls) != 3 {
		t.Fatal("Telegram client did not resume at flood deadline")
	}
	h.telegram.chats(ctx, nil)
	if len(f.calls) != 4 {
		t.Fatal("Telegram client throttled without a flood wait")
	}
}

func TestTelegramChatsIGSH705ErrorBeforeGoodList(t *testing.T) {
	for _, failure := range []error{errTelegramUnavailable, &telegramFailure{retry: 17}} {
		h, f := newTelegramFixtureHub(t)
		f.failure = failure
		if got := h.telegram.chats(context.Background(), nil); len(got) != 0 {
			t.Fatal("Telegram returned rows before any successful fetch")
		}
	}
}

func TestTelegramChatsIGSH705SafeErrorLog(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	rows := h.telegram.chats(context.Background(), nil)
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	f.failure = fmt.Errorf("fixture-error-detail: %w", &telegramFailure{retry: 17})
	h.telegram.chats(context.Background(), nil)
	if strings.Count(output.String(), "telegram chats err=FLOOD_WAIT retry_seconds=17\n") != 1 {
		t.Fatal("Telegram flood diagnostic missing kind or retry seconds")
	}
	for _, row := range rows {
		for _, field := range []string{"jid", "name"} {
			if value, ok := row[field].(string); ok && value != "" && strings.Contains(output.String(), value) {
				t.Fatal("Telegram diagnostic leaked row content")
			}
		}
	}
	if strings.Contains(output.String(), "fixture-error-detail") {
		t.Fatal("Telegram diagnostic leaked error text")
	}
}

func TestTelegramChatsIGSH705RPCErrorKind(t *testing.T) {
	for _, tc := range []struct {
		message string
		code    int
		kind    string
		retry   int
	}{
		{message: "FLOOD_WAIT_17", code: 420, kind: "FLOOD_WAIT", retry: 17},
		{message: "INTERNAL", code: 500, kind: "INTERNAL"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			var output bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&output)
			defer log.SetOutput(previous)
			calls := 0
			client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
				telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
					return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
						if _, ok := input.(*tg.MessagesGetDialogsRequest); !ok {
							t.Fatal("unexpected Telegram RPC")
						}
						calls++
						return fmt.Errorf("fixture-error-detail: %w", tgerr.New(tc.code, tc.message))
					}
				}),
			}})
			h, _ := newTelegramFixtureHub(t)
			h.telegram.client = &gotdTelegramClient{client: client, link: telegramLink{Status: "linked"}}
			if got := h.telegram.chats(context.Background(), nil); len(got) != 0 || calls != 1 {
				t.Fatal("Telegram RPC failure response mismatch")
			}
			line := fmt.Sprintf("telegram chats err=%s retry_seconds=%d\n", tc.kind, tc.retry)
			if !strings.Contains(output.String(), line) || strings.Contains(output.String(), "fixture-error-detail") {
				t.Fatal("Telegram RPC diagnostic lost kind or leaked error text")
			}
		})
	}
}

func TestTelegramChatsIGSH705ConcurrentFlood(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	ctx := context.Background()
	now := time.Unix(0, 0)
	h.telegram.chatsNow = func() time.Time { return now }
	want := h.telegram.chats(ctx, nil)
	f.failure = &telegramFailure{retry: 17}
	var workers sync.WaitGroup
	for range 32 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if got := h.telegram.chats(ctx, nil); !reflect.DeepEqual(got, want) {
				t.Error("parallel Telegram request lost cached rows")
			}
		}()
	}
	workers.Wait()
	if len(f.calls) != 2 {
		t.Fatal("parallel Telegram requests retried during flood window")
	}
}

func TestTelegramHistoryPaging(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	rows := decodeRows(t, request(h, "GET", "messages?chat="+telegramFixtureChat, ""))
	if len(rows) != 3 || rows[0]["MsgID"] != "3" || rows[0]["ChatJID"] != telegramFixtureChat || rows[0]["Text"] != "fixture incoming" || rows[0]["DisplayText"] != "fixture incoming" || rows[0]["SenderJID"] != telegramFixtureChat || rows[0]["FromMe"] != false || rows[0]["quoted_msg_id"] != "1" {
		t.Fatal("Telegram message shape mismatch")
	}
	for _, before := range []string{"3", "3:2024-01-03T00:00:00Z", "2024-01-03T00:00:00Z"} {
		rows := decodeRows(t, request(h, "GET", "messages?chat="+telegramFixtureChat+"&limit=1&before="+url.QueryEscape(before), ""))
		call := f.last(t, "history")
		if len(rows) != 1 || rows[0]["MsgID"] != "2" || call.Limit != 1 || call.Chat != telegramFixtureChat || call.Cursor == (telegramCursor{}) {
			t.Fatal("Telegram before cursor or limit ignored")
		}
	}
	for _, before := range []string{"invalid", "-1", "0", "3:invalid"} {
		if request(h, "GET", "messages?chat="+telegramFixtureChat+"&before="+url.QueryEscape(before), "").Code != 400 {
			t.Fatal("invalid Telegram cursor accepted")
		}
	}
}

func newTelegramHistoryHub(t *testing.T, messages []tg.MessageClass) *hub {
	t.Helper()
	client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
		telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
			return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
				if _, ok := input.(*tg.MessagesGetPeerDialogsRequest); ok {
					result.(*tg.MessagesPeerDialogs).Dialogs = []tg.DialogClass{&tg.Dialog{}}
					return nil
				}
				if _, ok := input.(*tg.MessagesGetHistoryRequest); !ok {
					t.Fatalf("unexpected history RPC %T", input)
				}
				result.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: messages}
				return nil
			}
		}),
	}})
	h, _ := newTelegramFixtureHub(t)
	h.telegram.client = &gotdTelegramClient{
		client: client, self: 1, link: telegramLink{Status: "linked"},
		peers: map[string]tg.InputPeerClass{telegramFixtureChat: &tg.InputPeerUser{UserID: 2}},
		names: map[string]string{telegramFixtureChat: "Fixture peer"},
	}
	return h
}

func TestTelegramHistoryReactionIDs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		emoji string
	}{
		{"emoji", "👍"},
		{"joined", "👨‍👩‍👧‍👦"},
		{"long", strings.Repeat("👍", 100)},
		{"control", "\x00\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTelegramHistoryHub(t, []tg.MessageClass{
				&tg.Message{
					ID: 3, PeerID: &tg.PeerUser{UserID: 2}, Date: 1704067200, Message: "reacted message",
					Reactions: tg.MessageReactions{RecentReactions: []tg.MessagePeerReaction{
						{PeerID: &tg.PeerUser{UserID: 1}, Reaction: &tg.ReactionEmoji{Emoticon: tc.emoji}},
						{PeerID: &tg.PeerUser{UserID: 2}, Reaction: &tg.ReactionEmoji{Emoticon: tc.emoji}},
						{PeerID: &tg.PeerUser{UserID: 1}, Reaction: &tg.ReactionEmoji{Emoticon: "❤️"}},
					}},
				},
				&tg.Message{ID: 2, PeerID: &tg.PeerUser{UserID: 2}, Date: 1704067200, Media: &tg.MessageMediaDocument{Document: &tg.Document{MimeType: "application/pdf", Size: 42, Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "fixture.pdf"}}}}},
				&tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 2}, Date: 1704067200, Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "w", Size: 30}}}}},
			})
			var previous []map[string]any
			for range 2 {
				rows := decodeRows(t, request(h, "GET", "messages?chat="+telegramFixtureChat, ""))
				if len(rows) != 6 {
					t.Fatalf("history rows = %d, want 6", len(rows))
				}
				seen := make(map[string]bool)
				for _, row := range rows {
					id, ok := row["MsgID"].(string)
					if !ok || id == "" || len(id) >= 191 || !utf8.ValidString(id) || seen[id] {
						t.Errorf("invalid or duplicate message ID %q", id)
					}
					for _, r := range id {
						if !unicode.IsPrint(r) {
							t.Errorf("non-printable message ID %q", id)
						}
					}
					seen[id] = true
				}
				parent := rows[0]["MsgID"]
				for i, emoji := range []string{tc.emoji, tc.emoji, "❤️"} {
					reaction := rows[i+1]
					if reaction["ReactionToID"] != parent || reaction["ReactionEmoji"] != emoji || reaction["FromMe"] != (i != 1) {
						t.Errorf("reaction row = %#v", reaction)
					}
				}
				if rows[4]["MediaType"] != "document" || rows[4]["MimeType"] != "application/pdf" || rows[4]["Filename"] != "fixture.pdf" || rows[4]["MediaSize"] != float64(42) {
					t.Errorf("PDF row = %#v", rows[4])
				}
				if rows[5]["MediaType"] != "image" || rows[5]["MimeType"] != "image/jpeg" {
					t.Errorf("photo row = %#v", rows[5])
				}
				if previous != nil && !reflect.DeepEqual(previous, rows) {
					t.Error("history IDs or metadata changed between requests")
				}
				previous = rows
			}
		})
	}
}

func TestTelegramHistoryMediaTypes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mime  string
		attrs []tg.DocumentAttributeClass
		kind  string
	}{
		{name: "pdf", mime: "application/pdf", kind: "document"},
		{name: "zip", mime: "application/zip", kind: "document"},
		{name: "text", mime: "text/plain", kind: "document"},
		{name: "empty MIME", kind: "document"},
		{name: "image", mime: "image/png", kind: "image"},
		{name: "video MIME", mime: "video/mp4", kind: "video"},
		{name: "video class", mime: "application/octet-stream", attrs: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{}}, kind: "video"},
		{name: "audio MIME", mime: "audio/mpeg", kind: "audio"},
		{name: "audio class", mime: "application/octet-stream", attrs: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Duration: 5}}, kind: "audio"},
		{name: "ogg music", mime: "audio/ogg", attrs: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Duration: 5}}, kind: "audio"},
		{name: "ogg voice", mime: "audio/ogg", attrs: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 5}}, kind: "voice"},
		{name: "voice class", mime: "application/octet-stream", attrs: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true}}, kind: "voice"},
		{name: "sticker", mime: "image/webp", attrs: []tg.DocumentAttributeClass{&tg.DocumentAttributeSticker{}}, kind: "sticker"},
		{name: "video sticker", mime: "video/webm", attrs: []tg.DocumentAttributeClass{&tg.DocumentAttributeSticker{}, &tg.DocumentAttributeVideo{}}, kind: "sticker"},
		{name: "animated", mime: "video/mp4", attrs: []tg.DocumentAttributeClass{&tg.DocumentAttributeAnimated{}, &tg.DocumentAttributeVideo{}}, kind: "gif"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attrs := append([]tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "fixture.bin"}}, tc.attrs...)
			h := newTelegramHistoryHub(t, []tg.MessageClass{&tg.Message{
				ID: 1, PeerID: &tg.PeerUser{UserID: 2}, Date: 1704067200,
				Media: &tg.MessageMediaDocument{Document: &tg.Document{MimeType: tc.mime, Size: 42, Attributes: attrs}},
			}})
			rows := decodeRows(t, request(h, "GET", "messages?chat="+telegramFixtureChat, ""))
			if len(rows) != 1 || rows[0]["MediaType"] != tc.kind || rows[0]["MimeType"] != tc.mime || rows[0]["Filename"] != "fixture.bin" || rows[0]["MediaSize"] != float64(42) {
				t.Fatalf("media rows = %#v", rows)
			}
		})
	}
	for _, photo := range []tg.MessageMediaClass{
		&tg.MessageMediaPhoto{Photo: &tg.Photo{Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "w", Size: 30}}}},
		&tg.MessageMediaPhoto{Photo: &tg.Photo{}},
	} {
		h := newTelegramHistoryHub(t, []tg.MessageClass{&tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 2}, Date: 1704067200, Media: photo}})
		rows := decodeRows(t, request(h, "GET", "messages?chat="+telegramFixtureChat, ""))
		if len(rows) != 1 || rows[0]["MediaType"] != "image" || rows[0]["MimeType"] != "image/jpeg" {
			t.Fatalf("photo rows = %#v", rows)
		}
	}
}

func telegramSendResponse(t *testing.T, w *httptest.ResponseRecorder, client string) {
	t.Helper()
	var result sendReply
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ClientID != client || result.MsgID != "4" || result.TS != telegramFixtureTS || result.Status != "sent" {
		t.Fatal("Telegram send response mismatch")
	}
}

func TestTelegramSendText(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	w := request(h, "POST", "send", `{"chat":"telegram:user:2","text":"fixture outgoing","client_id":"fake-send"}`)
	telegramSendResponse(t, w, "fake-send")
	call := f.last(t, "send")
	if call.Chat != telegramFixtureChat || call.Text != "fixture outgoing" || call.ID != 0 || call.File != nil {
		t.Fatal("Telegram text call mismatch")
	}
}

func TestTelegramSendReply(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	w := request(h, "POST", "send", `{"chat":"telegram:user:2","text":"fixture reply","reply_to":"2","client_id":"fake-reply"}`)
	telegramSendResponse(t, w, "fake-reply")
	if f.last(t, "send").ID != 2 {
		t.Fatal("Telegram reply target missing")
	}
}

func TestTelegramSendFile(t *testing.T) {
	for _, photo := range []bool{false, true} {
		t.Run(strconv.FormatBool(photo), func(t *testing.T) {
			h, f := newTelegramFixtureHub(t)
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			form.WriteField("chat", telegramFixtureChat)
			form.WriteField("text", "fixture caption")
			form.WriteField("client_id", "fake-upload")
			form.WriteField("reply_to", "2")
			name, data := "fixture.txt", []byte("fixture file bytes")
			if photo {
				var image bytes.Buffer
				code, err := qr.Encode("fixture photo", qr.M, qr.Auto)
				if err != nil || png.Encode(&image, code) != nil {
					t.Fatal("fixture image unavailable")
				}
				name, data = "fixture.png", image.Bytes()
			}
			part, err := form.CreateFormFile("file", name)
			if err != nil {
				t.Fatal(err)
			}
			part.Write(data)
			form.Close()
			r := httptest.NewRequest("POST", "/v1/wazig/send", &body)
			r.Header.Set("Authorization", "Bearer "+testKey)
			r.Header.Set("Content-Type", form.FormDataContentType())
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			telegramSendResponse(t, w, "fake-upload")
			call := f.last(t, "send")
			if call.File == nil || call.Chat != telegramFixtureChat || call.ID != 2 || call.Text != "fixture caption" || call.File.Name != name || call.File.Size != int64(len(data)) || !bytes.Equal(call.File.Data, data) || photo && call.File.MIME != "image/png" {
				t.Fatal("Telegram multipart bytes or metadata mismatch")
			}
		})
	}
}

func TestTelegramReact(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	for _, emoji := range []string{"👍", ""} {
		w := request(h, "POST", "react", fmt.Sprintf(`{"chat":%q,"msg":"2","emoji":%q,"client_id":"fake-react"}`, telegramFixtureChat, emoji))
		call := f.last(t, "react")
		var result sendReply
		if w.Code != 200 || call.Chat != telegramFixtureChat || call.ID != 2 || call.Text != emoji || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.MsgID != "2" || result.ClientID != "fake-react" || result.Status != "sent" {
			t.Fatal("Telegram reaction call or response mismatch")
		}
	}
}

func TestTelegramMarkRead(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	for _, id := range []string{"2", ""} {
		w := request(h, "POST", "mark-read", fmt.Sprintf(`{"chat":%q,"message_id":%q}`, telegramFixtureChat, id))
		call := f.last(t, "read")
		want := 0
		if id != "" {
			want = 2
		}
		if w.Code != 200 || w.Body.String() != "{\"ok\":true}\n" || call.Chat != telegramFixtureChat || call.ID != want {
			t.Fatal("Telegram mark-read boundary mismatch")
		}
	}
}

func TestTelegramMedia(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	w := request(h, "GET", "media/"+telegramFixtureChat+"/2", "")
	call := f.last(t, "download")
	if w.Code != 200 || w.Body.String() != "fixture file bytes" || w.Header().Get("Content-Type") != "text/plain" || w.Header().Get("Cache-Control") != "private, no-store" || call.Chat != telegramFixtureChat || call.ID != 2 {
		t.Fatal("Telegram media bytes or metadata mismatch")
	}
	r := httptest.NewRequest("GET", "/v1/wazig/media/"+telegramFixtureChat+"/2", nil)
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("Range", "bytes=0-6")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 206 || w.Body.String() != "fixture" {
		t.Fatal("Telegram media Range unsupported")
	}
	f.failure = errTelegramMediaNotFound
	w = request(h, "GET", "media/"+telegramFixtureChat+"/999", "")
	if w.Code != http.StatusNotFound || w.Body.String() != "{\"error\":\"Telegram media not found\"}\n" {
		t.Fatalf("missing Telegram media status=%d body=%q", w.Code, w.Body.String())
	}
}

func TestTelegramLiveMessageEvent(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	ctx, cancel := context.WithCancel(context.Background())
	go h.telegram.run(ctx)
	t.Cleanup(func() {
		cancel()
		select {
		case <-f.finished:
		case <-time.After(5 * time.Second):
			t.Error("Telegram receiver failed to stop")
		}
	})
	select {
	case <-f.started:
	case <-time.After(5 * time.Second):
		t.Fatal("Telegram receiver not started")
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	r, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/wazig/events", nil)
	r.Header.Set("Authorization", "Bearer "+testKey)
	h.events.mu.Lock()
	r.Header.Set("Last-Event-ID", strconv.FormatInt(h.events.nextID, 10))
	h.events.mu.Unlock()
	resp, err := srv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	for _, kind := range []string{"message", "reaction", "read", "reset"} {
		f.frames <- telegramEvent{Chat: telegramFixtureChat, TS: telegramFixtureTS, Kind: kind}
	}
	done := make(chan []sseEvent, 1)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		var events []sseEvent
		var id string
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "id: ") {
				id = strings.TrimPrefix(line, "id: ")
			}
			if strings.HasPrefix(line, "data: ") {
				var e sseEvent
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &e) != nil || strconv.FormatInt(e.ID, 10) != id {
					break
				}
				events = append(events, e)
				if len(events) == 4 {
					break
				}
			}
		}
		done <- events
	}()
	select {
	case events := <-done:
		if len(events) != 4 {
			t.Fatal("Telegram merged SSE events missing")
		}
		for i, kind := range []string{"message", "reaction", "read", "reset"} {
			if events[i].Chat != telegramFixtureChat || events[i].TS != telegramFixtureTS || events[i].Kind != kind || i > 0 && events[i].ID <= events[i-1].ID {
				t.Fatal("Telegram merged SSE event shape mismatch")
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Telegram merged SSE timed out")
	}
}

func TestTelegramLinkStatus(t *testing.T) {
	for _, status := range []string{"unlinked", "password", "linked"} {
		t.Run(status, func(t *testing.T) {
			h, f := newTelegramFixtureHub(t)
			f.link = telegramLink{Status: status}
			if status == "unlinked" {
				f.link.URI = telegramFixtureURI
			}
			w := request(h, "GET", "telegram/link", "")
			var link telegramLink
			if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &link) != nil || link != f.link {
				t.Fatal("Telegram link status mismatch")
			}
			w = request(h, "GET", "telegram/link.png", "")
			if status != "unlinked" {
				if w.Code != 404 || w.Header().Get("Content-Type") == "image/png" {
					t.Fatal("Telegram QR exposed without pending token")
				}
				return
			}
			img, err := png.Decode(bytes.NewReader(w.Body.Bytes()))
			code, qrErr := qr.Encode(telegramFixtureURI, qr.M, qr.Auto)
			if err != nil || qrErr != nil || w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("Telegram link PNG unavailable")
			}
			side := code.Bounds().Dx() * 6
			expected, err := barcode.Scale(code, side, side)
			if err != nil || img.Bounds().Dx() != side+48 || img.Bounds().Dy() != side+48 {
				t.Fatal("Telegram QR size mismatch")
			}
			for y := range side {
				for x := range side {
					r, g, b, _ := img.At(x+24, y+24).RGBA()
					er, eg, eb, _ := expected.At(x, y).RGBA()
					if r != er || g != eg || b != eb {
						t.Fatal("Telegram QR encodes a different URI")
					}
				}
			}
		})
	}
}

func TestTelegramPassword(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	f.link = telegramLink{Status: "password"}
	bad := request(h, "POST", "telegram/password", `{"password":"fixture-wrong"}`)
	if bad.Code != 401 || bad.Body.String() != "{\"error\":\"telegram password invalid\"}\n" || bad.Header().Get("Cache-Control") != "no-store" || f.link.Status != "password" {
		t.Fatal("Telegram bad password response mismatch")
	}
	good := request(h, "POST", "telegram/password", `{"password":"fixture-password"}`)
	if good.Code != 200 || good.Body.String() != "{\"status\":\"linked\"}\n" || good.Header().Get("Cache-Control") != "no-store" || f.link.Status != "linked" {
		t.Fatal("Telegram password login failed")
	}
	if w := request(h, "GET", "telegram/link.png", ""); w.Code != 404 {
		t.Fatal("Telegram password completion still exposes QR")
	}
}

func TestTelegramRateLimit(t *testing.T) {
	for _, tc := range []struct{ method, path, body, upstream string }{
		{"POST", "send", `{"chat":"telegram:user:2","text":"fixture limited","client_id":"fake-rate"}`, "send"},
		{"POST", "react", `{"chat":"telegram:user:2","msg":"2","emoji":"👍"}`, "react"},
		{"POST", "mark-read", `{"chat":"telegram:user:2","message_id":"2"}`, "read"},
		{"GET", "messages?chat=telegram:user:2", "", "history"},
		{"GET", "media/telegram:user:2/2", "", "download"},
		{"GET", "avatar/telegram:user:2", "", "avatar"},
		{"POST", "telegram/password", `{"password":"fixture-password"}`, "password"},
		{"GET", "telegram/link", "", "link"},
		{"GET", "telegram/link.png", "", "link"},
	} {
		t.Run(tc.upstream, func(t *testing.T) {
			h, f := newTelegramFixtureHub(t)
			f.failure = &telegramFailure{retry: 17}
			w := request(h, tc.method, tc.path, tc.body)
			if w.Code != 429 || w.Header().Get("Retry-After") != "17" || w.Body.String() != "{\"error\":\"telegram rate limited\",\"retry_after\":17}\n" {
				t.Fatal("Telegram rate limit not surfaced")
			}
			if len(f.calls) != 1 || f.calls[0].Method != tc.upstream {
				t.Fatal("Telegram rate-limited operation silently retried")
			}
		})
	}
	err := telegramRPCError(tgerr.New(420, "FLOOD_WAIT_17"))
	if !reflect.DeepEqual(err, &telegramFailure{retry: 17}) {
		t.Fatal("Telegram FLOOD_WAIT translation mismatch")
	}
}

func TestTelegramDisabledUnchanged(t *testing.T) {
	h := newHub(testKey)
	if h.telegram != nil {
		t.Fatal("Telegram enabled without flags")
	}
	for _, path := range []string{"telegram/link", "telegram/link.png", "messages?chat=telegram:user:2"} {
		w := request(h, "GET", path, "")
		if w.Code != 404 || w.Body.String() != "{\"error\":\"WhatsApp disabled\"}\n" {
			t.Fatal("disabled Telegram changed existing fallback")
		}
	}
	fixture := `[{"ChatJID":"fixture-chat","MsgID":"fixture-message","ReactionToID":"fixture-reaction"}]`
	forwarded := make(chan string, 1)
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		forwarded <- r.URL.RequestURI()
		io.WriteString(w, fixture)
	})
	for _, tc := range []struct{ path, forwarded, body string }{
		{"telegram/link", "/v1/telegram/link", fixture},
		{"telegram/link.png", "/v1/telegram/link.png", fixture},
		{"messages?chat=telegram:user:2", "/v1/messages?account=telegram&chat=user%3A2", `[{"ChatJID":"telegram:fixture-chat","MsgID":"telegram:fixture-message","ReactionToID":"telegram:fixture-reaction"}]`},
	} {
		w := request(h, "GET", tc.path, "")
		select {
		case got := <-forwarded:
			if got != tc.forwarded {
				t.Fatalf("%s forwarded as %s, want %s", tc.path, got, tc.forwarded)
			}
		default:
			t.Fatalf("%s did not reach WhatsApp", tc.path)
		}
		if w.Code != 200 || w.Body.String() != tc.body {
			t.Fatalf("disabled Telegram intercepted %s: %d %s", tc.path, w.Code, w.Body.String())
		}
	}
	slackHub, _ := newFixtureHub(t)
	w := request(slackHub, "POST", "send", `{"chat":"slack:TTESTA:C1","text":"fixture outgoing","client_id":"fake-slack"}`)
	if slackHub.telegram != nil || w.Code != 200 || w.Body.String() != "{\"client_id\":\"fake-slack\",\"msg_id\":\"1700000003.000003\",\"ts\":\"2023-11-14T22:13:23.000003Z\",\"status\":\"sent\"}\n" {
		t.Fatal("disabled Telegram changed Slack response")
	}
	signalHub, _ := newSignalFixtureHub(t)
	w = request(signalHub, "GET", "signal/link", "")
	if signalHub.telegram != nil || w.Code != 200 || w.Body.String() != "{\"status\":\"linked\"}\n" {
		t.Fatal("disabled Telegram changed Signal response")
	}
}

func TestTelegramUnavailableDoesNotBreakChats(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	f.failure = errTelegramUnavailable
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"jid":"fixture:wa-chat","last_message_ts":"2000-01-01T00:00:00Z"}]`)
	})
	rows := decodeRows(t, request(h, "GET", "chats", ""))
	if len(rows) != 1 || rows[0]["provider"] != "whatsapp" {
		t.Fatal("unavailable Telegram broke merged chats")
	}
}

func TestTelegramUnsupportedAndNoSensitiveLogs(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "archive", `{"chat":"telegram:user:2"}`},
	} {
		if request(h, tc.method, tc.path, tc.body).Code != 502 {
			t.Fatal("Telegram unsupported action fell through")
		}
	}
	f.link = telegramLink{Status: "unlinked", URI: telegramFixtureURI}
	request(h, "GET", "telegram/link", "")
	request(h, "POST", "telegram/password", `{"password":"fixture-password"}`)
	request(h, "POST", "send", `{"chat":"telegram:user:2","text":"fixture-private-message"}`)
	request(h, "GET", "media/telegram:user:2/2", "")
	for _, private := range []string{telegramFixtureChat, telegramFixtureURI, "fixture-password", "fixture-private-message"} {
		if strings.Contains(output.String(), private) {
			t.Fatal("Telegram private request data logged")
		}
	}
}

func TestTelegramLinkRequiresBearer(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	for _, path := range []string{"telegram/link", "telegram/link.png", "telegram/password"} {
		r := httptest.NewRequest("POST", "/v1/wazig/"+path, strings.NewReader(`{"password":"fixture-password"}`))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 || len(f.calls) != 0 {
			t.Fatal("Telegram login route bypasses bearer auth")
		}
	}
}

func TestTelegramConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		mode os.FileMode
		ok   bool
	}{
		{"valid", "api_id=1\napi_hash=" + strings.Repeat("a", 32) + "\n", 0600, true},
		{"public", "api_id=1\napi_hash=" + strings.Repeat("a", 32) + "\n", 0644, false},
		{"bad-id", "api_id=invalid\napi_hash=" + strings.Repeat("a", 32) + "\n", 0600, false},
		{"bad-hash", "api_id=1\napi_hash=invalid\n", 0600, false},
		{"extra", "api_id=1\napi_hash=" + strings.Repeat("a", 32) + "\nextra=true\n", 0600, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			app, session := filepath.Join(dir, "app"), filepath.Join(dir, "session")
			if os.WriteFile(app, []byte(tc.data), tc.mode) != nil || os.Chmod(app, tc.mode) != nil || os.WriteFile(session, []byte("fixture session"), 0644) != nil {
				t.Fatal("fixture config creation failed")
			}
			provider, err := newTelegramProvider(session, app, newEventHub())
			if (err == nil) != tc.ok || tc.ok && provider == nil {
				t.Fatal("Telegram config validation mismatch")
			}
			if tc.ok {
				info, err := os.Stat(session)
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatal("Telegram session permissions unsafe")
				}
			}
		})
	}
}

func TestTelegramUpdateMapping(t *testing.T) {
	var events []telegramEvent
	c := &gotdTelegramClient{
		peers: map[string]tg.InputPeerClass{}, names: map[string]string{}, loginToken: make(chan struct{}, 1),
		emit: func(e telegramEvent) { events = append(events, e) },
	}
	d := tg.NewUpdateDispatcher()
	c.receive(d)
	ctx := context.Background()
	if err := d.Handle(ctx, &tg.Updates{
		Users: []tg.UserClass{&tg.User{ID: 2, FirstName: "Fixture"}},
		Updates: []tg.UpdateClass{
			&tg.UpdateNewMessage{Message: &tg.Message{ID: 3, PeerID: &tg.PeerUser{UserID: 2}, Date: 1704067200, Message: "fixture incoming"}},
			&tg.UpdateNewChannelMessage{Message: &tg.Message{ID: 3, PeerID: &tg.PeerChannel{ChannelID: 4}, Date: 1704067200}},
			&tg.UpdateMessageReactions{Peer: &tg.PeerUser{UserID: 2}, MsgID: 3},
			&tg.UpdateReadHistoryInbox{Peer: &tg.PeerUser{UserID: 2}, MaxID: 3},
			&tg.UpdateReadChannelInbox{ChannelID: 4, MaxID: 3},
			&tg.UpdateLoginToken{},
			&tg.UpdateDeleteMessages{Messages: []int{3}},
			&tg.UpdateDeleteChannelMessages{ChannelID: 4, Messages: []int{3}},
			&tg.UpdateDeleteMessages{Messages: []int{}},
			&tg.UpdateDeleteChannelMessages{ChannelID: 4, Messages: []int{}},
		},
	}); err != nil {
		t.Fatal("Telegram update dispatch failed")
	}
	if len(events) != 7 || events[0] != (telegramEvent{Chat: telegramFixtureChat, TS: telegramFixtureTS, Kind: "message"}) || events[1].Chat != "telegram:channel:4" || events[2].Kind != "reaction" || events[3].Kind != "read" || events[4].Chat != "telegram:channel:4" || events[5] != (telegramEvent{Kind: "reset"}) || events[6] != (telegramEvent{Chat: "telegram:channel:4", Kind: "reset"}) || c.names[telegramFixtureChat] != "Fixture" || len(c.loginToken) != 1 {
		t.Fatal("Telegram update translation mismatch")
	}
}

func TestTelegramMessageMapping(t *testing.T) {
	c := &gotdTelegramClient{self: 1, names: map[string]string{telegramFixtureChat: "Fixture peer"}}
	m := &tg.Message{
		ID: 3, PeerID: &tg.PeerUser{UserID: 2}, FromID: &tg.PeerUser{UserID: 2}, Date: 1704067200, Message: "fixture message",
		ReplyTo:   &tg.MessageReplyHeader{ReplyToMsgID: 2},
		Media:     &tg.MessageMediaDocument{Document: &tg.Document{ID: 1, MimeType: "text/plain", Size: 18, Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "fixture.txt"}}}},
		Reactions: tg.MessageReactions{RecentReactions: []tg.MessagePeerReaction{{PeerID: &tg.PeerUser{UserID: 1}, Reaction: &tg.ReactionEmoji{Emoticon: "👍"}}}},
	}
	rows := c.messageRows(telegramFixtureChat, m)
	if len(rows) != 2 || rows[0]["MsgID"] != "3" || rows[0]["Timestamp"] != telegramFixtureTS || rows[0]["quoted_msg_id"] != "2" || rows[0]["SenderName"] != "Fixture peer" || rows[0]["MediaType"] != "document" || rows[0]["MimeType"] != "text/plain" || rows[0]["Filename"] != "fixture.txt" || rows[0]["MediaSize"] != int64(18) || rows[1]["ReactionToID"] != "3" || rows[1]["ReactionEmoji"] != "👍" || rows[1]["FromMe"] != true {
		t.Fatal("Telegram remote message mapping mismatch")
	}
	if _, ok := rows[0]["TTLPeriod"]; ok {
		t.Fatal("Telegram message without a TTL carries TTLPeriod")
	}
	for _, ttl := range []int{86400, 0, -1} {
		m.SetTTLPeriod(ttl)
		rows := c.messageRows(telegramFixtureChat, m)
		if len(rows) != 2 {
			t.Fatalf("Telegram TTL %d rows: %#v", ttl, rows)
		}
		got, ok := rows[0]["TTLPeriod"]
		if ok != (ttl > 0) || ok && got != ttl {
			t.Fatalf("Telegram message TTL %d: got %v, present %t", ttl, got, ok)
		}
		if _, ok := rows[1]["TTLPeriod"]; ok {
			t.Fatalf("Telegram reaction row carries TTLPeriod for TTL %d", ttl)
		}
	}
	m.Media = &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 1, DCID: 2, Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "s", Size: 10}, &tg.PhotoSizeProgressive{Type: "w", Sizes: []int{20, 30}}}}}
	file, location, dc := telegramMedia(m)
	photo, ok := location.(*tg.InputPhotoFileLocation)
	if !ok || file.MIME != "image/jpeg" || file.Size != 30 || photo.ThumbSize != "w" || dc != 2 {
		t.Fatal("Telegram photo size selection mismatch")
	}
}

func TestTelegramChatTTLPeriod(t *testing.T) {
	dialogs := []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerUser{UserID: 2}}}
	for id, ttl := range map[int64]int{3: 86400, 4: 0, 5: -1} {
		dialog := &tg.Dialog{Peer: &tg.PeerUser{UserID: id}}
		dialog.SetTTLPeriod(ttl)
		dialogs = append(dialogs, dialog)
	}
	client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
		telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
			return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
				if _, ok := input.(*tg.MessagesGetDialogsRequest); !ok {
					t.Fatalf("unexpected Telegram RPC %T", input)
				}
				result.(*tg.MessagesDialogsBox).Dialogs = &tg.MessagesDialogs{Dialogs: dialogs}
				return nil
			}
		}),
	}})
	c := &gotdTelegramClient{client: client, self: 1, link: telegramLink{Status: "linked"}, peers: map[string]tg.InputPeerClass{}, names: map[string]string{}}
	rows, err := c.Chats(context.Background())
	if err != nil || len(rows) != len(dialogs) {
		t.Fatalf("Telegram chats: rows=%d err=%v", len(rows), err)
	}
	for _, row := range rows {
		got, ok := row["ttl_period"]
		want := row["jid"] == "telegram:user:3"
		if ok != want || ok && got != 86400 {
			t.Fatalf("Telegram chat %v TTL: got %v, present %t", row["jid"], got, ok)
		}
	}
}

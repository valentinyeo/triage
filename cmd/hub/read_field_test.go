package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

func signalReceiptFrame(reader string, ts int64, read bool) string {
	raw, _ := json.Marshal(map[string]any{"account": signalFixtureAccount, "envelope": map[string]any{
		"sourceUuid": reader, "timestamp": ts,
		"receiptMessage": map[string]any{"isRead": read, "timestamps": []any{ts}},
	}})
	return string(raw)
}

func TestSignalMessageReadBy(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	ch := startSignalReceiver(t, h, f)
	first := request(h, "POST", "send", `{"chat":"signal:fake-peer-aci","text":"fixture first","client_id":"read-1"}`)
	var sent sendReply
	if first.Code != 200 || json.Unmarshal(first.Body.Bytes(), &sent) != nil || sent.MsgID == "" {
		t.Fatal("Signal first send failed")
	}
	waitSignalEvent(t, ch, signalFixtureChat, "msg")
	_, firstTS, err := splitSignalID(sent.MsgID)
	if err != nil {
		t.Fatal("Signal first message ID invalid")
	}
	second := request(h, "POST", "send", `{"chat":"signal:fake-peer-aci","text":"fixture second","client_id":"read-2"}`)
	if second.Code != 200 || json.Unmarshal(second.Body.Bytes(), &sent) != nil {
		t.Fatal("Signal second send failed")
	}
	waitSignalEvent(t, ch, signalFixtureChat, "msg")
	_, secondTS, err := splitSignalID(sent.MsgID)
	if err != nil || secondTS <= firstTS {
		t.Fatal("Signal second message timestamp invalid")
	}
	rows := signalHistory(t, h, signalFixtureChat)
	if len(rows) != 2 || rows[0]["ReadBy"] != float64(0) || rows[1]["ReadBy"] != float64(0) {
		t.Fatalf("unread Signal rows: %#v", rows)
	}
	f.frames <- signalReceiptFrame(signalFixturePeer, secondTS, false)
	f.frames <- signalReceiptFrame(signalFixturePeer, secondTS, true)
	waitSignalEvent(t, ch, signalFixtureChat, "read")
	rows = signalHistory(t, h, signalFixtureChat)
	if len(rows) != 2 || rows[0]["ReadBy"] != float64(1) || rows[1]["ReadBy"] != float64(1) {
		t.Fatalf("read Signal rows: %#v", rows)
	}
	receiveSignalFixture(t, h, f, ch, signalFixtureTS+50, map[string]any{"message": "fixture incoming"}, signalFixtureChat, "msg")
	rows = signalHistory(t, h, signalFixtureChat)
	if len(rows) != 3 || rows[0]["FromMe"] != false || rows[0]["ReadBy"] != float64(0) {
		t.Fatalf("incoming Signal row carries a read count: %#v", rows)
	}
}

func TestSignalGroupMemberCount(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	ch := startSignalReceiver(t, h, f)
	group := "signal:group:-_8"
	receiveSignalFixture(t, h, f, ch, signalFixtureTS, map[string]any{"message": "fixture group message", "groupInfo": map[string]any{"groupId": "+/8="}}, group, "msg")
	if request(h, "POST", "send", `{"chat":"signal:group:-_8","text":"fixture own group message","client_id":"group-read"}`).Code != 200 {
		t.Fatal("Signal group send failed")
	}
	rows := decodeRows(t, request(h, "GET", "chats", ""))
	if len(rows) != 1 || rows[0]["kind"] != "group" || rows[0]["member_count"] != float64(3) {
		t.Fatalf("Signal group member count: %#v", rows)
	}
	history := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(group), ""))
	var own map[string]any
	for _, row := range history {
		if row["FromMe"] == true {
			own = row
		}
	}
	if own == nil || own["ReadBy"] != float64(0) {
		t.Fatalf("Signal group own message read field: %#v", history)
	}
}

func TestSignalStoreAddsMemberColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signal.sqlite")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal("old Signal database unavailable")
	}
	if _, err = db.Exec(`CREATE TABLE signal_chats (chat TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT 'direct');
INSERT INTO signal_chats(chat,name,kind) VALUES('signal:group:fixture','Fixture group','group')`); err != nil {
		t.Fatal("old Signal schema unavailable")
	}
	if err = db.Close(); err != nil {
		t.Fatal("old Signal database did not close")
	}
	store, err := openSignalStore(path)
	if err != nil {
		t.Fatal("Signal store migration failed")
	}
	defer store.db.Close()
	if err = store.members("signal:group:fixture", 4); err != nil {
		t.Fatal("Signal member count write failed")
	}
	var name string
	var members int
	if err = store.db.QueryRow("SELECT name,members FROM signal_chats WHERE chat='signal:group:fixture'").Scan(&name, &members); err != nil || name != "Fixture group" || members != 4 {
		t.Fatalf("Signal migrated row: %q, %d, %v", name, members, err)
	}
}

func newTelegramReadHub(t *testing.T, chat string, messages []tg.MessageClass, outbox, members int) *hub {
	t.Helper()
	client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
		telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
			return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
				switch input.(type) {
				case *tg.MessagesGetHistoryRequest:
					result.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: messages}
				case *tg.MessagesGetPeerDialogsRequest:
					result.(*tg.MessagesPeerDialogs).Dialogs = []tg.DialogClass{&tg.Dialog{ReadOutboxMaxID: outbox}}
				case *tg.MessagesGetFullChatRequest:
					result.(*tg.MessagesChatFull).FullChat = &tg.ChatFull{Participants: &tg.ChatParticipants{Participants: make([]tg.ChatParticipantClass, members)}}
				case *tg.ChannelsGetFullChannelRequest:
					full := &tg.ChannelFull{}
					full.SetParticipantsCount(members)
					result.(*tg.MessagesChatFull).FullChat = full
				default:
					t.Fatalf("unexpected Telegram RPC %T", input)
				}
				return nil
			}
		}),
	}})
	h, _ := newTelegramFixtureHub(t)
	var peer tg.InputPeerClass
	switch {
	case chat == telegramFixtureChat:
		peer = &tg.InputPeerUser{UserID: 2}
	case chat == "telegram:chat:3":
		peer = &tg.InputPeerChat{ChatID: 3}
	default:
		peer = &tg.InputPeerChannel{ChannelID: 4, AccessHash: 7}
	}
	h.telegram.client = &gotdTelegramClient{
		client: client, self: 1, link: telegramLink{Status: "linked"},
		peers: map[string]tg.InputPeerClass{chat: peer},
		names: map[string]string{chat: "Fixture chat"},
	}
	return h
}

func TestTelegramMessageReadBy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		chat    string
		members int
		want    float64
	}{
		{name: "direct read", chat: telegramFixtureChat, want: 1},
		{name: "basic group read", chat: "telegram:chat:3", members: 4, want: 3},
		{name: "supergroup read", chat: "telegram:channel:4", members: 5, want: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTelegramReadHub(t, tc.chat, []tg.MessageClass{
				&tg.Message{ID: 5, PeerID: &tg.PeerUser{UserID: 2}, Date: 1704067200, Message: "fixture own", Out: true},
				&tg.Message{ID: 4, PeerID: &tg.PeerUser{UserID: 2}, Date: 1704067100, Message: "fixture incoming"},
			}, 5, tc.members)
			rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(tc.chat), ""))
			if len(rows) != 2 || rows[0]["MsgID"] != "5" || rows[0]["FromMe"] != true || rows[0]["ReadBy"] != tc.want || rows[1]["FromMe"] != false || rows[1]["ReadBy"] != float64(0) {
				t.Fatalf("Telegram read rows: %#v", rows)
			}
			h = newTelegramReadHub(t, tc.chat, []tg.MessageClass{
				&tg.Message{ID: 5, PeerID: &tg.PeerUser{UserID: 2}, Date: 1704067200, Message: "fixture own", Out: true},
			}, 4, tc.members)
			rows = decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(tc.chat), ""))
			if len(rows) != 1 || rows[0]["ReadBy"] != float64(0) {
				t.Fatalf("Telegram unread row: %#v", rows)
			}
		})
	}
}

func TestTelegramChatMemberCount(t *testing.T) {
	client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
		telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
			return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
				if _, ok := input.(*tg.MessagesGetDialogsRequest); !ok {
					t.Fatalf("unexpected Telegram RPC %T", input)
				}
				peer := &tg.PeerChat{ChatID: 3}
				result.(*tg.MessagesDialogsBox).Dialogs = &tg.MessagesDialogs{
					Dialogs: []tg.DialogClass{&tg.Dialog{Peer: peer, TopMessage: 1, UnreadCount: 0}},
					Messages: []tg.MessageClass{
						&tg.Message{ID: 1, PeerID: peer, Date: 1704067200, Message: "fixture group message"},
					},
					Chats: []tg.ChatClass{&tg.Chat{ID: 3, Title: "Fixture group", ParticipantsCount: 6}},
				}
				return nil
			}
		}),
	}})
	h, _ := newTelegramFixtureHub(t)
	h.telegram.client = &gotdTelegramClient{client: client, self: 1, link: telegramLink{Status: "linked"}, peers: map[string]tg.InputPeerClass{}, names: map[string]string{}}
	rows := decodeRows(t, request(h, "GET", "chats", ""))
	if len(rows) != 1 || rows[0]["jid"] != "telegram:chat:3" || rows[0]["kind"] != "group" || rows[0]["member_count"] != float64(6) {
		t.Fatalf("Telegram chat member count: %#v", rows)
	}
}

func TestTelegramReadStateCache(t *testing.T) {
	calls := 0
	client := telegram.NewClient(1, "fixture", telegram.Options{Middlewares: []telegram.Middleware{
		telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
			return func(ctx context.Context, input bin.Encoder, result bin.Decoder) error {
				switch input.(type) {
				case *tg.MessagesGetPeerDialogsRequest:
					calls++
					result.(*tg.MessagesPeerDialogs).Dialogs = []tg.DialogClass{&tg.Dialog{ReadOutboxMaxID: 2}}
				case *tg.MessagesGetFullChatRequest:
					calls++
					result.(*tg.MessagesChatFull).FullChat = &tg.ChatFull{Participants: &tg.ChatParticipants{Participants: make([]tg.ChatParticipantClass, 2)}}
				default:
					t.Fatalf("unexpected Telegram RPC %T", input)
				}
				return nil
			}
		}),
	}})
	c := &gotdTelegramClient{client: client, self: 1, link: telegramLink{Status: "linked"}, peers: map[string]tg.InputPeerClass{"telegram:chat:3": &tg.InputPeerChat{ChatID: 3}}}
	for range 2 {
		state, err := c.ReadState(context.Background(), "telegram:chat:3")
		if err != nil || state.ReadOutboxMaxID != 2 || state.Members != 2 {
			t.Fatalf("Telegram read state: %#v, %v", state, err)
		}
	}
	if calls != 2 {
		t.Fatalf("Telegram read state RPC calls = %d, want 2", calls)
	}
	c.readMu.Lock()
	cached := c.readStates["telegram:chat:3"]
	cached.at = time.Now().Add(-time.Minute)
	cached.membersAt = time.Now().Add(-2 * time.Hour)
	c.readStates["telegram:chat:3"] = cached
	c.readMu.Unlock()
	for range 2 {
		if _, err := c.ReadState(context.Background(), "telegram:chat:3"); err != nil {
			t.Fatalf("Telegram refreshed read state: %v", err)
		}
	}
	if calls != 4 {
		t.Fatalf("Telegram read state RPC calls after expiry = %d, want 4", calls)
	}
}

func TestApplyTelegramReadIncomingAndUnknownMembers(t *testing.T) {
	rows := []map[string]any{
		{"MsgID": strconv.Itoa(9), "FromMe": true},
		{"MsgID": strconv.Itoa(8), "FromMe": true},
	}
	applyTelegramRead(rows, "telegram:chat:3", telegramReadState{ReadOutboxMaxID: 9})
	if rows[0]["ReadBy"] != 0 || rows[1]["ReadBy"] != 0 {
		t.Fatalf("group read count without members: %#v", rows)
	}
	applyTelegramRead(rows, "telegram:chat:3", telegramReadState{ReadOutboxMaxID: 9, Members: 1})
	if rows[0]["ReadBy"] != 0 {
		t.Fatalf("single-member group read count: %#v", rows)
	}
	applyTelegramRead(rows, "telegram:user:2", telegramReadState{ReadOutboxMaxID: 8})
	if rows[0]["ReadBy"] != 0 || rows[1]["ReadBy"] != 1 {
		t.Fatalf("direct read boundary: %#v", rows)
	}
}

package whatsapp

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestLive022Fixtures(t *testing.T) {
	chatsRaw, err := os.ReadFile("testdata/chats-0.22.json")
	if err != nil {
		t.Fatal(err)
	}
	chats, err := parseChats(chatsRaw)
	if err != nil || len(chats) != 2 {
		t.Fatalf("chats: count=%d err=%v", len(chats), err)
	}
	for _, chat := range chats {
		if chat.JID == "" || chat.LastMessageAt.IsZero() || chat.Unread == 0 {
			t.Fatalf("incomplete chat: %+v", chat)
		}
	}
	messagesRaw, err := os.ReadFile("testdata/messages-0.22.json")
	if err != nil {
		t.Fatal(err)
	}
	messages, err := parseMessages(messagesRaw)
	if err != nil || len(messages) != 2 {
		t.Fatalf("messages: count=%d err=%v", len(messages), err)
	}
	for _, message := range messages {
		if message.ID == "" || message.ChatJID == "" || message.Timestamp.IsZero() {
			t.Fatalf("incomplete message: %+v", message)
		}
	}
}

func TestListContractMissingKeys(t *testing.T) {
	for _, list := range []string{"chats", "messages"} {
		keys := []string{"jid", "last_message_ts", "unread_count"}
		if list == "messages" {
			keys = []string{"MsgID", "ChatJID", "Timestamp"}
		}
		for _, missing := range keys {
			t.Run(list+"/"+missing, func(t *testing.T) {
				row := map[string]any{}
				valid := map[string]any{}
				for _, key := range keys {
					valid[key] = nil
					if key != missing {
						row[key] = nil
					}
				}
				data, err := json.Marshal(map[string]any{"success": true, "data": []any{valid, row}})
				if err != nil {
					t.Fatal(err)
				}
				if list == "chats" {
					_, err = parseChats(data)
				} else {
					_, err = parseMessages(data)
				}
				if err == nil || !strings.Contains(err.Error(), missing) {
					t.Fatalf("missing %s must be named, got %v", missing, err)
				}
			})
		}
	}
}

func TestListContractLegacyChats(t *testing.T) {
	_, err := parseChats([]byte(`{"success":true,"data":[{"JID":"111@s.whatsapp.net","LastMessageTS":"2026-01-01T03:04:05Z","UnreadCount":2}]}`))
	if err == nil || !strings.Contains(err.Error(), "last_message_ts") {
		t.Fatalf("legacy chat keys must fail, got %v", err)
	}
}

func TestListContractCaseNullAndEmpty(t *testing.T) {
	for _, data := range []string{`[]`, `null`, `{"chats":[]}`, `[{"JiD":null,"LAST_MESSAGE_TS":null,"Unread_Count":null}]`} {
		if _, err := parseChats([]byte(`{"success":true,"data":` + data + `}`)); err != nil {
			t.Errorf("chats %s: %v", data, err)
		}
	}
	for _, data := range []string{`[]`, `null`, `{"messages":[]}`, `[{"msgid":null,"CHATJID":null,"timeSTAMP":null}]`} {
		if _, err := parseMessages([]byte(`{"success":true,"data":` + data + `}`)); err != nil {
			t.Errorf("messages %s: %v", data, err)
		}
	}
	for _, list := range []string{"chats", "messages"} {
		for _, data := range []string{`[null]`, `[{}]`, `[]`, `null`} {
			_, err := DecodeList([]byte(data), list)
			if strings.HasPrefix(data, "[") && data != "[]" {
				if err == nil {
					t.Errorf("%s %s must fail", list, data)
				}
			} else if err != nil {
				t.Errorf("%s %s: %v", list, data, err)
			}
		}
	}
}

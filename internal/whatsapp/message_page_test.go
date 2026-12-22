package whatsapp

import (
	"testing"
	"time"
)

func TestMessagesPageReadsCursorAndSync(t *testing.T) {
	c := fakeWacli(t, `{"success":true,"data":{"messages":[{"MsgID":"fixture","ChatJID":"fixture@s.whatsapp.net","MediaType":"audio","FromMe":true,"Timestamp":"2026-01-01T00:00:00Z"}],"page":{"has_more":true,"next_cursor":"opaque"},"source":{"last_sync_at":"2026-01-01T00:01:00Z"}}}`)
	page, err := c.MessagesPage("fixture@s.whatsapp.net", 50, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 1 || page.Messages[0].Account != "fixture" || !page.HasMore || page.NextCursor != "opaque" || page.LastSyncAt == nil || !page.LastSyncAt.Equal(time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)) {
		t.Fatalf("unexpected page: %+v", page)
	}
}

func TestMessagesPageFailsClosed(t *testing.T) {
	for _, payload := range []string{
		`{"success":true,"data":{"messages":[]}}`,
		`{"success":true,"data":{"messages":[],"page":{"has_more":true},"source":{}}}`,
		`{"success":true,"data":{"messages":null,"page":{"has_more":false},"source":{}}}`,
	} {
		if _, err := fakeWacli(t, payload).MessagesPage("fixture@s.whatsapp.net", 50, ""); err == nil {
			t.Error("expected incomplete page to fail")
		}
	}
}

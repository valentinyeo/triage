package main

import (
	"errors"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

type voicePages struct {
	pages map[string]whatsapp.MessagePage
	fail  bool
}

func (p voicePages) MessagesPage(_ string, _ int, cursor string) (whatsapp.MessagePage, error) {
	if p.fail {
		return whatsapp.MessagePage{}, errors.New("private detail")
	}
	page, ok := p.pages[cursor]
	if !ok {
		return whatsapp.MessagePage{}, errors.New("missing")
	}
	return page, nil
}
func TestSelectVoicesPaginatesBeforeDirectionLimit(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	msg := func(id, media string, sent bool, n int) whatsapp.Message {
		return whatsapp.Message{ID: id, ChatJID: "chat", MediaType: media, FromMe: sent, Timestamp: ts.Add(time.Duration(n) * time.Second)}
	}
	pages := voicePages{pages: map[string]whatsapp.MessagePage{
		"":     {Messages: []whatsapp.Message{msg("t", "text", false, 10), msg("a", "audio", false, 9), msg("b", "audio", true, 8)}, HasMore: true, NextCursor: "next"},
		"next": {Messages: []whatsapp.Message{msg("c", "audio", true, 7), msg("d", "audio", false, 6)}},
	}}
	got, err := selectVoiceMessages(pages, "chat", 2, "sent")
	if err != nil || len(got.Messages) != 2 || got.Messages[0].ID != "b" || got.Messages[1].ID != "c" {
		t.Fatalf("bad result: %+v %v", got, err)
	}
	both, err := selectVoiceMessages(pages, "chat", 2, "both")
	if err != nil || len(both.Messages) != 2 || both.Messages[0].ID != "a" || both.Messages[1].ID != "b" {
		t.Fatalf("bad result: %+v %v", both, err)
	}
}
func TestSelectVoicesDistinguishesEmptyAndFailure(t *testing.T) {
	empty, err := selectVoiceMessages(voicePages{pages: map[string]whatsapp.MessagePage{"": {Messages: []whatsapp.Message{}}}}, "chat", 5, "both")
	if err != nil || len(empty.Messages) != 0 {
		t.Fatal("expected confirmed empty")
	}
	if _, err = selectVoiceMessages(voicePages{fail: true}, "chat", 5, "both"); err == nil || err.Error() == "private detail" {
		t.Fatal("failure missing or leaked")
	}
}
func TestSelectVoicesFailsOnWrongChatOrRepeatingCursor(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bad := voicePages{pages: map[string]whatsapp.MessagePage{"": {Messages: []whatsapp.Message{{ID: "id", ChatJID: "other", Timestamp: ts}}}}}
	if _, err := selectVoiceMessages(bad, "chat", 5, "both"); err == nil {
		t.Fatal("cross-chat accepted")
	}
	loop := voicePages{pages: map[string]whatsapp.MessagePage{"": {HasMore: true, NextCursor: "x"}, "x": {HasMore: true, NextCursor: "x"}}}
	if _, err := selectVoiceMessages(loop, "chat", 5, "both"); err == nil {
		t.Fatal("loop accepted")
	}
}

func TestSelectVoicesIncludesReceivedAndSkipsDeleted(t *testing.T) {
	now := time.Now()
	p := voicePages{pages: map[string]whatsapp.MessagePage{"": {Messages: []whatsapp.Message{
		{ID: "a", ChatJID: "chat", MediaType: "audio", FromMe: true, Timestamp: now},
		{ID: "b", ChatJID: "chat", MediaType: "audio", FromMe: false, Timestamp: now.Add(-time.Second)},
		{ID: "c", ChatJID: "chat", MediaType: "audio", Revoked: true, Timestamp: now.Add(-2 * time.Second)},
	}}}}
	v, err := selectVoiceMessages(p, "chat", 5, "both")
	if err != nil || len(v.Messages) != 2 || !v.Messages[0].FromMe || v.Messages[1].FromMe {
		t.Fatal("direction or deleted filtering incorrect")
	}
	v, err = selectVoiceMessages(p, "chat", 5, "received")
	if err != nil || len(v.Messages) != 1 || v.Messages[0].ID != "b" {
		t.Fatal("received filter incorrect")
	}
}

package main

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"testing"
	"time"
)

func TestSlackMarkReadPreservesThreadHistory(t *testing.T) {
	for _, tc := range []struct {
		name       string
		messageID  string
		invalidate bool
	}{
		{name: "explicit", messageID: "1700000003.000003"},
		{name: "implicit"},
		{name: "old eviction negative control", messageID: "1700000003.000003", invalidate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f := newFixtureHub(t)
			f.historyBody = `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"parent","reply_count":2,"latest_reply":"1700000003.000003"}]}`
			f.repliesPages = map[string]string{
				"":      `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"parent","reply_count":2,"latest_reply":"1700000003.000003"},{"ts":"1700000002.000002","thread_ts":"1700000001.000001","user":"SELF","text":"first"}],"response_metadata":{"next_cursor":"page2"}}`,
				"page2": `{"ok":true,"messages":[{"ts":"1700000003.000003","thread_ts":"1700000001.000001","user":"U1","text":"second","files":[{"name":"image.png","mimetype":"image/png","size":42}]}]}`,
			}
			path := "messages?chat=" + url.QueryEscape(slackChat) + "&limit=80"
			before := decodeRows(t, request(h, http.MethodGet, path, ""))
			if len(before) != 3 || before[0]["MsgID"] != "1700000003.000003" || before[1]["MsgID"] != "1700000002.000002" || before[2]["MsgID"] != "1700000001.000001" || before[0]["quoted_msg_id"] != "1700000001.000001" || before[0]["DisplayText"] != "> parent\nsecond" || before[0]["MediaType"] != "image" || before[0]["Filename"] != "image.png" {
				t.Fatalf("unexpected ordered rows: %#v", before)
			}
			chats := decodeRows(t, request(h, http.MethodGet, "chats?chat="+url.QueryEscape(slackChat), ""))
			if len(chats) == 0 || chats[0]["jid"] != slackChat || chats[0]["unread_count"] != float64(2) {
				t.Fatalf("initial unread: %#v", chats)
			}
			f.mu.Lock()
			f.unread = 0
			f.mu.Unlock()
			body := `{"chat":"` + slackChat + `","message_id":"` + tc.messageID + `"}`
			if w := request(h, http.MethodPost, "mark-read", body); w.Code != http.StatusOK {
				t.Fatalf("mark-read status: %d", w.Code)
			}
			if tc.invalidate {
				h.teams["TTESTA"].invalidate("C1")
			}
			after := decodeRows(t, request(h, http.MethodGet, path, ""))
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("rows changed: before %#v; after %#v", before, after)
			}
			chats = decodeRows(t, request(h, http.MethodGet, "chats?chat="+url.QueryEscape(slackChat), ""))
			if len(chats) == 0 || chats[0]["jid"] != slackChat || chats[0]["unread_count"] != float64(0) {
				t.Fatalf("unread after mark: %#v", chats)
			}
			key := cacheKey("message.thread", url.Values{"channel": {"C1"}, "ts": {"1700000003.000003"}})
			if parent, ok := h.teams["TTESTA"].cache.stale(key); !ok || string(parent) != "1700000001.000001" {
				t.Fatalf("reply media parent: %q, %v", parent, ok)
			}
			h.events.mu.Lock()
			events := append([]sseEvent(nil), h.events.ring...)
			h.events.mu.Unlock()
			if len(events) != 1 || events[0].Kind != "read" || events[0].Chat != slackChat {
				t.Fatalf("read event: %#v", events)
			}
			f.mu.Lock()
			calls := f.calls[repliesMethod]
			f.mu.Unlock()
			want := 2
			if tc.invalidate {
				want = 4
			}
			if calls != want {
				t.Fatalf("reply page calls after mark-read = %d, want %d", calls, want)
			}
			if tc.invalidate {
				return
			}
			team := h.teams["TTESTA"]
			team.cache.mu.Lock()
			for _, entry := range team.cache.m {
				entry.at = time.Now().Add(-time.Minute)
			}
			team.cache.mu.Unlock()
			afterExpiry := decodeRows(t, request(h, http.MethodGet, path, ""))
			if !reflect.DeepEqual(before, afterExpiry) {
				t.Fatalf("rows changed after history expiry: %#v", afterExpiry)
			}
			f.mu.Lock()
			calls = f.calls[repliesMethod]
			f.mu.Unlock()
			if calls != 2 {
				t.Fatalf("reply page calls after raw expiry = %d, want 2", calls)
			}
		})
	}
}

func TestSlackFailedMarkReadHasNoReadEvent(t *testing.T) {
	h, f := newFixtureHub(t)
	f.unsupportedMark = true
	if w := request(h, http.MethodPost, "mark-read", `{"chat":"slack:TTESTA:C1","message_id":"1700000002.000002"}`); w.Code != http.StatusBadGateway {
		t.Fatalf("failed mark status: %d", w.Code)
	}
	h.events.mu.Lock()
	defer h.events.mu.Unlock()
	if len(h.events.ring) != 0 {
		t.Fatalf("failed mark emitted events: %#v", h.events.ring)
	}
}

func TestSlackReadCacheIsolationAndMessageWrites(t *testing.T) {
	for _, action := range []string{"mark-read", "send", "react"} {
		t.Run(action, func(t *testing.T) {
			h, f := newFixtureHub(t)
			f.historyBody = `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"parent","reply_count":1,"latest_reply":"1700000002.000002"}]}`
			f.repliesBody = `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"parent"},{"ts":"1700000002.000002","thread_ts":"1700000001.000001","user":"U1","text":"reply"}]}`
			original := h.teams["TTESTA"]
			other := newSlackTeam("TTESTB", original.workspace, original.cookie)
			other.apiBase, other.client, other.limit = original.apiBase, original.client, newLimiter(0)
			h.teams["TTESTB"] = other
			h.teamIDs = append(h.teamIDs, "TTESTB")
			paths := []string{
				"messages?chat=slack:TTESTA:C1",
				"messages?chat=slack:TTESTA:C2",
				"messages?chat=slack:TTESTB:C1",
				"messages?chat=slack:TTESTA:C1&before=" + url.QueryEscape("1700000004.000004:2023-11-14T22:13:24.000004Z"),
			}
			for _, path := range paths {
				decodeRows(t, request(h, http.MethodGet, path, ""))
			}
			bodies := map[string]string{
				"mark-read": `{"chat":"slack:TTESTA:C1","message_id":"1700000002.000002"}`,
				"send":      `{"chat":"slack:TTESTA:C1","client_id":"send-cache","text":"hello"}`,
				"react":     `{"chat":"slack:TTESTA:C1","client_id":"react-cache","msg":"1700000001.000001","emoji":"eyes"}`,
			}
			if w := request(h, http.MethodPost, action, bodies[action]); w.Code != http.StatusOK {
				t.Fatalf("%s status %d", action, w.Code)
			}
			for _, path := range paths {
				decodeRows(t, request(h, http.MethodGet, path, ""))
			}
			f.mu.Lock()
			calls := f.calls[repliesMethod]
			f.mu.Unlock()
			want := 4
			if action != "mark-read" {
				want = 6
			}
			if calls != want {
				t.Fatalf("%s reply calls = %d, want %d", action, calls, want)
			}
		})
	}
}

func TestSlackMarkReadThenChangedThreadFetchesEveryPage(t *testing.T) {
	h, f := newFixtureHub(t)
	f.historyBody = `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"parent","reply_count":1,"latest_reply":"1700000002.000002"}]}`
	f.repliesPages = map[string]string{
		"":      `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"parent"}],"response_metadata":{"next_cursor":"page2"}}`,
		"page2": `{"ok":true,"messages":[{"ts":"1700000002.000002","thread_ts":"1700000001.000001","user":"U1","text":"first"}]}`,
	}
	h.pollSlack(context.Background())
	path := "messages?chat=" + url.QueryEscape(slackChat)
	decodeRows(t, request(h, http.MethodGet, path, ""))
	if w := request(h, http.MethodPost, "mark-read", `{"chat":"slack:TTESTA:C1","message_id":"1700000002.000002"}`); w.Code != http.StatusOK {
		t.Fatalf("mark status: %d", w.Code)
	}
	f.mu.Lock()
	f.latest = "1700000003.000003"
	f.historyBody = `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"parent","reply_count":2,"latest_reply":"1700000003.000003"}]}`
	f.repliesPages["page2"] = `{"ok":true,"messages":[{"ts":"1700000002.000002","thread_ts":"1700000001.000001","user":"U1","text":"first"},{"ts":"1700000003.000003","thread_ts":"1700000001.000001","user":"U1","text":"second"}]}`
	f.mu.Unlock()
	h.pollSlack(context.Background())
	rows := decodeRows(t, request(h, http.MethodGet, path, ""))
	if len(rows) != 3 || rows[0]["MsgID"] != "1700000003.000003" || rows[1]["MsgID"] != "1700000002.000002" {
		t.Fatalf("updated thread: %#v", rows)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls[repliesMethod] != 4 {
		t.Fatalf("updated reply pages = %d, want 4", f.calls[repliesMethod])
	}
}

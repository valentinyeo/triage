package main

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

func threadedHistory(latest map[string]string) string {
	body := `{"ok":true,"messages":[`
	for i, ts := range []string{"1700000003.000003", "1700000002.000002", "1700000001.000001"} {
		if i > 0 {
			body += ","
		}
		body += `{"ts":"` + ts + `","user":"U1","text":"parent","reply_count":2,"latest_reply":"` + latest[ts] + `"}`
	}
	return body + `]}`
}

func expireHistory(h *hub) {
	team := h.teams["TTESTA"]
	team.cache.mu.Lock()
	for _, entry := range team.cache.m {
		entry.at = time.Now().Add(-defaultCacheTTL - time.Second)
	}
	team.cache.mu.Unlock()
}

func TestIGSH958ThreadRepliesSurviveHistoryExpiry(t *testing.T) {
	h, f := newFixtureHub(t)
	latest := map[string]string{"1700000003.000003": "1700000003.500000", "1700000002.000002": "1700000002.500000", "1700000001.000001": "1700000001.500000"}
	f.mu.Lock()
	f.historyBody = threadedHistory(latest)
	f.mu.Unlock()
	path := "messages?chat=" + url.QueryEscape(slackChat) + "&limit=80"
	decodeRows(t, request(h, "GET", path, ""))
	f.mu.Lock()
	first := f.calls[repliesMethod]
	f.mu.Unlock()
	if first != 3 {
		t.Fatalf("first read fetched %d thread replies, want 3", first)
	}
	expireHistory(h)
	decodeRows(t, request(h, "GET", path, ""))
	f.mu.Lock()
	histories, second := f.calls[historyMethod], f.calls[repliesMethod]
	f.mu.Unlock()
	if histories != 2 || second != 3 {
		t.Fatalf("after history expiry history=%d replies=%d, want history=2 replies=3", histories, second)
	}
}

func TestIGSH958ChangedThreadIsFetchedAgain(t *testing.T) {
	h, f := newFixtureHub(t)
	latest := map[string]string{"1700000003.000003": "1700000003.500000", "1700000002.000002": "1700000002.500000", "1700000001.000001": "1700000001.500000"}
	f.mu.Lock()
	f.historyBody = threadedHistory(latest)
	f.mu.Unlock()
	path := "messages?chat=" + url.QueryEscape(slackChat) + "&limit=80"
	decodeRows(t, request(h, "GET", path, ""))
	latest["1700000002.000002"] = "1700000002.900000"
	f.mu.Lock()
	f.historyBody = threadedHistory(latest)
	f.mu.Unlock()
	expireHistory(h)
	decodeRows(t, request(h, "GET", path, ""))
	f.mu.Lock()
	replies := f.calls[repliesMethod]
	f.mu.Unlock()
	if replies != 4 {
		t.Fatalf("replies calls=%d, want 4 (only the changed thread fetched again)", replies)
	}
}

func TestIGSH958ParentStaysFreshWhenRepliesAreKept(t *testing.T) {
	h, f := newFixtureHub(t)
	latest := map[string]string{"1700000003.000003": "1700000003.500000", "1700000002.000002": "1700000002.500000", "1700000001.000001": "1700000001.500000"}
	f.mu.Lock()
	f.historyBody = threadedHistory(latest)
	f.mu.Unlock()
	path := "messages?chat=" + url.QueryEscape(slackChat) + "&limit=80"
	decodeRows(t, request(h, "GET", path, ""))
	f.mu.Lock()
	f.historyBody = threadedHistory(latest)
	f.historyBody = strings.Replace(f.historyBody, `"text":"parent"`, `"text":"edited parent"`, 1)
	f.mu.Unlock()
	expireHistory(h)
	rows := decodeRows(t, request(h, "GET", path, ""))
	found := false
	for _, row := range rows {
		if row["DisplayText"] == "edited parent" {
			found = true
		}
	}
	if !found {
		t.Fatal("edited parent message was replaced by the kept copy")
	}
}

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/valentin-yeo/triage/internal/slack"
)

const waChat = "personal:fixture@s.whatsapp.net"

type waChatsFixture struct {
	hits  atomic.Int64
	mu    sync.Mutex
	query url.Values
}

func (f *waChatsFixture) lastQuery() url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.query
}

func attachWAChats(t *testing.T, h *hub, status int) *waChatsFixture {
	t.Helper()
	f := &waChatsFixture{}
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		f.mu.Lock()
		f.query = r.URL.Query()
		f.mu.Unlock()
		if r.URL.Path != "/v1/chats" {
			t.Errorf("wa-bridge path %s", r.URL.Path)
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		io.WriteString(w, `[{"jid":"`+waChat+`","name":"Fixture WA","last_message_ts":"2023-11-14T22:13:20Z"}]`)
	})
	return f
}

func failingSlackTeam(t *testing.T, id string) (*slackTeam, *atomic.Int64) {
	t.Helper()
	hits := &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.WriteString(w, `{"ok":false,"error":"invalid_auth"}`)
	}))
	t.Cleanup(srv.Close)
	team := newSlackTeam(id, slack.WorkspaceToken{XOXC: "fixture-token-" + id}, "fixture-cookie-"+id)
	team.apiBase = srv.URL + "/api/"
	team.client = srv.Client()
	team.limit = newLimiter(0)
	return team, hits
}

func addFailingSlackTeam(t *testing.T, h *hub, id string) *atomic.Int64 {
	t.Helper()
	team, hits := failingSlackTeam(t, id)
	h.teams[id] = team
	h.teamIDs = append(h.teamIDs, id)
	return hits
}

func slackCalls(f *slackFixture) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		n += c
	}
	return n
}

func requireError(t *testing.T, w *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if w.Code != status || strings.TrimSpace(w.Body.String()) != body {
		t.Fatalf("got %d %q, want %d %q", w.Code, w.Body.String(), status, body)
	}
}

func TestChatsProviderWhatsAppSkipsSlack(t *testing.T) {
	for _, tc := range []struct{ name, provider string }{
		{"lower", "whatsapp"},
		{"mixed case padded", url.QueryEscape(" WhatsApp ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHub(testKey)
			wa := attachWAChats(t, h, http.StatusOK)
			first := addFailingSlackTeam(t, h, "TFAILA")
			second := addFailingSlackTeam(t, h, "TFAILB")
			rows := decodeRows(t, request(h, "GET", "chats?archived=false&limit=50&provider="+tc.provider, ""))
			if len(rows) != 1 || rows[0]["jid"] != waChat || rows[0]["provider"] != "whatsapp" {
				t.Fatalf("rows %#v", rows)
			}
			if wa.hits.Load() != 1 {
				t.Fatalf("wa-bridge hits %d", wa.hits.Load())
			}
			if n := first.Load() + second.Load(); n != 0 {
				t.Fatalf("Slack called %d times for provider=whatsapp", n)
			}
			q := wa.lastQuery()
			if q.Has("provider") || q.Get("archived") != "false" || q.Get("limit") != "50" {
				t.Fatalf("wa-bridge query %v", q)
			}
		})
	}
}

func TestChatsProviderSlackSkipsWhatsApp(t *testing.T) {
	h, f := newFixtureHub(t)
	wa := attachWAChats(t, h, http.StatusOK)
	rows := decodeRows(t, request(h, "GET", "chats?archived=false&provider=slack", ""))
	if len(rows) == 0 {
		t.Fatal("missing Slack chats")
	}
	for _, row := range rows {
		if row["provider"] != "slack" {
			t.Fatalf("non-Slack row %#v", row)
		}
	}
	if wa.hits.Load() != 0 {
		t.Fatalf("wa-bridge called %d times for provider=slack", wa.hits.Load())
	}
	if slackCalls(f) == 0 {
		t.Fatal("Slack not called")
	}
}

func TestChatsProviderWithoutSourceSkipsOthers(t *testing.T) {
	for _, provider := range []string{"signal", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			h, f := newFixtureHub(t)
			wa := attachWAChats(t, h, http.StatusOK)
			if w := request(h, "GET", "chats?provider="+provider, ""); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
				t.Fatalf("got %d %q", w.Code, w.Body.String())
			}
			if wa.hits.Load() != 0 || slackCalls(f) != 0 {
				t.Fatalf("provider=%s called wa-bridge %d and Slack %d times", provider, wa.hits.Load(), slackCalls(f))
			}
		})
	}
}

func TestChatsIsolateFailingSlackTeam(t *testing.T) {
	h, _ := newFixtureHub(t)
	h.teamIDs = nil
	failing := addFailingSlackTeam(t, h, "TFAIL")
	h.teamIDs = append(h.teamIDs, "TTESTA")
	attachWAChats(t, h, http.StatusOK)
	rows := decodeRows(t, request(h, "GET", "chats?archived=false", ""))
	ids := map[string]bool{}
	for _, row := range rows {
		id, _ := row["jid"].(string)
		if strings.HasPrefix(id, "slack:TFAIL:") {
			t.Fatalf("row from failing team %#v", row)
		}
		ids[id] = true
	}
	if !ids[slackChat] || !ids[waChat] {
		t.Fatalf("healthy chats missing: %v", ids)
	}
	if failing.Load() == 0 {
		t.Fatal("failing team not attempted")
	}
}

func TestChatsIsolateFailingWhatsApp(t *testing.T) {
	h, _ := newFixtureHub(t)
	attachWAChats(t, h, http.StatusInternalServerError)
	rows := decodeRows(t, request(h, "GET", "chats?archived=false", ""))
	if len(rows) == 0 {
		t.Fatal("missing Slack chats")
	}
	for _, row := range rows {
		if row["provider"] != "slack" {
			t.Fatalf("unexpected row %#v", row)
		}
	}
}

func TestChatsAllSourcesFail(t *testing.T) {
	t.Run("all providers", func(t *testing.T) {
		h := newHub(testKey)
		wa := attachWAChats(t, h, http.StatusInternalServerError)
		slackHits := addFailingSlackTeam(t, h, "TFAIL")
		w := request(h, "GET", "chats", "")
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"error":`) {
			t.Fatalf("got %d %q", w.Code, w.Body.String())
		}
		if wa.hits.Load() != 1 || slackHits.Load() == 0 {
			t.Fatalf("sources not all attempted: wa=%d slack=%d", wa.hits.Load(), slackHits.Load())
		}
	})
	t.Run("every Slack team", func(t *testing.T) {
		h := newHub(testKey)
		attachWAChats(t, h, http.StatusOK)
		addFailingSlackTeam(t, h, "TFAILA")
		addFailingSlackTeam(t, h, "TFAILB")
		requireError(t, request(h, "GET", "chats?provider=slack", ""), http.StatusBadGateway, `{"error":"Slack chats unavailable"}`)
	})
}

func TestChatsProviderWhatsAppFails(t *testing.T) {
	h, f := newFixtureHub(t)
	attachWAChats(t, h, http.StatusInternalServerError)
	requireError(t, request(h, "GET", "chats?provider=whatsapp", ""), http.StatusBadGateway, `{"error":"WhatsApp chats unavailable"}`)
	if n := slackCalls(f); n != 0 {
		t.Fatalf("Slack called %d times for provider=whatsapp", n)
	}
}

func TestChatsUnknownProvider(t *testing.T) {
	h, f := newFixtureHub(t)
	wa := attachWAChats(t, h, http.StatusOK)
	requireError(t, request(h, "GET", "chats?provider=bogus", ""), http.StatusBadRequest, `{"error":"unknown provider"}`)
	if wa.hits.Load() != 0 || slackCalls(f) != 0 {
		t.Fatalf("unknown provider reached upstreams: wa=%d slack=%d", wa.hits.Load(), slackCalls(f))
	}
}

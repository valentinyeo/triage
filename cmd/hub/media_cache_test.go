package main

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSlackMediaMetadataFromList(t *testing.T) {
	for _, kind := range []string{"file", "attachment", "reply"} {
		t.Run(kind, func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			team := h.teams["TTESTA"]
			team.images = team.client
			f.imageBody = "fixture-image"
			f.imageType = "image/png"
			media := `"attachments":[{"image_url":"https://icons.slack-edge.com/fixture.png"}]`
			if kind != "attachment" {
				media = `"files":[{"name":"fixture.png","mimetype":"image/png","size":13,"url_private_download":"https://files.slack.com/fixture.png"}]`
				f.imageAuth, f.imageCookie = "Bearer fixture-token-a", "d=fixture-cookie-override"
			}
			var messages []string
			for i := 2; i < 12; i++ {
				thread := ""
				if kind == "reply" {
					thread = `"thread_ts":"1700000001.000001",`
				}
				messages = append(messages, fmt.Sprintf(`{"ts":"17000000%02d.000002",%s%s}`, i, thread, media))
			}
			f.historyBody = `{"ok":true,"messages":[` + strings.Join(messages, ",") + `]}`
			if kind == "reply" {
				f.repliesBody = f.historyBody
				f.historyBody = `{"ok":true,"messages":[{"ts":"1700000001.000001","reply_count":10,"latest_reply":"1700000011.000002"}]}`
			}
			decodeRows(t, request(h, http.MethodGet, "messages?chat="+url.QueryEscape(slackChat), ""))
			f.mu.Lock()
			historyCalls, replyCalls := f.calls[historyMethod], f.calls[repliesMethod]
			f.historyBody, f.repliesBody, f.rateHistory = "", "", true
			f.mu.Unlock()
			team.mu.Lock()
			team.retryUntil[historyMethod] = time.Now().Add(time.Minute)
			team.retryUntil[repliesMethod] = time.Now().Add(time.Minute)
			team.mu.Unlock()
			for i := 2; i < 12; i++ {
				path := fmt.Sprintf("media/%s/17000000%02d.000002", slackChat, i)
				w := request(h, http.MethodGet, path, "")
				if w.Code != http.StatusOK || w.Body.String() != "fixture-image" {
					t.Fatalf("image %d: status=%d body=%q", i, w.Code, w.Body.String())
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.calls[historyMethod] != historyCalls || f.calls[repliesMethod] != replyCalls || len(f.imagePaths) != 10 {
				t.Fatalf("unexpected calls: history=%d replies=%d downloads=%d", f.calls[historyMethod], f.calls[repliesMethod], len(f.imagePaths))
			}
		})
	}
}

func TestSlackMediaMetadataLifetimeAndIsolation(t *testing.T) {
	for _, scenario := range []string{"expiry", "eviction", "channel", "team", "removed", "fallback"} {
		t.Run(scenario, func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			team := h.teams["TTESTA"]
			f.historyBody = `{"ok":true,"messages":[{"ts":"1700000002.000002","text":"private-text-canary","files":[{"name":"fixture.png","mimetype":"image/png","url_private_download":"https://files.slack.com/fixture.png"}]}]}`
			f.imageAuth, f.imageCookie = "Bearer fixture-token-a", "d=fixture-cookie-override"
			if scenario == "eviction" {
				team.mediaCache.max = 1
			}
			decodeRows(t, request(h, http.MethodGet, "messages?chat="+url.QueryEscape(slackChat), ""))
			key := cacheKey("media.message", url.Values{"channel": {"C1"}, "ts": {"1700000002.000002"}})
			kept, ok := team.mediaCache.fresh(key)
			if !ok || strings.Contains(string(kept), "private-text-canary") {
				t.Fatal("media metadata missing or retains message text")
			}
			chat := slackChat
			wantCalls, wantStatus := 2, http.StatusOK
			switch scenario {
			case "expiry":
				team.mediaCache.mu.Lock()
				team.mediaCache.m[key].at = time.Now().Add(-mediaCacheTTL - time.Second)
				team.mediaCache.mu.Unlock()
			case "eviction":
				team.mediaCache.put("other", []byte("fixture"))
			case "channel":
				chat = "slack:TTESTA:C2"
			case "team":
				second := newSlackTeam("TTESTB", team.workspace, team.cookie)
				second.apiBase, second.client, second.limit = team.apiBase, team.client, newLimiter(0)
				h.teams["TTESTB"] = second
				chat = "slack:TTESTB:C1"
			case "removed":
				f.historyBody = `{"ok":true,"messages":[{"ts":"1700000002.000002"}]}`
				team.cache.invalidateChannel("C1")
				decodeRows(t, request(h, http.MethodGet, "messages?chat="+url.QueryEscape(slackChat), ""))
				wantStatus = http.StatusNotFound
			case "fallback":
				chat = "slack:TTESTA:C2"
			}
			w := request(h, http.MethodGet, "media/"+chat+"/1700000002.000002", "")
			if w.Code != wantStatus {
				t.Fatalf("status=%d want=%d", w.Code, wantStatus)
			}
			if scenario == "fallback" {
				team.cache.invalidateChannel("C2")
				f.historyBody, f.rateHistory = "", true
				if w := request(h, http.MethodGet, "media/"+chat+"/1700000002.000002", ""); w.Code != http.StatusOK {
					t.Fatalf("fallback metadata was not retained: status=%d", w.Code)
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.calls[historyMethod] != wantCalls {
				t.Fatalf("history calls=%d want=%d", f.calls[historyMethod], wantCalls)
			}
		})
	}
}

func TestSlackMediaRateLimit(t *testing.T) {
	h, f := newWorkspaceIconHub(t)
	f.rateHistory = true
	for range 2 {
		w := request(h, http.MethodGet, "media/"+slackChat+"/1700000002.000002", "")
		retry, err := strconv.Atoi(w.Header().Get("Retry-After"))
		if w.Code != http.StatusTooManyRequests || err != nil || retry < 1 || retry > 60 {
			t.Fatalf("status=%d retry=%q", w.Code, w.Header().Get("Retry-After"))
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls[historyMethod] != 1 {
		t.Fatalf("rate-limited history calls=%d", f.calls[historyMethod])
	}
}

func TestSlackMediaRateLimitedDownload(t *testing.T) {
	for _, kind := range []string{"file", "attachment"} {
		t.Run(kind, func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			h.teams["TTESTA"].images = h.teams["TTESTA"].client
			media := `"attachments":[{"image_url":"https://icons.slack-edge.com/fixture.png"}]`
			if kind == "file" {
				media = `"files":[{"name":"fixture.png","mimetype":"image/png","url_private_download":"https://files.slack.com/fixture.png"}]`
				f.imageAuth, f.imageCookie = "Bearer fixture-token-a", "d=fixture-cookie-override"
			}
			f.historyBody = `{"ok":true,"messages":[{"ts":"1700000002.000002",` + media + `}]}`
			f.imageStatus, f.imageRetryAfter = http.StatusTooManyRequests, "37"
			w := request(h, http.MethodGet, "media/"+slackChat+"/1700000002.000002", "")
			if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "37" {
				t.Fatalf("status=%d retry=%q", w.Code, w.Header().Get("Retry-After"))
			}
		})
	}
}

func TestWAChannelMediaGone(t *testing.T) {
	for _, chat := range []string{"personal:123@newsletter", "personal/123@newsletter"} {
		t.Run(chat, func(t *testing.T) {
			h, _ := newFixtureHub(t)
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(http.StatusAccepted)
			}))
			defer srv.Close()
			h.waURL, _ = url.Parse(srv.URL)
			h.waClient = srv.Client()
			start := time.Now()
			w := request(h, http.MethodGet, "media/"+chat+"/fixture-message", "")
			if w.Code != http.StatusGone || calls != 0 {
				t.Fatalf("status=%d bridge calls=%d elapsed=%s", w.Code, calls, time.Since(start))
			}
		})
	}
}

func TestMediaProviderLog(t *testing.T) {
	h, _ := newFixtureHub(t)
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	for _, chat := range []string{slackChat, "signal:private-canary", "telegram:private-canary", "personal:private-canary@newsletter"} {
		request(h, http.MethodGet, "media/"+chat+"/private-message-canary", "")
	}
	for _, provider := range []string{"slack", "signal", "telegram", "whatsapp"} {
		if !strings.Contains(output.String(), "provider="+provider) {
			t.Fatalf("missing provider=%s", provider)
		}
	}
	for _, secret := range []string{slackChat, "private-canary", "private-message-canary", "fixture-token-a"} {
		if strings.Contains(output.String(), secret) {
			t.Fatalf("media log leaked %q", secret)
		}
	}
}

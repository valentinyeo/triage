package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSlackTimingCacheAndPrivacy(t *testing.T) {
	h, _ := newFixtureHub(t)
	team := h.teams["TTESTA"]
	s := &requestTiming{methods: map[string]methodTiming{}}
	ctx := context.WithValue(context.Background(), timingKey{}, s)
	form := url.Values{"channel": {"private-channel-canary"}, "secret": {"private-token-canary"}}
	var out map[string]any
	if err := team.call(ctx, historyMethod, form, true, &out); err != nil {
		t.Fatal(err)
	}
	if err := team.call(ctx, historyMethod, form, true, &out); err != nil {
		t.Fatal(err)
	}
	team.mu.Lock()
	team.retryUntil[historyMethod] = time.Now().Add(time.Minute)
	team.mu.Unlock()
	team.cache.mu.Lock()
	team.cache.m[cacheKey(historyMethod, form)].at = time.Now().Add(-time.Hour)
	team.cache.mu.Unlock()
	if err := team.call(ctx, historyMethod, form, true, &out); err != nil {
		t.Fatal(err)
	}
	v := s.methods[historyMethod]
	if v.calls != 3 || v.attempts != 1 || v.miss != 1 || v.fresh != 1 || v.stale != 1 || v.network <= 0 {
		t.Fatalf("unexpected timing: %+v", v)
	}
	s.add("secret-method-canary", "bypass", true, 3*time.Millisecond, 4*time.Millisecond)
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	s.log("messages", time.Second)
	logged := output.String()
	for _, secret := range []string{"private-channel-canary", "private-token-canary", "secret-method-canary", "fixture-token-a", "fixture-cookie-override", team.apiBase} {
		if strings.Contains(logged, secret) {
			t.Fatalf("timing leaked %q", secret)
		}
	}
	for _, expected := range []string{"route=messages", "conversations.history:3/1/1/1/1/0/0/", "other:1/1/0/0/0/1/0/3/4"} {
		if !strings.Contains(logged, expected) {
			t.Fatalf("missing %q in %q", expected, logged)
		}
	}
}

func TestSlackTimingLimiterAndRateLimit(t *testing.T) {
	h, fixture := newFixtureHub(t)
	team := h.teams["TTESTA"]
	team.limit = newLimiter(100)
	team.limit.m[historyMethod] = &tokenBucket{tokens: 0, last: time.Now()}
	fixture.rateHistory = true
	s := &requestTiming{methods: map[string]methodTiming{}}
	ctx := context.WithValue(context.Background(), timingKey{}, s)
	var out map[string]any
	if err := team.call(ctx, historyMethod, nil, false, &out); err != errRate {
		t.Fatalf("expected rate limit, got %v", err)
	}
	v := s.methods[historyMethod]
	if v.calls != 1 || v.attempts != 1 || v.bypass != 1 || v.wait < time.Millisecond || v.network <= 0 {
		t.Fatalf("unexpected timing: %+v", v)
	}
	if err := team.call(ctx, historyMethod, nil, false, &out); err != errRate {
		t.Fatalf("expected suppressed rate limit, got %v", err)
	}
	if s.methods[historyMethod].calls != 2 || s.methods[historyMethod].attempts != 1 {
		t.Fatal("suppressed call missing")
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.calls[historyMethod] != 1 {
		t.Fatalf("rate limit made %d upstream calls", fixture.calls[historyMethod])
	}
}

type delayedTimingBody struct {
	io.ReadCloser
	delayed bool
}

func (b *delayedTimingBody) Read(p []byte) (int, error) {
	if !b.delayed {
		b.delayed = true
		time.Sleep(1100 * time.Millisecond)
	}
	return b.ReadCloser.Read(p)
}

type delayedTimingTransport struct {
	base   http.RoundTripper
	method string
}

func (t delayedTimingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err == nil && strings.HasSuffix(r.URL.Path, "/"+t.method) {
		resp.Body = &delayedTimingBody{ReadCloser: resp.Body}
	}
	return resp, err
}

func TestSlackTimingCapturesRareSlowRequest(t *testing.T) {
	h, _ := newFixtureHub(t)
	team := h.teams["TTESTA"]
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	path := "messages?chat=" + url.QueryEscape(slackChat) + "&private=canary-query"
	for i := 0; i < 9; i++ {
		if w := request(h, http.MethodGet, path, ""); w.Code != http.StatusOK {
			t.Fatalf("warm request status %d", w.Code)
		}
	}
	output.Reset()
	team.cache = newRespCache(defaultCacheTTL, defaultCacheMax)
	team.client.Transport = delayedTimingTransport{base: team.client.Transport, method: historyMethod}
	if w := request(h, http.MethodGet, path, ""); w.Code != http.StatusOK {
		t.Fatalf("slow request status %d", w.Code)
	}
	logged := output.String()
	if strings.Count(logged, "slack_timing ") != 1 || !strings.Contains(logged, "route=messages") {
		t.Fatalf("slow request timing missing or duplicated: %q", logged)
	}
	matches := regexp.MustCompile(`conversations\.history:([0-9/]+)`).FindStringSubmatch(logged)
	if len(matches) != 2 {
		t.Fatalf("history timing missing: %q", logged)
	}
	fields := strings.Split(matches[1], "/")
	if len(fields) != 9 || fields[1] != "1" {
		t.Fatalf("bad history timing %q", matches[1])
	}
	network, err := strconv.ParseInt(fields[8], 10, 64)
	if err != nil || network < 1000 {
		t.Fatalf("body read missing from network time: %q", matches[1])
	}
	for _, secret := range []string{slackChat, "canary-query", "fixture-token-a", "fixture-cookie-override"} {
		if strings.Contains(logged, secret) {
			t.Fatalf("request log leaked %q", secret)
		}
	}
}

func TestSlackTimingStaleAfter429AndSuppression(t *testing.T) {
	h, fixture := newFixtureHub(t)
	team := h.teams["TTESTA"]
	s := &requestTiming{methods: map[string]methodTiming{}}
	ctx := context.WithValue(context.Background(), timingKey{}, s)
	form := url.Values{"channel": {"private-channel-canary"}}
	var out map[string]any
	if err := team.call(ctx, historyMethod, form, true, &out); err != nil {
		t.Fatal(err)
	}
	team.cache.mu.Lock()
	team.cache.m[cacheKey(historyMethod, form)].at = time.Now().Add(-time.Hour)
	team.cache.mu.Unlock()
	fixture.mu.Lock()
	fixture.rateHistory = true
	fixture.mu.Unlock()
	if err := team.call(ctx, historyMethod, form, true, &out); err != nil {
		t.Fatal(err)
	}
	if err := team.call(ctx, historyMethod, form, true, &out); err != nil {
		t.Fatal(err)
	}
	if err := team.call(ctx, historyMethod, url.Values{"channel": {"missing"}}, true, &out); err != errRate {
		t.Fatalf("expected suppressed miss: %v", err)
	}
	v := s.methods[historyMethod]
	if v.calls != 4 || v.attempts != 2 || v.stale != 2 || v.miss != 2 {
		t.Fatalf("unexpected timing: %+v", v)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.calls[historyMethod] != 2 {
		t.Fatalf("upstream calls: %d", fixture.calls[historyMethod])
	}
}

func TestSlackTimingMarkReadAndUnauthorized(t *testing.T) {
	h, _ := newFixtureHub(t)
	team := h.teams["TTESTA"]
	team.client.Transport = delayedTimingTransport{base: team.client.Transport, method: "conversations.mark"}
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	r := httptest.NewRequest(http.MethodPost, "/v1/wazig/mark-read?route-query-canary=secret", strings.NewReader(`{"chat":"slack:TTESTA:C1","message_id":"1700000002.000002"}`))
	r.Header.Set("Authorization", "Bearer "+testKey)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("mark-read status %d", w.Code)
	}
	logged := output.String()
	if !strings.Contains(logged, "slack_timing route=mark-read") || strings.Contains(logged, "route-query-canary") || strings.Contains(logged, slackChat) {
		t.Fatalf("bad mark-read timing: %q", logged)
	}
	output.Reset()
	r = httptest.NewRequest(http.MethodGet, "/v1/wazig/messages?chat=private-canary", nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized || strings.Contains(output.String(), "slack_timing") {
		t.Fatalf("unauthorized timing: %d %q", w.Code, output.String())
	}
	s := &requestTiming{methods: map[string]methodTiming{}}
	s.log("other", time.Second)
	if strings.Contains(output.String(), "slack_timing") {
		t.Fatal("empty slow request logged")
	}
}

func TestSlackTimingDynamicRoutePrivacy(t *testing.T) {
	h, _ := newFixtureHub(t)
	team := h.teams["TTESTA"]
	team.client.Transport = delayedTimingTransport{base: team.client.Transport, method: historyMethod}
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	w := request(h, http.MethodGet, "media/slack:TTESTA:private-route-canary/1700000002.000002?private-query-canary=secret", "")
	if w.Code != http.StatusNotFound && w.Code != http.StatusOK {
		t.Fatalf("media status %d", w.Code)
	}
	logged := output.String()
	if !strings.Contains(logged, "slack_timing route=other") {
		t.Fatalf("missing timing: %q", logged)
	}
	for _, secret := range []string{"private-route-canary", "private-query-canary", "1700000002.000002", "fixture-token-a"} {
		if strings.Contains(logged, secret) {
			t.Fatalf("log leaked %q", secret)
		}
	}
}

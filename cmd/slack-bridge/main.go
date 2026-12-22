package main

import (
	"crypto/subtle"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/valentin-yeo/triage/internal/slack"
)

var allowed = map[string]bool{
	"auth.test":             true,
	"conversations.list":    true,
	"conversations.history": true,
	"conversations.replies": true,
	"users.list":            true,
	"users.counts":          true,
	"chat.postMessage":      true,
}

var cacheable = map[string]bool{
	"conversations.list":    true,
	"conversations.history": true,
	"conversations.replies": true,
	"users.list":            true,
	"users.counts":          true,
}

type bridge struct {
	key     string
	client  *http.Client
	apiBase string

	cache          *respCache
	limit          *limiter
	hub            *eventHub
	pollEvery      time.Duration
	heartbeatEvery time.Duration

	pollMu   sync.Mutex
	pollStop chan struct{}

	retryMu    sync.Mutex
	retryUntil map[string]time.Time

	mu     sync.RWMutex
	team   slack.WorkspaceToken
	teamID string
	xoxd   string
}

func newBridge(key, teamID string) *bridge {
	return &bridge{
		key: key,
		client: &http.Client{
			Timeout: 60 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 || !slackHost(req.URL) {
					return http.ErrUseLastResponse
				}
				return nil
			},
		},
		apiBase:        "https://slack.com/api/",
		cache:          newRespCache(defaultCacheTTL, defaultCacheMax),
		limit:          newLimiter(defaultRate),
		hub:            newEventHub(),
		pollEvery:      pollEveryDefault,
		heartbeatEvery: heartbeatEveryDefault,
		retryUntil:     map[string]time.Time{},
		teamID:         teamID,
	}
}

func defaultSlackTokens() string {
	if userHome, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(userHome, ".config", "triage", "slack-workspaces.json")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if home := os.Getenv("TRIAGE_HOME"); home != "" {
		return filepath.Join(home, "slack-workspaces.json")
	}
	return os.ExpandEnv("$HOME/projects/triage/slack-workspaces.json")
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8791", "listen address")
	tokens := flag.String("tokens", defaultSlackTokens(), "Slack workspace metadata; credentials come from 1Password")
	teamID := flag.String("team", "", "Slack team id to serve")
	keyFile := flag.String("key-file", os.ExpandEnv("$HOME/.config/slack-bridge/key"), "file holding the bridge key")
	cacheTTL := flag.Duration("cache-ttl", defaultCacheTTL, "TTL for cached read-method responses")
	rate := flag.Float64("rate", defaultRate, "upstream requests per second per method (0 disables the limit); burst 5")
	flag.Parse()

	if strings.TrimSpace(*teamID) == "" {
		log.Fatal("missing required -team flag")
	}

	keyBytes, err := os.ReadFile(*keyFile)
	if err != nil {
		log.Fatalf("read key: %v", err)
	}
	key := strings.TrimSpace(string(keyBytes))
	if len(key) < 32 {
		log.Fatal("bridge key must be at least 32 characters")
	}
	b := newBridge(key, *teamID)
	b.cache.ttl = *cacheTTL
	b.limit = newLimiter(*rate)
	if err := b.loadTeam(*tokens, *teamID); err != nil {
		log.Fatal(err)
	}
	http.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		if !b.authorized(r) {
			http.Error(w, `{"ok":false,"error":"not_authed"}`, http.StatusUnauthorized)
			return
		}
		b.api(w, r)
	})
	http.HandleFunc("/file", func(w http.ResponseWriter, r *http.Request) {
		if !b.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		b.file(w, r)
	})
	http.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		b.serveEvents(w, r)
	})
	log.Printf("slack-bridge for %s on %s", *teamID, *listen)
	log.Fatal(http.ListenAndServe(*listen, nil))
}

func (b *bridge) loadTeam(path, teamID string) error {
	cfg, err := slack.LoadConfig(path)
	if err != nil {
		return err
	}
	ws, ok := cfg.Workspaces[teamID]
	if !ok {
		return fmt.Errorf("team %s not in %s", teamID, path)
	}
	b.mu.Lock()
	b.team, b.xoxd, b.teamID = ws, cfg.Cookie(ws), teamID
	b.mu.Unlock()
	return nil
}

func (b *bridge) creds() (xoxc, xoxd string) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.team.XOXC, b.xoxd
}

func (b *bridge) teamIDLocked() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.teamID
}

func (b *bridge) accountID() string {
	return "slack:" + b.teamIDLocked()
}

func slackHost(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	return u.Scheme == "https" && (host == "slack.com" || strings.HasSuffix(host, ".slack.com") || strings.HasSuffix(host, ".slack-edge.com"))
}

func (b *bridge) authorized(r *http.Request) bool {
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return subtle.ConstantTimeCompare([]byte(got), []byte(b.key)) == 1
}

func (b *bridge) api(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	if !allowed[method] {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "method_not_allowed_by_bridge"})
		return
	}
	form := url.Values{}
	for k, vs := range r.URL.Query() {
		for _, v := range vs {
			form.Add(k, v)
		}
	}
	if r.Method == http.MethodPost {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") && len(body) > 0 {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(body, &fields); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json"})
				return
			}
			for k, raw := range fields {
				var s string
				if json.Unmarshal(raw, &s) == nil {
					form.Set(k, s)
				} else {
					form.Set(k, string(raw))
				}
			}
		} else if len(body) > 0 {
			extra, _ := url.ParseQuery(string(body))
			for k, vs := range extra {
				for _, v := range vs {
					form.Add(k, v)
				}
			}
		}
	}

	key := cacheKey(method, form)
	if cacheable[method] {
		if cached, ok := b.cache.fresh(key); ok {
			writeRawJSON(w, http.StatusOK, cached)
			return
		}
	}
	if rem := b.retryRemaining(method); rem > 0 {
		if cached, ok := b.cache.stale(key); ok {
			writeRawJSON(w, http.StatusOK, cached)
			return
		}
		w.Header().Set("Retry-After", strconv.FormatInt(int64(math.Ceil(rem.Seconds())), 10))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": "ratelimited"})
		return
	}

	b.limit.wait(method)
	status, respBody, ra, err := b.callUpstream(method, form)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "bridge_upstream_failed"})
		return
	}
	if status == http.StatusTooManyRequests {
		raDur := retryAfterSeconds(ra)
		if raDur <= 0 {
			raDur = time.Second
		}
		b.noteRetry(method, raDur)
		if cached, ok := b.cache.stale(key); ok {
			writeRawJSON(w, http.StatusOK, cached)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if ra == "" {
			ra = "1"
		}
		w.Header().Set("Retry-After", ra)
		w.WriteHeader(status)
		w.Write(respBody)
		return
	}
	if cacheable[method] {
		if status == http.StatusOK && okTrue(respBody) {
			b.cache.put(key, respBody)
		}
	} else {
		b.cache.invalidateChannel(form.Get("channel"))
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if ra != "" {
		w.Header().Set("Retry-After", ra)
	}
	w.WriteHeader(status)
	w.Write(respBody)
	log.Printf("api %s %d", method, status)
}

func (b *bridge) callUpstream(method string, form url.Values) (int, []byte, string, error) {
	f := make(url.Values, len(form))
	for k, vs := range form {
		f[k] = append([]string(nil), vs...)
	}
	xoxc, xoxd := b.creds()
	f.Set("token", xoxc)
	req, err := http.NewRequest(http.MethodPost, b.apiBase+method, strings.NewReader(f.Encode()))
	if err != nil {
		return 0, nil, "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("Cookie", "d="+xoxd)
	resp, err := b.client.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	return resp.StatusCode, body, resp.Header.Get("Retry-After"), nil
}

func (b *bridge) noteRetry(method string, d time.Duration) {
	b.retryMu.Lock()
	b.retryUntil[method] = time.Now().Add(d)
	b.retryMu.Unlock()
}

func (b *bridge) retryRemaining(method string) time.Duration {
	b.retryMu.Lock()
	defer b.retryMu.Unlock()
	until, ok := b.retryUntil[method]
	if !ok {
		return 0
	}
	if d := time.Until(until); d > 0 {
		return d
	}
	delete(b.retryUntil, method)
	return 0
}

func (b *bridge) file(w http.ResponseWriter, r *http.Request) {
	target, err := url.Parse(r.URL.Query().Get("url"))
	if err != nil || !slackHost(target) {
		http.Error(w, "url not allowed", http.StatusForbidden)
		return
	}
	xoxc, xoxd := b.creds()
	req, _ := http.NewRequest(http.MethodGet, target.String(), nil)
	req.Header.Set("Authorization", "Bearer "+xoxc)
	req.Header.Set("Cookie", "d="+xoxd)
	resp, err := b.client.Do(req)
	if err != nil {
		http.Error(w, "upstream failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, io.LimitReader(resp.Body, 200<<20))
}

func okTrue(body []byte) bool {
	var v struct {
		OK bool `json:"ok"`
	}
	return json.Unmarshal(body, &v) == nil && v.OK
}

func retryAfterSeconds(v string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return 0
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeRawJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	w.Write(body)
}

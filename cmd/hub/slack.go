package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/valentin-yeo/triage/internal/slack"
)

var errSlack = errors.New("Slack upstream failed")

var errSlackDeleted = errors.New("Slack message cannot be deleted")

type slackReplyError struct {
	code string
}

func (e slackReplyError) Error() string {
	return "Slack upstream failed: " + e.code
}

func (e slackReplyError) Unwrap() error {
	if deletedSlackReply(e.code) {
		return errSlackDeleted
	}
	return errSlack
}

func deletedSlackReply(code string) bool {
	switch code {
	case "cant_delete_message", "message_not_found", "not_authorized", "restricted_action", "cant_delete_file":
		return true
	}
	return false
}

var errRate = errors.New("Slack rate limited")
var errUnsupported = errors.New("Slack action unsupported")
var errSlackAuth = errors.New("Slack authentication failed")
var errSlackForbidden = errors.New("Slack access denied")

type slackTeam struct {
	id           string
	workspace    slack.WorkspaceToken
	cookie       string
	apiBase      string
	client       *http.Client
	cache        *respCache
	threads      *respCache
	mediaCache   *respCache
	limit        *limiter
	mu           sync.Mutex
	retryUntil   map[string]time.Time
	sends        map[string]*pendingSend
	seen         map[string]convState
	pollFailed   bool
	iconMu       sync.Mutex
	icon         workspaceIconEntry
	info         workspaceInfoEntry
	namesMu      sync.Mutex
	names        map[string]string
	emojiMu      sync.Mutex
	emoji        map[string]string
	emojiUntil   time.Time
	images       *http.Client
	uploadClient *http.Client
}

func newSlackTeam(id string, ws slack.WorkspaceToken, cookie string) *slackTeam {
	return &slackTeam{id: id, workspace: ws, cookie: cookie, apiBase: "https://slack.com/api/", client: &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, cache: newRespCache(defaultCacheTTL, defaultCacheMax), threads: newRespCache(threadCacheTTL, threadCacheMax), mediaCache: newRespCache(mediaCacheTTL, mediaCacheMax), limit: newLimiter(defaultRate), retryUntil: map[string]time.Time{}, sends: map[string]*pendingSend{}, names: map[string]string{}, images: newSlackImageClient(), uploadClient: newSlackUploadClient()}
}

func (t *slackTeam) credentials() (slack.WorkspaceToken, string, error) {
	return t.workspace, t.cookie, nil
}

func (t *slackTeam) call(ctx context.Context, method string, form url.Values, cached bool, out any) error {
	timing := timingFrom(ctx)
	cacheOutcome := "bypass"
	if cached {
		cacheOutcome = "miss"
	}
	var limiterWait, networkTime time.Duration
	attempted := false
	defer func() { timing.add(method, cacheOutcome, attempted, limiterWait, networkTime) }()
	if form == nil {
		form = url.Values{}
	}
	key := cacheKey(method, form)
	if cached {
		if body, ok := t.cache.fresh(key); ok {
			cacheOutcome = "fresh"
			if json.Unmarshal(body, out) == nil {
				return nil
			}
			return errSlack
		}
	}
	t.mu.Lock()
	retry := time.Now().Before(t.retryUntil[method])
	t.mu.Unlock()
	if retry {
		if cached {
			if body, ok := t.cache.stale(key); ok {
				if json.Unmarshal(body, out) == nil {
					cacheOutcome = "stale"
					return nil
				}
			}
		}
		return errRate
	}
	waitStart := time.Now()
	t.limit.wait(method)
	limiterWait = time.Since(waitStart)
	ws, cookie, err := t.credentials()
	if err != nil {
		return err
	}
	f := url.Values{}
	for k, vs := range form {
		f[k] = append([]string(nil), vs...)
	}
	f.Set("token", ws.XOXC)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.apiBase+method, strings.NewReader(f.Encode()))
	if err != nil {
		return errSlack
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("Cookie", "d="+cookie)
	networkStart := time.Now()
	attempted = true
	resp, err := t.client.Do(req)
	if err != nil {
		networkTime = time.Since(networkStart)
	}
	if err != nil {
		return errSlack
	}
	defer resp.Body.Close()
	networkTime = time.Since(networkStart)
	if resp.StatusCode == http.StatusTooManyRequests {
		n, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		if n <= 0 {
			n = 1
		}
		t.mu.Lock()
		t.retryUntil[method] = time.Now().Add(time.Duration(n) * time.Second)
		t.mu.Unlock()
		if cached {
			if body, ok := t.cache.stale(key); ok {
				if json.Unmarshal(body, out) == nil {
					cacheOutcome = "stale"
					return nil
				}
			}
		}
		return errRate
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return errSlackAuth
	}
	if resp.StatusCode == http.StatusForbidden {
		return errSlackForbidden
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	networkTime = time.Since(networkStart)
	if err != nil || resp.StatusCode != http.StatusOK {
		return errSlack
	}
	var envelope struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return errSlack
	}
	if !envelope.OK {
		switch envelope.Error {
		case "not_authed", "invalid_auth", "token_revoked", "account_inactive", "token_expired":
			return errSlackAuth
		case "missing_scope", "not_allowed_token_type", "access_denied", "team_access_not_granted", "org_login_required":
			if method == "emoji.list" {
				return errSlackForbidden
			}
		}
		if envelope.Error == "missing_scope" || envelope.Error == "not_allowed_token_type" || envelope.Error == "method_not_supported_for_channel_type" {
			return errUnsupported
		}
		return slackReplyError{code: envelope.Error}
	}
	if json.Unmarshal(body, out) != nil {
		return errSlack
	}
	if cached || method == "users.counts" || method == "client.counts" {
		t.cache.put(key, body)
	}
	return nil
}

type slackUser struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	RealName string `json:"real_name"`
	Profile  struct {
		DisplayName string `json:"display_name"`
		RealName    string `json:"real_name"`
	} `json:"profile"`
}

func (t *slackTeam) users(ctx context.Context) (map[string]string, error) {
	users := map[string]string{}
	cursor := ""
	for {
		var page struct {
			Members  []slackUser `json:"members"`
			Metadata struct {
				Cursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := t.call(ctx, "users.list", url.Values{"limit": {"500"}, "cursor": {cursor}}, true, &page); err != nil {
			return nil, err
		}
		for _, u := range page.Members {
			name := u.Profile.DisplayName
			if name == "" {
				name = u.Profile.RealName
			}
			if name == "" {
				name = u.RealName
			}
			if name == "" {
				name = u.Name
			}
			if name == "" {
				name = u.ID
			}
			users[u.ID] = name
		}
		cursor = page.Metadata.Cursor
		if cursor == "" {
			return users, nil
		}
	}
}

func (t *slackTeam) userName(ctx context.Context, users map[string]string, id string) string {
	if id == "" {
		return ""
	}
	if name := users[id]; name != "" {
		return name
	}
	t.namesMu.Lock()
	name := t.names[id]
	t.namesMu.Unlock()
	if name != "" {
		return name
	}
	var resp struct {
		User slackUser `json:"user"`
	}
	if err := t.call(ctx, "users.info", url.Values{"user": {id}}, true, &resp); err != nil {
		return ""
	}
	u := resp.User
	for _, candidate := range []string{u.Profile.DisplayName, u.Profile.RealName, u.RealName, u.Name} {
		if candidate != "" {
			name = candidate
			break
		}
	}
	if name == "" {
		return ""
	}
	t.namesMu.Lock()
	t.names[id] = name
	t.namesMu.Unlock()
	return name
}

type convState struct {
	Latest   string
	Unread   int
	Mentions int
}
type convRaw struct {
	ID       string          `json:"id"`
	Latest   json.RawMessage `json:"latest"`
	Unread   int             `json:"unread_count"`
	Mentions int             `json:"mention_count"`
}

func parseTS(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		TS string `json:"ts"`
	}
	if json.Unmarshal(raw, &o) == nil {
		return o.TS
	}
	return ""
}

func (t *slackTeam) counts(ctx context.Context, cached bool) (map[string]convState, error) {
	var raw struct {
		Channels []convRaw `json:"channels"`
		Groups   []convRaw `json:"groups"`
		IMs      []convRaw `json:"ims"`
		MPIMs    []convRaw `json:"mpims"`
	}
	if err := t.call(ctx, "users.counts", nil, cached, &raw); err != nil {
		return nil, err
	}
	counts := map[string]convState{}
	for _, list := range [][]convRaw{raw.Channels, raw.Groups, raw.IMs, raw.MPIMs} {
		for _, c := range list {
			if c.ID != "" {
				counts[c.ID] = convState{Latest: parseTS(c.Latest), Unread: c.Unread, Mentions: c.Mentions}
			}
		}
	}
	var latest struct {
		Channels []convRaw `json:"channels"`
		MPIMs    []convRaw `json:"mpims"`
		IMs      []convRaw `json:"ims"`
	}
	if err := t.call(ctx, "client.counts", nil, cached, &latest); err == nil {
		for _, list := range [][]convRaw{latest.Channels, latest.MPIMs, latest.IMs} {
			for _, c := range list {
				if ts := parseTS(c.Latest); c.ID != "" && ts != "" {
					st := counts[c.ID]
					st.Latest = ts
					counts[c.ID] = st
				}
			}
		}
	}
	return counts, nil
}

type slackConversation struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	User       string          `json:"user"`
	IsIM       bool            `json:"is_im"`
	IsMPIM     bool            `json:"is_mpim"`
	IsMember   bool            `json:"is_member"`
	IsArchived bool            `json:"is_archived"`
	Latest     json.RawMessage `json:"latest"`
}

func matchesBool(value string, actual bool) bool {
	switch strings.ToLower(value) {
	case "true", "1":
		return actual
	case "false", "0":
		return !actual
	}
	return true
}

func (t *slackTeam) workspaceURL() string {
	return strings.TrimRight(strings.TrimSpace(t.workspace.URL), "/")
}

func slackTSDigits(ts string) (string, bool) {
	sec, frac, ok := strings.Cut(ts, ".")
	if !ok || sec == "" || len(frac) != 6 {
		return "", false
	}
	for _, part := range []string{sec, frac} {
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return "", false
			}
		}
	}
	return sec + frac, true
}

func slackPermalink(baseURL, channel, ts, threadTS string) string {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" || channel == "" || ts == "" {
		return ""
	}
	digits, ok := slackTSDigits(ts)
	if !ok {
		return ""
	}
	link := baseURL + "/archives/" + channel + "/p" + digits
	if threadTS != "" && threadTS != ts {
		if _, valid := slackTSDigits(threadTS); valid {
			link += "?thread_ts=" + threadTS + "&cid=" + channel
		}
	}
	return link
}

func (t *slackTeam) chats(ctx context.Context, query url.Values) ([]map[string]any, error) {
	users, err := t.users(ctx)
	if err != nil {
		return nil, err
	}
	counts, err := t.counts(ctx, true)
	if err != nil {
		return nil, err
	}
	rows := make([]map[string]any, 0)
	teamName := t.workspaceName(ctx)
	cursor := ""
	for {
		var page struct {
			Channels []slackConversation `json:"channels"`
			Metadata struct {
				Cursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := t.call(ctx, "conversations.list", url.Values{"types": {"im,mpim,public_channel,private_channel"}, "exclude_archived": {"false"}, "limit": {"500"}, "cursor": {cursor}}, true, &page); err != nil {
			return nil, err
		}
		for _, c := range page.Channels {
			if c.ID == "" || (!c.IsIM && !c.IsMPIM && !c.IsMember) {
				continue
			}
			st := counts[c.ID]
			if !matchesBool(query.Get("archived"), c.IsArchived) || !matchesBool(query.Get("unread"), st.Unread > 0) {
				continue
			}
			name, kind := c.Name, "group"
			if c.IsIM {
				name, kind = t.userName(ctx, users, c.User), "dm"
				if name == "" {
					name = c.User
				}
			}
			if name == "" {
				name = c.ID
			}
			latest := st.Latest
			if latest == "" {
				latest = parseTS(c.Latest)
			}
			row := map[string]any{"provider": "slack", "jid": "slack:" + t.id + ":" + c.ID, "name": name, "kind": kind, "last_message_ts": slackTimestamp(latest), "unread_count": st.Unread, "unread": st.Unread > 0, "archived": c.IsArchived}
			if teamName != "" {
				row["team_name"] = teamName
			}
			if teamURL := t.workspaceURL(); teamURL != "" {
				row["team_url"] = teamURL
			}
			rows = append(rows, row)
		}
		cursor = page.Metadata.Cursor
		if cursor == "" {
			return rows, nil
		}
	}
}

func slackTimestamp(ts string) string {
	sec, frac, _ := strings.Cut(ts, ".")
	s, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		return ""
	}
	ns, _ := strconv.ParseInt((frac + "000000000")[:9], 10, 64)
	return time.Unix(s, ns).UTC().Format(time.RFC3339Nano)
}

func (t *slackTeam) selfID(ctx context.Context) (string, error) {
	ws, _, err := t.credentials()
	if err != nil {
		return "", err
	}
	if ws.UserID != "" {
		return ws.UserID, nil
	}
	var out struct {
		UserID string `json:"user_id"`
	}
	if err := t.call(ctx, "auth.test", nil, true, &out); err != nil {
		return "", err
	}
	if out.UserID == "" {
		return "", errSlack
	}
	return out.UserID, nil
}

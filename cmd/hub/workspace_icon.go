package main

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type workspaceIconEntry struct {
	body        []byte
	contentType string
	until       time.Time
}

func (h *hub) workspaceIcon(w http.ResponseWriter, r *http.Request, id string) {
	team := h.teams[id]
	if team == nil {
		fail(w, http.StatusNotFound, "unknown Slack team")
		return
	}
	entry := team.workspaceIcon(r.Context())
	if len(entry.body) == 0 {
		fail(w, http.StatusNotFound, "workspace icon unavailable")
		return
	}
	w.Header().Set("Content-Type", entry.contentType)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Write(entry.body)
}

func (t *slackTeam) workspaceIcon(ctx context.Context) workspaceIconEntry {
	t.iconMu.Lock()
	defer t.iconMu.Unlock()
	if time.Now().Before(t.icon.until) {
		return t.icon
	}
	entry := t.fetchWorkspaceIcon(ctx)
	keep := 10 * time.Minute
	if len(entry.body) > 0 {
		keep = 24 * time.Hour
	}
	entry.until = time.Now().Add(keep)
	if t.info.until.After(entry.until) {
		t.info.until = entry.until
	}
	t.icon = entry
	return entry
}

type workspaceInfoEntry struct {
	Team struct {
		Name string `json:"name"`
		Icon struct {
			Image88  string `json:"image_88"`
			Image68  string `json:"image_68"`
			Image44  string `json:"image_44"`
			Image132 string `json:"image_132"`
		} `json:"icon"`
	} `json:"team"`
	until time.Time
}

func (t *slackTeam) workspaceInfoLocked(ctx context.Context) workspaceInfoEntry {
	if time.Now().Before(t.info.until) {
		return t.info
	}
	var info workspaceInfoEntry
	keep := 10 * time.Minute
	if t.call(ctx, "team.info", nil, false, &info) == nil {
		keep = 24 * time.Hour
	} else {
		info = workspaceInfoEntry{}
	}
	info.until = time.Now().Add(keep)
	t.info = info
	return info
}

func (t *slackTeam) workspaceName(ctx context.Context) string {
	t.iconMu.Lock()
	defer t.iconMu.Unlock()
	return t.workspaceInfoLocked(ctx).Team.Name
}

func (t *slackTeam) fetchWorkspaceIcon(ctx context.Context) workspaceIconEntry {
	info := t.workspaceInfoLocked(ctx)
	icon := info.Team.Icon
	raw := ""
	for _, candidate := range []string{icon.Image88, icon.Image68, icon.Image44, icon.Image132} {
		if candidate != "" {
			raw = candidate
			break
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return workspaceIconEntry{}
	}
	host := strings.ToLower(u.Hostname())
	if !strings.HasSuffix(host, ".slack-edge.com") && !strings.HasSuffix(host, ".slack.com") {
		return workspaceIconEntry{}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return workspaceIconEntry{}
	}
	client := *t.client
	client.Timeout = 15 * time.Second
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return workspaceIconEntry{}
	}
	defer resp.Body.Close()
	contentType := resp.Header.Get("Content-Type")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(contentType, "image/") {
		return workspaceIconEntry{}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, (512<<10)+1))
	if err != nil || len(body) == 0 || len(body) > 512<<10 {
		return workspaceIconEntry{}
	}
	return workspaceIconEntry{body: body, contentType: contentType}
}

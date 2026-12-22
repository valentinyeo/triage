package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const slackEmojiMaxBytes = 1 << 20
const slackAttachmentMaxBytes = 64 << 20

func slackImageURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || (u.Port() != "" && u.Port() != "443") {
		return nil, false
	}
	host := strings.ToLower(u.Hostname())
	if host != "files.slack.com" && !strings.HasSuffix(host, ".slack-edge.com") && !strings.HasSuffix(host, ".slack-imgs.com") {
		return nil, false
	}
	return u, true
}

func publicSlackImageIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, raw := range []string{"100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001:db8::/32", "2001::/32", "2002::/16", "64:ff9b::/96", "64:ff9b:1::/48"} {
		if netip.MustParsePrefix(raw).Contains(ip) {
			return false
		}
	}
	return true
}

func dialSlackImage(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || port != "443" {
		return nil, errSlack
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, errSlack
	}
	for _, ip := range ips {
		if !publicSlackImageIP(ip) {
			return nil, errSlack
		}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, errSlack
}

func newSlackImageClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = dialSlackImage
	transport.DialTLSContext = nil
	transport.DialTLS = nil
	return &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func slackRetryAfter(raw string) string {
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds > 0 {
		return strconv.FormatInt(seconds, 10)
	}
	if deadline, err := http.ParseTime(raw); err == nil && deadline.After(time.Now()) {
		return strconv.FormatInt(max(1, int64((time.Until(deadline)+time.Second-1)/time.Second)), 10)
	}
	return "2"
}

func (t *slackTeam) fetchImage(ctx context.Context, raw string, maxBytes int64) ([]byte, string, int, string) {
	u, ok := slackImageURL(raw)
	if !ok {
		return nil, "", http.StatusNotFound, ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", http.StatusNotFound, ""
	}
	if strings.EqualFold(u.Hostname(), "files.slack.com") {
		ws, cookie, err := t.credentials()
		if err != nil {
			return nil, "", http.StatusUnauthorized, ""
		}
		req.Header.Set("Authorization", "Bearer "+ws.XOXC)
		req.Header.Set("Cookie", "d="+cookie)
	}
	client := *t.images
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", http.StatusAccepted, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, "", resp.StatusCode, ""
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, "", http.StatusTooManyRequests, slackRetryAfter(resp.Header.Get("Retry-After"))
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode >= 500 {
		return nil, "", http.StatusAccepted, ""
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxBytes {
		return nil, "", http.StatusNotFound, ""
	}
	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, "", http.StatusNotFound, ""
	}
	switch contentType {
	case "image/png", "image/gif", "image/jpeg", "image/webp", "image/avif", "image/bmp", "image/tiff", "image/x-icon", "image/vnd.microsoft.icon":
	default:
		return nil, "", http.StatusNotFound, ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", http.StatusAccepted, ""
	}
	if len(body) == 0 || int64(len(body)) > maxBytes {
		return nil, "", http.StatusNotFound, ""
	}
	return body, contentType, http.StatusOK, ""
}

func (t *slackTeam) emojiIndex(ctx context.Context) (map[string]string, error) {
	t.emojiMu.Lock()
	defer t.emojiMu.Unlock()
	if time.Now().Before(t.emojiUntil) {
		return t.emoji, nil
	}
	var out struct {
		Emoji map[string]string `json:"emoji"`
	}
	if err := t.call(ctx, "emoji.list", nil, false, &out); err != nil {
		return nil, err
	}
	if out.Emoji == nil {
		out.Emoji = map[string]string{}
	}
	t.emoji, t.emojiUntil = out.Emoji, time.Now().Add(time.Hour)
	return t.emoji, nil
}

func resolveSlackEmoji(emoji map[string]string, name string) string {
	seen := map[string]bool{}
	for range 32 {
		if name == "" || seen[name] {
			return ""
		}
		seen[name] = true
		value := emoji[name]
		if !strings.HasPrefix(value, "alias:") {
			return value
		}
		name = strings.TrimPrefix(value, "alias:")
	}
	return ""
}

func (h *hub) slackEmoji(w http.ResponseWriter, r *http.Request, path string) {
	w.Header().Set("Cache-Control", "private, no-store")
	if r.Method != http.MethodGet || (path != "slack/emoji" && path != "slack/emoji/media") {
		fail(w, http.StatusNotFound, "Slack emoji unavailable")
		return
	}
	t := h.teams[r.URL.Query().Get("account")]
	if t == nil {
		fail(w, http.StatusNotFound, "unknown Slack account")
		return
	}
	emoji, err := t.emojiIndex(r.Context())
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errSlackAuth) {
			status = http.StatusUnauthorized
		} else if errors.Is(err, errSlackForbidden) || errors.Is(err, errUnsupported) {
			status = http.StatusForbidden
		} else if errors.Is(err, errRate) {
			status = http.StatusTooManyRequests
		}
		fail(w, status, "Slack emoji unavailable")
		return
	}
	if path == "slack/emoji" {
		writeJSON(w, http.StatusOK, map[string]any{"emoji": emoji})
		return
	}
	raw := resolveSlackEmoji(emoji, r.URL.Query().Get("name"))
	body, contentType, status, retryAfter := t.fetchImage(r.Context(), raw, slackEmojiMaxBytes)
	if status != http.StatusOK {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		if status == http.StatusAccepted {
			status = http.StatusBadGateway
		}
		fail(w, status, "Slack emoji unavailable")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(body)
}

func (t *slackTeam) attachmentMedia(w http.ResponseWriter, r *http.Request, raw string) {
	body, contentType, status, retryAfter := t.fetchImage(r.Context(), raw, slackAttachmentMaxBytes)
	if status != http.StatusOK {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		if status == http.StatusAccepted {
			w.Header().Set("Retry-After", "2")
		}
		fail(w, status, "Slack media unavailable")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	filename := slackAttachmentFilename(contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	http.ServeContent(w, r, filename, time.Time{}, bytes.NewReader(body))
}

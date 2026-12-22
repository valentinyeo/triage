package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/slack"
)

func TestIGSH670EmojiIndex(t *testing.T) {
	for _, tc := range []struct {
		name  string
		emoji map[string]string
	}{
		{"custom-and-aliases", map[string]string{"custom_fixture": "https://emoji.slack-edge.com/TTESTA/custom.png", "custom_alias": "alias:custom_fixture", "standard_alias": "alias:tea"}},
		{"empty", map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f := newFixtureHub(t)
			f.emoji = tc.emoji
			for range 2 {
				w := request(h, "GET", "slack/emoji?account=TTESTA", "")
				var got struct {
					Emoji map[string]string `json:"emoji"`
				}
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || !reflect.DeepEqual(got.Emoji, tc.emoji) {
					t.Fatalf("emoji index mismatch: status %d", w.Code)
				}
				if !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || w.Header().Get("Cache-Control") != "private, no-store" {
					t.Fatal("emoji response headers missing")
				}
			}
			f.mu.Lock()
			calls := f.calls["emoji.list"]
			f.mu.Unlock()
			if calls != 1 {
				t.Fatal("emoji index not cached")
			}
			team := h.teams["TTESTA"]
			team.emojiMu.Lock()
			if remaining := time.Until(team.emojiUntil); remaining < 59*time.Minute || remaining > time.Hour {
				t.Error("emoji cache lifetime is not one hour")
			}
			team.emojiUntil = time.Now().Add(-time.Second)
			team.emojiMu.Unlock()
			f.mu.Lock()
			f.emoji = map[string]string{"refreshed": "alias:tea"}
			f.mu.Unlock()
			w := request(h, "GET", "slack/emoji?account=TTESTA", "")
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"refreshed":"alias:tea"`) {
				t.Fatal("expired emoji cache not refreshed")
			}
		})
	}
}

func TestIGSH670EmojiAccess(t *testing.T) {
	for _, tc := range []struct {
		name, account, slackError string
		upstream, want            int
	}{
		{"missing-account", "", "", 0, 404},
		{"unknown-account", "TUNKNOWN", "", 0, 404},
		{"non-slack-account", "whatsapp", "", 0, 404},
		{"invalid-auth", "TTESTA", "invalid_auth", 0, 401},
		{"revoked", "TTESTA", "token_revoked", 0, 401},
		{"missing-scope", "TTESTA", "missing_scope", 0, 403},
		{"access-denied", "TTESTA", "access_denied", 0, 403},
		{"http-unauthorized", "TTESTA", "", 401, 401},
		{"http-forbidden", "TTESTA", "", 403, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, route := range []string{"slack/emoji", "slack/emoji/media"} {
				h, f := newFixtureHub(t)
				f.emojiError, f.emojiStatus = tc.slackError, tc.upstream
				w := request(h, "GET", route+"?account="+url.QueryEscape(tc.account)+"&name=custom", "")
				if w.Code != tc.want || strings.Contains(w.Body.String(), "fixture-token") || strings.Contains(w.Body.String(), "invalid_auth") {
					t.Fatalf("emoji access status %d, want %d", w.Code, tc.want)
				}
				f.mu.Lock()
				calls := f.calls["emoji.list"]
				f.mu.Unlock()
				if tc.want == 404 && calls != 0 {
					t.Fatal("unknown account reached Slack")
				}
			}
		})
	}
	for _, route := range []string{"slack/emoji", "slack/emoji/media"} {
		h, f := newFixtureHub(t)
		r := httptest.NewRequest("GET", "/v1/wazig/"+route+"?account=TTESTA&name=custom", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		f.mu.Lock()
		calls := len(f.calls)
		f.mu.Unlock()
		if w.Code != http.StatusUnauthorized || calls != 0 {
			t.Fatal("unauthenticated emoji request reached Slack")
		}
	}
}

func TestIGSH670EmojiPrincipalAndTeamIsolation(t *testing.T) {
	first, a := newFixtureHub(t)
	second, b := newFixtureHub(t)
	a.emoji = map[string]string{"first": "alias:tea"}
	b.emoji = map[string]string{"second": "alias:tea"}
	second.key = strings.Repeat("b", 32)
	for _, tc := range []struct {
		h    *hub
		want string
	}{{first, "first"}, {second, "second"}} {
		r := httptest.NewRequest("GET", "/v1/wazig/slack/emoji?account=TTESTA", nil)
		r.Header.Set("Authorization", "Bearer "+tc.h.key)
		w := httptest.NewRecorder()
		tc.h.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"`+tc.want+`":"alias:tea"`) {
			t.Fatal("emoji index crossed hub principals")
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ParseForm() != nil || r.Form.Get("token") != "fixture-token-b" || r.Header.Get("Cookie") != "d=fixture-cookie-b" {
			t.Error("emoji installation credentials crossed teams")
		}
		writeJSON(w, 200, map[string]any{"ok": true, "emoji": map[string]string{"team_b": "alias:tea"}})
	}))
	t.Cleanup(srv.Close)
	teamB := newSlackTeam("TTESTB", slack.WorkspaceToken{XOXC: "fixture-token-b"}, "fixture-cookie-b")
	teamB.apiBase, teamB.client = srv.URL+"/api/", srv.Client()
	first.teams["TTESTB"] = teamB
	for _, account := range []string{"TTESTA", "TTESTB"} {
		w := request(first, "GET", "slack/emoji?account="+account, "")
		want := "first"
		if account == "TTESTB" {
			want = "team_b"
		}
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"`+want+`":"alias:tea"`) {
			t.Fatal("emoji index crossed teams")
		}
	}
}

func TestIGSH670EmojiAliasMedia(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{"custom", 200},
		{"chain", 200},
		{"loop_a", 404},
		{"self_loop", 404},
		{"standard", 404},
		{"missing", 404},
		{"too_deep", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			f.emoji = map[string]string{"custom": "https://icons.slack-edge.com/custom.gif", "chain": "alias:alias", "alias": "alias:custom", "loop_a": "alias:loop_b", "loop_b": "alias:loop_a", "self_loop": "alias:self_loop", "standard": "alias:tea", "too_deep": "alias:depth0"}
			for i := range 40 {
				f.emoji[fmt.Sprintf("depth%d", i)] = fmt.Sprintf("alias:depth%d", i+1)
			}
			f.emoji["depth40"] = f.emoji["custom"]
			f.imageBody, f.imageType = "GIF89a-fixture", "image/gif"
			h.teams["TTESTA"].images = h.teams["TTESTA"].client
			w := request(h, "GET", "slack/emoji/media?account=TTESTA&name="+tc.name, "")
			if w.Code != tc.want {
				t.Fatalf("alias media status %d, want %d", w.Code, tc.want)
			}
			if tc.want == 200 && (w.Body.String() != f.imageBody || w.Header().Get("Content-Type") != "image/gif") {
				t.Fatal("alias did not return original GIF")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			wantDownloads := 0
			if tc.want == 200 {
				wantDownloads = 1
			}
			if len(f.imagePaths) != wantDownloads {
				t.Fatal("unknown or cyclic alias fetched media")
			}
		})
	}
}

func TestIGSH670MediaAllowlist(t *testing.T) {
	for _, raw := range []string{
		"https://example.invalid/image.gif",
		"https://media.giphy.com/media/fixture/giphy.gif",
		"https://icons.slack-edge.com.example.invalid/image",
		"https://not-slack-edge.com/image",
		"https://slack.com/image",
		"http://icons.slack-edge.com/image",
		"https://user@icons.slack-edge.com/image",
		"https://icons.slack-edge.com:8443/image",
		"https://icons.slack-edge.com/image#fragment",
		"https://127.0.0.1/image",
		"https://169.254.169.254/image",
		"https://[::1]/image",
		"https://icons.slack-edge.com/%zz",
	} {
		t.Run(raw, func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			f.emoji = map[string]string{"custom": raw}
			f.historyBody = fmt.Sprintf(`{"ok":true,"messages":[{"ts":"1700000002.000002","attachments":[{"service_name":"Giphy","image_url":%q}]}]}`, raw)
			h.teams["TTESTA"].images = h.teams["TTESTA"].client
			for _, path := range []string{"slack/emoji/media?account=TTESTA&name=custom", "media/" + slackChat + "/1700000002.000002"} {
				w := request(h, "GET", path, "")
				if w.Code != http.StatusNotFound {
					t.Fatalf("unsafe media not rejected: status %d", w.Code)
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.imagePaths) != 0 {
				t.Fatal("non-Slack URL reached transport")
			}
		})
	}
	for _, raw := range []string{"https://emoji.slack-edge.com/image", "https://files.slack.com/image", "https://p1.slack-imgs.com/image"} {
		if _, ok := slackImageURL(raw); !ok {
			t.Fatal("Slack CDN positive control rejected")
		}
	}
}

func TestIGSH670MediaPublicAddresses(t *testing.T) {
	for _, tc := range []struct {
		ip   string
		want bool
	}{
		{"1.1.1.1", true}, {"2606:4700:4700::1111", true},
		{"127.0.0.1", false}, {"10.0.0.1", false}, {"172.16.0.1", false}, {"192.168.0.1", false},
		{"169.254.169.254", false}, {"100.64.0.1", false}, {"0.0.0.0", false}, {"224.0.0.1", false},
		{"::1", false}, {"::", false}, {"fe80::1", false}, {"fc00::1", false}, {"::ffff:127.0.0.1", false},
		{"2001:db8::1", false}, {"64:ff9b::a00:1", false},
	} {
		t.Run(tc.ip, func(t *testing.T) {
			if publicSlackImageIP(netip.MustParseAddr(tc.ip)) != tc.want {
				t.Fatal("image destination address classification mismatch")
			}
		})
	}
	client := newSlackImageClient()
	transport := client.Transport.(*http.Transport)
	if transport.Proxy != nil || transport.DialContext == nil || transport.DialTLSContext != nil || transport.DialTLS != nil || client.Jar != nil {
		t.Fatal("image transport bypasses public-only dialer")
	}
}

func TestIGSH670EmojiMediaBoundsAndRedirects(t *testing.T) {
	for _, tc := range []struct {
		name, mime, redirect string
		size, status, want   int
	}{
		{"exact-limit", "image/png", "", 1 << 20, 200, 200},
		{"over-limit", "image/png", "", (1 << 20) + 1, 200, 404},
		{"empty", "image/png", "", 0, 200, 404},
		{"not-image", "text/html", "", 20, 200, 404},
		{"svg", "image/svg+xml", "", 20, 200, 404},
		{"foreign-redirect", "image/png", "https://example.invalid/image", 20, 302, 404},
		{"private-redirect", "image/png", "https://127.0.0.1/image", 20, 302, 404},
		{"unavailable", "image/png", "", 20, 404, 404},
		{"unauthorized", "image/png", "", 20, 401, 401},
		{"forbidden", "image/png", "", 20, 403, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			f.emoji = map[string]string{"custom": "https://icons.slack-edge.com/custom"}
			f.imageBody, f.imageType, f.imageStatus, f.imageRedirect = strings.Repeat("x", tc.size), tc.mime, tc.status, tc.redirect
			team := h.teams["TTESTA"]
			team.images = team.client
			w := request(h, "GET", "slack/emoji/media?account=TTESTA&name=custom", "")
			f.mu.Lock()
			defer f.mu.Unlock()
			if w.Code != tc.want || len(f.imagePaths) != 1 {
				t.Fatalf("image bounds/redirect status %d, want %d", w.Code, tc.want)
			}
			if tc.want == 200 && w.Body.Len() != tc.size {
				t.Fatal("image bytes truncated")
			}
		})
	}
}

func TestIGSH670GiphyAttachmentRows(t *testing.T) {
	for _, tc := range []struct {
		name, extra, mime, filename string
	}{
		{"service-inference", "", "image/gif", "attachment.gif"},
		{"explicit-mime", `,"image_mimetype":"image/gif; charset=binary"`, "image/gif", "attachment.gif"},
		{"file-priority", ``, "application/pdf", "fixture.pdf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f := newFixtureHub(t)
			files := ""
			if tc.name == "file-priority" {
				files = `,"files":[{"name":"fixture.pdf","mimetype":"application/pdf","size":3}]`
			}
			message := fmt.Sprintf(`{"ts":"1700000002.000002","user":"U1","text":"fixture","reply_count":1,"reactions":[{"name":"custom_fixture","count":2},{"name":"thumbsup::skin-tone-2","count":1}],"attachments":[{"service_name":"other"},{"service_name":"Giphy","image_url":"https://icons.slack-edge.com/original.gif","title":"fixture title","fallback":"fixture fallback"%s},{"service_name":"Giphy","image_url":"https://icons.slack-edge.com/ignored.gif"}]%s}`, tc.extra, files)
			f.historyBody = `{"ok":true,"messages":[` + message + `]}`
			f.repliesBody = `{"ok":true,"messages":[` + message + `,` + strings.ReplaceAll(strings.ReplaceAll(message, `"ts":"1700000002.000002"`, `"ts":"1700000002.500002","thread_ts":"1700000002.000002"`), `"reply_count":1`, `"reply_count":0`) + `]}`
			rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat), ""))
			if len(rows) != 2 {
				t.Fatal("history or reply attachment row missing")
			}
			for _, row := range rows {
				kind := "image"
				if tc.name == "file-priority" {
					kind = "document"
				}
				if row["MediaType"] != kind || row["MimeType"] != tc.mime || row["Filename"] != tc.filename || row["Text"] != "fixture" || row["ChatJID"] != slackChat {
					t.Fatal("attachment metadata or file precedence lost")
				}
				attachments := row["attachments"].([]any)
				image := attachments[1].(map[string]any)
				if image["service_name"] != "Giphy" || image["image_url"] != "https://icons.slack-edge.com/original.gif" || image["image_mimetype"] != "image/gif" || image["title"] != "fixture title" || image["fallback"] != "fixture fallback" {
					t.Fatal("original GIF attachment fields lost")
				}
				reactions := row["reactions"].([]any)
				if len(reactions) != 2 || reactions[0].(map[string]any)["name"] != "custom_fixture" || reactions[0].(map[string]any)["count"] != float64(2) || reactions[1].(map[string]any)["name"] != "thumbsup::skin-tone-2" {
					t.Fatal("Slack reaction names or counts lost")
				}
			}
		})
	}
}

func TestIGSH670AttachmentMediaRoute(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		want        int
		file, empty bool
	}{
		{name: "original-gif", status: 200, want: 200},
		{name: "pending", status: 202, want: 202},
		{name: "temporary-failure", status: 503, want: 202},
		{name: "missing-image", status: 404, want: 404},
		{name: "no-image", status: 200, want: 404, empty: true},
		{name: "file-priority", status: 200, want: 200, file: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			f.imageBody, f.imageType, f.imageStatus = "GIF89a-original", "image/gif", tc.status
			imageURL := "https://icons.slack-edge.com/original.gif"
			if tc.empty {
				imageURL = ""
			}
			files := ""
			wantPath := "/original.gif"
			if tc.file {
				files = `,"files":[{"name":"fixture.gif","mimetype":"image/gif","size":14,"url_private_download":"https://files.slack.com/file.gif"}]`
				f.imageAuth, f.imageCookie = "Bearer fixture-token-a", "d=fixture-cookie-override"
				wantPath = "/file.gif"
			}
			f.historyBody = fmt.Sprintf(`{"ok":true,"messages":[{"ts":"1700000002.000002","attachments":[{"service_name":"Giphy","image_url":%q,"thumb_url":"https://icons.slack-edge.com/static.png"}]%s}]}`, imageURL, files)
			h.teams["TTESTA"].images = h.teams["TTESTA"].client
			w := request(h, "GET", "media/"+url.PathEscape(slackChat)+"/1700000002.000002", "")
			if w.Code != tc.want {
				t.Fatalf("attachment media status %d, want %d", w.Code, tc.want)
			}
			if tc.want == 200 && (w.Body.String() != f.imageBody || w.Header().Get("Content-Type") != "image/gif") {
				t.Fatal("original attachment bytes or MIME lost")
			}
			if tc.want == 202 && w.Header().Get("Retry-After") == "" {
				t.Fatal("pending attachment retry header missing")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if tc.empty && len(f.imagePaths) != 0 {
				t.Fatal("empty attachment URL fetched")
			}
			if !tc.empty && !reflect.DeepEqual(f.imagePaths, []string{wantPath}) {
				t.Fatal("wrong attachment or file fetched")
			}
		})
	}
}

func TestIGSH670CustomReactions(t *testing.T) {
	for _, tc := range []struct {
		emoji, wantName string
		want            int
	}{
		{"custom_fixture", "custom_fixture", 200},
		{":custom_fixture:", "custom_fixture", 200},
		{"thumbsup::skin-tone-2", "thumbsup::skin-tone-2", 200},
		{"👀", "eyes", 200},
		{"\ue000", "", 400},
		{"\U000f0000", "", 400},
		{"bad name", "", 400},
		{"https://example.invalid", "", 400},
	} {
		t.Run(tc.emoji, func(t *testing.T) {
			h, f := newFixtureHub(t)
			body, _ := json.Marshal(map[string]string{"chat": slackChat, "msg": "1700000002.000002", "emoji": tc.emoji, "client_id": "fixture-custom-react"})
			for range 2 {
				if w := request(h, "POST", "react", string(body)); w.Code != tc.want {
					t.Fatalf("custom reaction status %d, want %d", w.Code, tc.want)
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if tc.want == 200 {
				if f.calls["reactions.add"] != 1 || f.forms["reactions.add"][0].Get("name") != tc.wantName {
					t.Fatal("custom name translation or idempotency lost")
				}
			} else if f.calls["reactions.add"] != 0 {
				t.Fatal("invalid reaction reached Slack")
			}
		})
	}
}

func TestIGSH670AttachmentTransportFailure(t *testing.T) {
	h, f := newFixtureHub(t)
	f.historyBody = `{"ok":true,"messages":[{"ts":"1700000002.000002","attachments":[{"image_url":"https://emoji.slack-edge.com/fixture.gif"}]}]}`
	h.teams["TTESTA"].images.Transport = workspaceIconTransport(func(*http.Request) (*http.Response, error) {
		return nil, io.ErrUnexpectedEOF
	})
	if w := request(h, "GET", "media/"+slackChat+"/1700000002.000002", ""); w.Code != http.StatusAccepted {
		t.Fatal("transient attachment failure not pending")
	}
	if _, err := dialSlackImage(context.Background(), "tcp", "127.0.0.1:80"); err == nil {
		t.Fatal("image dialer accepted non-TLS port")
	}
}

func TestIGSH670EmojiMediaCredentials(t *testing.T) {
	for _, host := range []string{"icons.slack-edge.com", "files.slack.com"} {
		t.Run(host, func(t *testing.T) {
			h, f := newWorkspaceIconHub(t)
			f.emoji = map[string]string{"custom": "https://" + host + "/custom.png"}
			if host == "files.slack.com" {
				f.imageAuth, f.imageCookie = "Bearer fixture-token-a", "d=fixture-cookie-override"
			}
			h.teams["TTESTA"].images = h.teams["TTESTA"].client
			w := request(h, "GET", "slack/emoji/media?account=TTESTA&name=custom", "")
			if w.Code != 200 || w.Body.String() != f.imageBody {
				t.Fatal("emoji media installation authentication failed")
			}
		})
	}
}

func TestIGSH670AttachmentReplyMedia(t *testing.T) {
	h, f := newWorkspaceIconHub(t)
	f.historyBody = `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","reply_count":1}]}`
	f.repliesBody = `{"ok":true,"messages":[{"ts":"1700000001.000001"},{"ts":"1700000002.000002","thread_ts":"1700000001.000001","user":"U1","attachments":[{"service_name":"Giphy","image_url":"https://icons.slack-edge.com/reply.gif"}]}]}`
	f.imageBody, f.imageType = "GIF89a-reply", "image/gif"
	h.teams["TTESTA"].images = h.teams["TTESTA"].client
	decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat), ""))
	w := request(h, "GET", "media/"+slackChat+"/1700000002.000002", "")
	if w.Code != 200 || w.Body.String() != f.imageBody || w.Header().Get("Content-Type") != "image/gif" {
		t.Fatal("thread reply image unavailable through media route")
	}
	f.mu.Lock()
	calls := f.calls[repliesMethod]
	f.mu.Unlock()
	if calls != 1 {
		t.Fatal("listed reply media repeated the Slack message lookup")
	}
	h.teams["TTESTA"].mediaCache.ttl = -time.Second
	w = request(h, "GET", "media/"+slackChat+"/1700000002.000002", "")
	if w.Code != 200 || w.Body.String() != f.imageBody {
		t.Fatal("expired reply media metadata did not fall back to Slack")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	forms := f.forms[repliesMethod]
	if len(forms) != 2 || forms[1].Get("ts") != "1700000001.000001" || forms[1].Get("oldest") != "1700000002.000002" || forms[1].Get("latest") != "1700000002.000002" {
		t.Fatal("thread media lookup did not use reply parent and exact timestamp")
	}
}

func TestIGSH670LiveAttachmentRows(t *testing.T) {
	h, f := newFixtureHub(t)
	decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat), ""))
	h.pollSlack(context.Background())
	f.mu.Lock()
	f.latest = "1700000003.000003"
	f.historyBody = `{"ok":true,"messages":[{"ts":"1700000003.000003","user":"U1","text":"fixture","reactions":[{"name":"custom_fixture","count":2}],"attachments":[{"service_name":"Giphy","image_url":"https://icons.slack-edge.com/live.gif"}]}]}`
	f.mu.Unlock()
	h.pollSlack(context.Background())
	h.events.mu.Lock()
	notified := false
	for _, event := range h.events.ring {
		if event.Chat == slackChat && event.Kind == "msg" {
			notified = true
		}
	}
	h.events.mu.Unlock()
	rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat), ""))
	if !notified || len(rows) != 1 || rows[0]["MsgID"] != "1700000003.000003" || rows[0]["MimeType"] != "image/gif" || rows[0]["reactions"] == nil || rows[0]["attachments"] == nil {
		t.Fatal("live notification did not refresh attachment and reaction fields")
	}
}

func TestIGSH670ImageDeclaredSizeLimit(t *testing.T) {
	for _, attachment := range []bool{false, true} {
		t.Run(fmt.Sprint(attachment), func(t *testing.T) {
			team := newSlackTeam("TTESTA", slack.WorkspaceToken{}, "")
			limit := int64(slackEmojiMaxBytes)
			if attachment {
				limit = slackAttachmentMaxBytes
			}
			team.images.Transport = workspaceIconTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/png"}}, ContentLength: limit + 1, Body: io.NopCloser(strings.NewReader("fixture"))}, nil
			})
			if _, _, status, _ := team.fetchImage(context.Background(), "https://emoji.slack-edge.com/image", limit); status != http.StatusNotFound {
				t.Fatal("declared oversized image accepted")
			}
		})
	}
}

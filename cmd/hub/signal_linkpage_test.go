package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

func mintSignalLinkPage(t *testing.T, h *hub) string {
	t.Helper()
	w := request(h, "POST", "signal/link-page", "")
	var result map[string]string
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json; charset=utf-8" || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result) != 1 {
		t.Fatalf("mint response: %d %s", w.Code, w.Body.String())
	}
	linkPageHeaders(t, w)
	u, err := url.Parse(result["url"])
	if err != nil || u.Scheme != "https" || u.Host != "example.com" || u.RawQuery != "" || u.Fragment != "" || !strings.HasPrefix(u.Path, "/link/signal/") {
		t.Fatal("mint did not return an HTTPS Signal page URL on the request host")
	}
	token := strings.TrimPrefix(u.Path, "/link/signal/")
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(decoded) != 32 || base64.RawURLEncoding.EncodeToString(decoded) != token {
		t.Fatal("link token is not 32 bytes encoded as unpadded base64url")
	}
	return u.Path
}

func currentSignalLinkPage(t *testing.T, h *hub) (string, time.Time) {
	t.Helper()
	w := request(h, "GET", "signal/link-page", "")
	var result map[string]string
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json; charset=utf-8" || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result) != 2 {
		t.Fatalf("current page response: %d %s", w.Code, w.Body.String())
	}
	linkPageHeaders(t, w)
	u, err := url.Parse(result["url"])
	if err != nil || u.Scheme != "https" || u.Host != "example.com" || u.RawQuery != "" || u.Fragment != "" || !strings.HasPrefix(u.Path, "/link/signal/") {
		t.Fatal("current page did not return an HTTPS Signal page URL on the request host")
	}
	expires, err := time.Parse(time.RFC3339, result["expires"])
	if err != nil {
		t.Fatal("current page expiry is not RFC3339")
	}
	return u.Path, expires
}

func TestSignalLinkPageRequiresBearerAndSupportedMethods(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		t.Error("Signal mint fell through to WhatsApp")
	})
	for _, method := range []string{"GET", "POST"} {
		for _, authorization := range []string{"", "Bearer fixture-wrong-key"} {
			r := httptest.NewRequest(method, "/v1/wazig/signal/link-page", nil)
			r.Header.Set("Authorization", authorization)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 401 || strings.Contains(w.Body.String(), "https://") {
				t.Fatal("unauthorized request returned a URL")
			}
			linkPageHeaders(t, w)
		}
	}
	for _, method := range []string{"HEAD", "PUT", "PATCH", "DELETE", "OPTIONS"} {
		w := request(h, method, "signal/link-page", "")
		if w.Code != 404 {
			t.Fatalf("mint accepted %s or changed the token", method)
		}
		linkPageHeaders(t, w)
	}
	now := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	h.signal.linkPageNow = func() time.Time { return now }
	path := mintSignalLinkPage(t, h)
	current, expires := currentSignalLinkPage(t, h)
	if current != path || !expires.Equal(now.Add(24*time.Hour)) || f.count("listAccounts") != 0 || f.count("startLink") != 0 {
		t.Fatal("mint expiry is not 24 hours ahead or mint contacted Signal")
	}
	for _, method := range []string{"GET", "POST"} {
		for _, authorization := range []string{"", "Bearer fixture-wrong-key"} {
			r := httptest.NewRequest(method, "/v1/wazig/signal/link-page", nil)
			r.Header.Set("Authorization", authorization)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 401 || strings.Contains(w.Body.String(), "https://") {
				t.Fatal("unauthorized request exposed a live page URL")
			}
			linkPageHeaders(t, w)
		}
	}
	if current, _ := currentSignalLinkPage(t, h); current != path {
		t.Fatal("unauthorized request changed the newest token")
	}
}

func TestSignalLinkPageMintHost(t *testing.T) {
	h, _ := newSignalFixtureHub(t)
	r := httptest.NewRequest("POST", "/v1/wazig/signal/link-page", nil)
	r.Host = "hub.example.invalid:8443"
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("X-Forwarded-Host", "untrusted.example.invalid")
	r.Header.Set("X-Forwarded-Proto", "http")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var result map[string]string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || !strings.HasPrefix(result["url"], "https://hub.example.invalid:8443/link/signal/") {
		t.Fatal("mint did not use HTTPS and the request host")
	}
	r.Method = "GET"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var current map[string]string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &current) != nil || current["url"] != result["url"] {
		t.Fatal("GET did not use HTTPS and the request host")
	}
}

func TestSignalLinkPagePublicHTMLAndLinked(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	f.mu.Lock()
	f.linked = false
	f.mu.Unlock()
	path := mintSignalLinkPage(t, h)
	w := linkPageRequest(h, "GET", path, "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("page response: %d %s", w.Code, w.Body.String())
	}
	linkPageHeaders(t, w)
	for _, text := range []string{
		"<title>Link Signal</title>",
		"Open Signal &gt; Settings &gt; Linked devices &gt; Link new device and scan this code.",
		`name="viewport"`,
		`<img id="code" alt="Signal linking QR code" hidden>`,
	} {
		if !strings.Contains(w.Body.String(), text) {
			t.Fatalf("page is missing %q", text)
		}
	}
	for _, private := range []string{"sgnl://", signalFixtureURI, signalFixtureAccount, testKey, `<script src=`, `src="http`, `href="http`} {
		if strings.Contains(w.Body.String(), private) {
			t.Fatalf("page contains private data or an external asset: %q", private)
		}
	}
	authenticated := request(h, "GET", "signal/link", "")
	var status map[string]string
	if authenticated.Code != 200 || json.Unmarshal(authenticated.Body.Bytes(), &status) != nil || status["uri"] != signalFixtureURI {
		t.Fatal("private URI absence check lacks a pending URI positive control")
	}
	if f.count("startLink") != 1 {
		t.Fatal("HTML and authenticated status did not share the pending link")
	}
	f.mu.Lock()
	f.linked = true
	f.mu.Unlock()
	w = linkPageRequest(h, "GET", path, "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/html; charset=utf-8" || w.Body.String() != signalLinkedPageHTML || strings.Contains(w.Body.String(), "<img") || strings.Contains(w.Body.String(), "refresh") {
		t.Fatal("page did not switch to a plain linked sentence")
	}
	linkPageHeaders(t, w)
}

func TestSignalLinkPageCachedShell(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	f.mu.Lock()
	f.linked = false
	f.mu.Unlock()
	path := mintSignalLinkPage(t, h)
	w := linkPageRequest(h, "GET", path, "")
	if w.Code != 200 {
		t.Fatal("link page did not return HTML")
	}
	body := w.Body.String()
	staticImage := regexp.MustCompile(`(?i)<img\b[^>]*\s(?:src|srcset)\s*=`)
	if !staticImage.MatchString(`<img src="fixture.png">`) {
		t.Fatal("static image check lacks a positive control")
	}
	if staticImage.MatchString(body) {
		t.Error("cached HTML contains a static image source")
	}
	if strings.Contains(body, `http-equiv="refresh"`) {
		t.Error("cached shell reloads instead of retaining the last good code")
	}
	if !strings.Contains(body, `const pngPath = "`+path+`.png";`) {
		t.Error("cached shell is missing its PNG path")
	}
	for _, text := range []string{
		"<script>",
		`fetch(pngPath + "?t=" + Date.now())`,
		"response.status === 404",
		"Signal is linked. You can close this page.",
		"if (!response.ok) return;",
		"URL.createObjectURL(await response.blob())",
		"URL.revokeObjectURL(previousURL)",
		"refreshCode();",
		"setInterval(refreshCode, 5000);",
	} {
		if !strings.Contains(body, text) {
			t.Errorf("cached shell is missing %q", text)
		}
	}
}

func TestSignalLinkPNGLinkedState(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	f.mu.Lock()
	f.linked = false
	f.mu.Unlock()
	path := mintSignalLinkPage(t, h)
	for i := range 2 {
		w := linkPageRequest(h, "GET", fmt.Sprintf("%s.png?t=%d", path, i), "")
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
			t.Fatal("unlinked cache-busted QR did not return image/png")
		}
		if _, err := png.Decode(bytes.NewReader(w.Body.Bytes())); err != nil {
			t.Fatal("unlinked cache-busted QR is not a valid PNG")
		}
		linkPageHeaders(t, w)
	}
	f.mu.Lock()
	f.linked = true
	f.mu.Unlock()
	for i := range 3 {
		w := linkPageRequest(h, "GET", fmt.Sprintf("%s.png?t=%d", path, i+2), "")
		if w.Code != 404 || w.Body.String() != "{\"error\":\"Signal already linked\"}\n" || w.Header().Get("Content-Type") == "image/png" {
			t.Fatal("linked cache-busted QR did not keep returning 404 Signal already linked")
		}
		linkPageHeaders(t, w)
	}
}

func TestSignalLinkPagePublicInvalidAndExpired(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	f.mu.Lock()
	f.linked = false
	f.mu.Unlock()
	now := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	h.signal.linkPageNow = func() time.Time { return now }
	path := mintSignalLinkPage(t, h)
	for _, suffix := range []string{"", ".png"} {
		w := linkPageRequest(h, "GET", "/link/signal/fixture-unknown"+suffix, "")
		if w.Code != 404 || w.Body.String() != "{\"error\":\"not found\"}\n" {
			t.Fatal("unknown token disclosed link state")
		}
		linkPageHeaders(t, w)
	}
	if f.count("listAccounts") != 0 {
		t.Fatal("unknown token reached Signal")
	}
	now = now.Add(24*time.Hour - time.Nanosecond)
	for _, suffix := range []string{"", ".png"} {
		if w := linkPageRequest(h, "GET", path+suffix, ""); w.Code != 200 {
			t.Fatal("link expired early")
		}
	}
	calls := f.count("listAccounts")
	now = now.Add(time.Nanosecond)
	for _, suffix := range []string{"", ".png"} {
		w := linkPageRequest(h, "GET", path+suffix, "")
		if w.Code != 404 || w.Body.String() != "{\"error\":\"not found\"}\n" {
			t.Fatal("expired token disclosed link state")
		}
		linkPageHeaders(t, w)
	}
	if f.count("listAccounts") != calls {
		t.Fatal("expired token reached Signal")
	}
}

func TestSignalLinkPagePublicKeepsTokensAndCoexistsWithTelegram(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	f.mu.Lock()
	f.linked = false
	f.mu.Unlock()
	telegramHub, _ := newTelegramFixtureHub(t)
	h.telegram = telegramHub.telegram
	telegramPath, _ := mintTelegramLinkPage(t, h)
	old := mintSignalLinkPage(t, h)
	path := mintSignalLinkPage(t, h)
	if old == path {
		t.Fatal("mint reused a link token")
	}
	for range 2 {
		for _, page := range []string{old, path} {
			w := linkPageRequest(h, "GET", page, "")
			if w.Code != 200 || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
				t.Fatalf("minted page response: %d, want 200 HTML", w.Code)
			}
		}
	}
	for _, page := range []string{old, path} {
		w := linkPageRequest(h, "GET", page+".png", "")
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
			t.Fatal("mint invalidated another token's QR")
		}
	}
	if w := linkPageRequest(h, "GET", "/link/signal/fixture-unknown", ""); w.Code != 404 {
		t.Fatal("unknown token was accepted")
	}
	w := linkPageRequest(h, "GET", telegramPath, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "<title>Link Telegram</title>") {
		t.Fatal("Signal routing changed the Telegram page")
	}
}

func TestSignalLinkPagePublicUnknownRoutes(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	path := mintSignalLinkPage(t, h)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/link/signal/"},
		{"GET", path + "/"},
		{"GET", path + "/status"},
		{"GET", path + ".png/extra"},
		{"GET", path + ".png.png"},
		{"POST", path},
		{"HEAD", path},
		{"POST", path + ".png"},
		{"HEAD", path + ".png"},
	} {
		w := linkPageRequest(h, tc.method, tc.path, "")
		if w.Code != 404 || w.Body.String() != "{\"error\":\"not found\"}\n" {
			t.Fatalf("unexpected route accepted: %s %s", tc.method, tc.path)
		}
		linkPageHeaders(t, w)
	}
	if f.count("listAccounts") != 0 {
		t.Fatal("unknown route reached Signal")
	}
}

func TestSignalLinkPagePNGMatchesAuthenticatedQR(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	f.mu.Lock()
	f.linked = false
	f.mu.Unlock()
	path := mintSignalLinkPage(t, h)
	for range 2 {
		w := linkPageRequest(h, "GET", path+".png", "")
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
			t.Fatal("page QR is not a PNG")
		}
		linkPageHeaders(t, w)
		if _, err := png.Decode(bytes.NewReader(w.Body.Bytes())); err != nil {
			t.Fatal("page QR contains invalid PNG data")
		}
		authenticated := request(h, "GET", "signal/link.png", "")
		if authenticated.Code != 200 || !bytes.Equal(w.Body.Bytes(), authenticated.Body.Bytes()) {
			t.Fatal("page QR differs from the authenticated QR for the stub daemon's URI")
		}
	}
	if f.count("startLink") != 1 {
		t.Fatal("page QR did not reuse the cached link URI")
	}
	h.signal.linkMu.Lock()
	h.signal.linkAt = time.Now().Add(-61 * time.Second)
	h.signal.linkMu.Unlock()
	if w := linkPageRequest(h, "GET", path+".png", ""); w.Code != 200 || f.count("startLink") != 2 {
		t.Fatal("page QR did not refresh the expired cached link")
	}
	f.mu.Lock()
	f.linked = true
	f.mu.Unlock()
	w := linkPageRequest(h, "GET", path+".png", "")
	if w.Code != 404 || w.Header().Get("Content-Type") == "image/png" || strings.Contains(w.Body.String(), "sgnl://") {
		t.Fatal("page QR exposed after Signal linked")
	}
	linkPageHeaders(t, w)
}

func TestSignalLinkPagePublicDisabled(t *testing.T) {
	h, _ := newTelegramFixtureHub(t)
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		t.Error("disabled Signal link page fell through to WhatsApp")
	})
	responses := []*httptest.ResponseRecorder{
		request(h, "POST", "signal/link-page", ""),
		request(h, "GET", "signal/link-page", ""),
		linkPageRequest(h, "GET", "/link/signal/fixture-token", ""),
		linkPageRequest(h, "GET", "/link/signal/fixture-token.png", ""),
	}
	for _, w := range responses {
		if w.Code != 404 || w.Body.String() != "{\"error\":\"not found\"}\n" {
			t.Fatal("disabled Signal link route is not 404")
		}
		linkPageHeaders(t, w)
	}
}

func TestSignalLinkPagePublicTokenAndURINotLogged(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	f.mu.Lock()
	f.linked = false
	f.mu.Unlock()
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	path := mintSignalLinkPage(t, h)
	for _, suffix := range []string{"", ".png", "/unknown"} {
		linkPageRequest(h, "GET", path+suffix, "")
	}
	request(h, "GET", "signal/link", "")
	request(h, "GET", "signal/link-page", "")
	for _, private := range []string{strings.TrimPrefix(path, "/link/signal/"), "sgnl://", signalFixtureURI, signalFixtureAccount, testKey} {
		if strings.Contains(output.String(), private) {
			t.Fatal("link token, URI, account or bearer key exposed in request logs")
		}
	}
	if !strings.Contains(output.String(), "path=/link/...") {
		t.Fatal("link log redaction has no positive control")
	}
}

func TestSignalLinkPagePublicBoundedTokens(t *testing.T) {
	h, _ := newSignalFixtureHub(t)
	var paths []string
	for range 9 {
		path := mintSignalLinkPage(t, h)
		for _, previous := range paths {
			if previous == path {
				t.Fatal("mint reused a link token")
			}
		}
		paths = append(paths, path)
		live := 0
		for i, page := range paths {
			w := linkPageRequest(h, "GET", page, "")
			if i < len(paths)-8 {
				if w.Code != 404 {
					t.Fatal("oldest token was not evicted")
				}
				continue
			}
			if w.Code != 200 || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
				t.Fatal("live token did not return HTML")
			}
			live++
		}
		if live != min(len(paths), 8) {
			t.Fatalf("live pages = %d, want %d", live, min(len(paths), 8))
		}
	}
	if w := linkPageRequest(h, "GET", paths[0]+".png", ""); w.Code != 404 {
		t.Fatal("evicted token still exposes a QR")
	}
}

func TestSignalLinkPagePersistsAfterRestart(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	first := mintSignalLinkPage(t, h)
	second := mintSignalLinkPage(t, h)
	_, expires := currentSignalLinkPage(t, h)
	var dbPath string
	if h.signal.store.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&dbPath) != nil {
		t.Fatal("Signal DB path unavailable")
	}
	h.signal.close()
	restarted := newHub(testKey)
	var err error
	restarted.signal, err = newSignalProvider(f.url, dbPath, restarted.events)
	if err != nil {
		t.Fatal("Signal provider restart failed")
	}
	t.Cleanup(restarted.signal.close)
	for _, page := range []string{first, second} {
		w := linkPageRequest(restarted, "GET", page, "")
		if w.Code != 200 || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
			t.Fatal("minted token did not survive restart")
		}
	}
	current, restoredExpiry := currentSignalLinkPage(t, restarted)
	if current != second || !restoredExpiry.Equal(expires) {
		t.Fatal("restart changed the newest page or its expiry")
	}
	for range 7 {
		mintSignalLinkPage(t, restarted)
	}
	if w := linkPageRequest(restarted, "GET", first, ""); w.Code != 404 {
		t.Fatal("restart did not preserve oldest-first eviction")
	}
	if w := linkPageRequest(restarted, "GET", second, ""); w.Code != 200 {
		t.Fatal("restart evicted a newer token too soon")
	}
}

func TestSignalLinkPageGETDoesNotMint(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	w := request(h, "GET", "signal/link-page", "")
	if w.Code != 404 {
		t.Fatal("GET minted a page when none existed")
	}
	linkPageHeaders(t, w)
	now := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	h.signal.linkPageNow = func() time.Time { return now }
	var paths []string
	for range 8 {
		paths = append(paths, mintSignalLinkPage(t, h))
		now = now.Add(time.Minute)
	}
	var before int
	if h.signal.store.db.QueryRow("SELECT COUNT(*) FROM signal_link_pages").Scan(&before) != nil || before != 8 {
		t.Fatal("mint count unavailable or not eight")
	}
	for range 3 {
		current, expires := currentSignalLinkPage(t, h)
		if current != paths[len(paths)-1] || !expires.Equal(now.Add(24*time.Hour-time.Minute)) {
			t.Fatal("GET did not return the newest live URL and original expiry")
		}
	}
	var after int
	if h.signal.store.db.QueryRow("SELECT COUNT(*) FROM signal_link_pages").Scan(&after) != nil || after != before {
		t.Fatal("GET changed the mint count")
	}
	if f.count("listAccounts") != 0 || f.count("startLink") != 0 {
		t.Fatal("GET contacted Signal")
	}
	for _, page := range paths {
		if w := linkPageRequest(h, "GET", page, ""); w.Code != 200 {
			t.Fatal("GET evicted or invalidated an existing token")
		}
	}
	mintSignalLinkPage(t, h)
	for i, page := range paths {
		want := 200
		if i == 0 {
			want = 404
		}
		if w := linkPageRequest(h, "GET", page, ""); w.Code != want {
			t.Fatal("GET changed the token eviction order")
		}
	}
}

func TestSignalLinkPageGETAndPublicExpire(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	now := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	h.signal.linkPageNow = func() time.Time { return now }
	first := mintSignalLinkPage(t, h)
	now = now.Add(time.Hour)
	second := mintSignalLinkPage(t, h)
	now = now.Add(23 * time.Hour)
	if w := linkPageRequest(h, "GET", first, ""); w.Code != 404 {
		t.Fatal("first token did not expire at 24 hours")
	}
	current, expires := currentSignalLinkPage(t, h)
	if current != second || !expires.Equal(now.Add(time.Hour)) {
		t.Fatal("expiry of an older token changed the newest live page")
	}
	if w := linkPageRequest(h, "GET", second, ""); w.Code != 200 {
		t.Fatal("older token expiry invalidated the newer token")
	}
	calls := f.count("listAccounts")
	now = now.Add(time.Hour + time.Nanosecond)
	for _, page := range []string{first, second} {
		for _, suffix := range []string{"", ".png"} {
			w := linkPageRequest(h, "GET", page+suffix, "")
			if w.Code != 404 {
				t.Fatal("expired token was accepted")
			}
			linkPageHeaders(t, w)
		}
	}
	w := request(h, "GET", "signal/link-page", "")
	if w.Code != 404 {
		t.Fatal("GET returned an expired page")
	}
	linkPageHeaders(t, w)
	if f.count("listAccounts") != calls {
		t.Fatal("expired token or GET reached Signal")
	}
	third := mintSignalLinkPage(t, h)
	current, _ = currentSignalLinkPage(t, h)
	if current != third {
		t.Fatal("mint after expiry did not create a new live page")
	}
	var live int
	if h.signal.store.db.QueryRow("SELECT COUNT(*) FROM signal_link_pages").Scan(&live) != nil || live != 1 {
		t.Fatal("mint retained expired tokens in the store")
	}
}

func TestSignalLinkPageRedeemingOneKeepsAnother(t *testing.T) {
	h, f := newSignalFixtureHub(t)
	f.mu.Lock()
	f.linked = false
	f.mu.Unlock()
	first := mintSignalLinkPage(t, h)
	second := mintSignalLinkPage(t, h)
	if first == second {
		t.Fatal("mint reused a link token")
	}
	w := linkPageRequest(h, "GET", first+".png", "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Fatal("first token did not expose the scan QR")
	}
	f.finish <- struct{}{}
	select {
	case <-f.finished:
	case <-time.After(5 * time.Second):
		t.Fatal("Signal finishLink did not complete")
	}
	if f.count("finishLink") != 1 {
		t.Fatal("Signal link was not redeemed exactly once")
	}
	w = linkPageRequest(h, "GET", second, "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/html; charset=utf-8" || w.Body.String() != signalLinkedPageHTML {
		t.Fatal("redeeming one token invalidated the other token")
	}
	current, _ := currentSignalLinkPage(t, h)
	if current != second {
		t.Fatal("redemption changed the newest live URL")
	}
}

func TestSignalLinkPageWithoutStore(t *testing.T) {
	h, _ := newSignalFixtureHub(t)
	store := h.signal.store
	h.signal.store = nil
	defer func() { h.signal.store = store }()
	first := mintSignalLinkPage(t, h)
	second := mintSignalLinkPage(t, h)
	for _, page := range []string{first, second} {
		if w := linkPageRequest(h, "GET", page, ""); w.Code != 200 {
			t.Fatal("in-memory token did not return a page")
		}
	}
	current, _ := currentSignalLinkPage(t, h)
	if current != second {
		t.Fatal("in-memory GET did not return the newest page")
	}
}

func TestSignalLinkPageFailedMintKeepsTokens(t *testing.T) {
	h, _ := newSignalFixtureHub(t)
	var paths []string
	for range 8 {
		paths = append(paths, mintSignalLinkPage(t, h))
	}
	if err := h.signal.store.db.Close(); err != nil {
		t.Fatal("Signal database close failed")
	}
	w := request(h, "POST", "signal/link-page", "")
	if w.Code != 500 || strings.Contains(w.Body.String(), "https://") {
		t.Fatal("failed persistence returned a minted URL")
	}
	for _, page := range paths {
		if w := linkPageRequest(h, "GET", page, ""); w.Code != 200 {
			t.Fatal("failed persistence invalidated an existing token")
		}
	}
	if current, _ := currentSignalLinkPage(t, h); current != paths[len(paths)-1] {
		t.Fatal("failed persistence changed the newest token")
	}
}

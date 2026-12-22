package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func linkPageRequest(h *hub, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func linkPageHeaders(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	for header, want := range map[string]string{
		"Cache-Control":   "no-store",
		"Referrer-Policy": "no-referrer",
		"X-Robots-Tag":    "noindex",
	} {
		if got := w.Header().Get(header); got != want {
			t.Fatalf("%s = %q, want %q", header, got, want)
		}
	}
}

func mintTelegramLinkPage(t *testing.T, h *hub) (string, time.Time) {
	t.Helper()
	w := request(h, "POST", "telegram/link-page", "")
	var result map[string]string
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json; charset=utf-8" || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result) != 2 {
		t.Fatalf("mint response status: %d", w.Code)
	}
	linkPageHeaders(t, w)
	if !strings.HasPrefix(result["path"], "/link/") {
		t.Fatal("mint did not return a link path")
	}
	token := strings.TrimPrefix(result["path"], "/link/")
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(decoded) != 32 || base64.RawURLEncoding.EncodeToString(decoded) != token {
		t.Fatal("link token is not 32 bytes encoded as unpadded base64url")
	}
	expires, err := time.Parse(time.RFC3339, result["expires"])
	if err != nil {
		t.Fatal("mint expiry is not RFC3339")
	}
	return result["path"], expires
}

func TestLinkPageMintRequiresBearer(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	w := linkPageRequest(h, "POST", "/v1/wazig/telegram/link-page", "")
	if w.Code != 401 || len(h.telegram.linkPages) != 0 || len(f.calls) != 0 {
		t.Fatal("unauthenticated mint was accepted or changed login state")
	}
	linkPageHeaders(t, w)
	now := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	h.telegram.linkPageNow = func() time.Time { return now }
	_, expires := mintTelegramLinkPage(t, h)
	if !expires.Equal(now.Add(24*time.Hour)) || len(f.calls) != 0 {
		t.Fatal("mint expiry is not 24 hours ahead or mint contacted Telegram")
	}
}

func TestLinkPageHTML(t *testing.T) {
	h, _ := newTelegramFixtureHub(t)
	path, _ := mintTelegramLinkPage(t, h)
	w := linkPageRequest(h, "GET", path, "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("page response: %d %s", w.Code, w.Body.String())
	}
	linkPageHeaders(t, w)
	for _, text := range []string{
		"<title>Link Telegram</title>",
		"On your phone open Telegram, Settings, Devices, Link Desktop Device, and scan this code.",
		"name=\"viewport\"",
		"<img",
		"const pngPath = base + 'qr.png';",
		"Date.now()",
		"base + 'status'",
		"setTimeout(poll, 3000)",
		"state.status !== 'unlinked'",
		"state.status !== 'password'",
		"type=\"password\"",
		"base + 'password'",
		"method: 'POST'",
		"JSON.stringify({password: password.value})",
		"error.textContent = failure.message",
		"qr.hidden",
		"Telegram is linked. You can close this page.",
	} {
		if !strings.Contains(w.Body.String(), text) {
			t.Fatalf("page is missing %q", text)
		}
	}
	if strings.Contains(w.Body.String(), "src=\"http") || strings.Contains(w.Body.String(), "href=\"http") {
		t.Fatal("page loads external assets")
	}
}

func TestTelegramLinkpageCachedShell(t *testing.T) {
	h, _ := newTelegramFixtureHub(t)
	path, _ := mintTelegramLinkPage(t, h)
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
	for _, text := range []string{
		"<script>",
		"const pngPath = base + 'qr.png';",
		`fetch(pngPath + "?t=" + Date.now())`,
		`if (response.status === 404) {
      qr.hidden = true;
      if (lastStatus === 'linked') {
        document.getElementById('instructions').hidden = true;
        document.getElementById('message').textContent = 'Telegram is linked. You can close this page.';
      }
      return;
    }`,
		"if (!response.ok) return;",
		"URL.createObjectURL(await response.blob())",
		"const previousURL = qr.src;",
		"qr.src = nextURL;",
		"qr.hidden = lastStatus !== 'unlinked';",
		"URL.revokeObjectURL(previousURL)",
		"refreshCode();\nsetInterval(refreshCode, 5000);",
	} {
		if !strings.Contains(body, text) {
			t.Errorf("cached shell is missing %q", text)
		}
	}
}

func TestTelegramLinkpageRefreshStatus(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("Node.js is required to test link-page JavaScript")
	}
	const harness = `
const assert = require('node:assert/strict');
const vm = require('node:vm');
const html = require('node:fs').readFileSync(0, 'utf8');
const [status, codeText, timing] = process.argv.slice(1);
const code = Number(codeText);
const elements = {};
const context = vm.createContext({
  location: {pathname: '/link/fixture'},
  document: {getElementById(id) {
    if (!elements[id]) {
      const tag = html.match(new RegExp('<[^>]+\\bid="' + id + '"[^>]*>'));
      assert.ok(tag, 'missing element: ' + id);
      elements[id] = {
        hidden: /\bhidden\b/.test(tag[0]), textContent: '', src: '',
        querySelector() { return {}; }, addEventListener() {},
        removeAttribute(name) { this[name] = ''; }
      };
    }
    return elements[id];
  }},
  fetch: () => new Promise(() => {}),
  URL: {createObjectURL: () => 'blob:fixture', revokeObjectURL() {}},
  setInterval(fn, delay) { assert.equal(delay, 5000); },
  setTimeout() {}
});
vm.runInContext(html.match(/<script>([\s\S]*?)<\/script>/)[1], context);
for (const id of ['instructions', 'message']) context.document.getElementById(id);
(async () => {
  let currentStatus = timing === 'inflight' ? 'unlinked' : status;
  let finishImage;
  let imageFetches = 0;
  context.fetch = async url => {
    if (url.endsWith('/status')) {
      return {ok: true, json: async () => ({status: currentStatus})};
    }
    assert.match(url, /\/qr\.png\?t=\d+$/);
    imageFetches++;
    return new Promise(resolve => { finishImage = resolve; });
  };
  if (status !== 'unknown') await context.update();
  const refresh = context.refreshCode();
  if (timing === 'inflight') {
    currentStatus = status;
    await context.update();
  }
  assert.equal(elements.login.hidden, status !== 'password', 'password form must appear after status update');
  const message = status === 'linked' ? 'Telegram is linked. You can close this page.' : 'Keep status message';
  elements.message.textContent = message;
  finishImage({status: code, ok: code === 200, blob: async () => ({})});
  await refresh;
  assert.equal(imageFetches, 1, 'refresh must fetch even when status is unknown or linked');
  assert.equal(elements.qr.hidden, code !== 200 || status !== 'unlinked', 'QR must stay hidden outside unlinked status');
  assert.equal(elements.message.textContent, message, 'refresh must not announce linked outside linked status');
  assert.equal(elements.login.hidden, status !== 'password', 'refresh must preserve the password form');
  if (status !== 'linked') assert.equal(elements.instructions.hidden, false, 'refresh must preserve instructions');
})().catch(error => { console.error(error.message); process.exitCode = 1; });
`
	for _, status := range []string{"unknown", "unlinked", "password", "linked"} {
		for _, code := range []string{"200", "404"} {
			for _, timing := range []string{"settled", "inflight"} {
				if status == "unknown" && timing == "inflight" {
					continue
				}
				t.Run(status+"/"+code+"/"+timing, func(t *testing.T) {
					cmd := exec.Command(node, "-e", harness, status, code, timing)
					cmd.Stdin = strings.NewReader(telegramLinkPageHTML)
					if output, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("page behavior: %v\n%s", err, output)
					}
				})
			}
		}
	}
}

func TestTelegramLinkpagePNGLinkedState(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	f.link = telegramLink{Status: "unlinked", URI: telegramFixtureURI}
	path, _ := mintTelegramLinkPage(t, h)
	for _, query := range []string{"?t=0", "?t=1"} {
		w := linkPageRequest(h, "GET", path+"/qr.png"+query, "")
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
			t.Fatal("unlinked cache-busted QR did not return image/png")
		}
		if _, err := png.Decode(bytes.NewReader(w.Body.Bytes())); err != nil {
			t.Fatal("unlinked cache-busted QR is not a valid PNG")
		}
		linkPageHeaders(t, w)
	}
	f.link = telegramLink{Status: "linked"}
	for _, query := range []string{"?t=2", "?t=3", "?t=4"} {
		w := linkPageRequest(h, "GET", path+"/qr.png"+query, "")
		if w.Code != 404 || w.Header().Get("Content-Type") == "image/png" {
			t.Fatal("linked cache-busted QR did not keep returning 404")
		}
		linkPageHeaders(t, w)
	}
}

func TestTelegramLinkpageLifetime(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	f.link = telegramLink{Status: "unlinked", URI: telegramFixtureURI}
	now := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	h.telegram.linkPageNow = func() time.Time { return now }
	path, expires := mintTelegramLinkPage(t, h)
	if expires.Sub(now) != 24*time.Hour {
		t.Fatal("link page lifetime is not 24 hours")
	}
	now = expires.Add(-time.Nanosecond)
	for _, suffix := range []string{"", "/qr.png?t=0"} {
		if w := linkPageRequest(h, "GET", path+suffix, ""); w.Code != 200 {
			t.Fatal("link page or QR expired before 24 hours")
		}
	}
	now = expires
	calls := len(f.calls)
	for _, suffix := range []string{"", "/qr.png?t=1"} {
		w := linkPageRequest(h, "GET", path+suffix, "")
		if w.Code != 404 {
			t.Fatal("link page or QR remained available at 24 hours")
		}
		linkPageHeaders(t, w)
	}
	if len(f.calls) != calls {
		t.Fatal("expired page or QR reached Telegram")
	}
}

func TestLinkPageInvalidAndExpired(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	now := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	h.telegram.linkPageNow = func() time.Time { return now }
	path, expires := mintTelegramLinkPage(t, h)
	if !expires.Equal(now.Add(24 * time.Hour)) {
		t.Fatal("mint expiry is not 24 hours ahead")
	}
	wrong := path[:len(path)-1] + "A"
	if wrong == path {
		wrong = path[:len(path)-1] + "B"
	}
	for _, suffix := range []string{"", "/status", "/qr.png", "/password"} {
		method := "GET"
		if suffix == "/password" {
			method = "POST"
		}
		w := linkPageRequest(h, method, wrong+suffix, `{"password":"fixture-password"}`)
		if w.Code != 404 || w.Body.String() != "{\"error\":\"not found\"}\n" {
			t.Fatal("wrong token was accepted or disclosed link state")
		}
		linkPageHeaders(t, w)
	}
	now = expires.Add(-time.Nanosecond)
	if w := linkPageRequest(h, "GET", path, ""); w.Code != 200 {
		t.Fatal("link expired early")
	}
	now = expires.Add(time.Nanosecond)
	for _, suffix := range []string{"", "/status", "/qr.png", "/password"} {
		method := "GET"
		if suffix == "/password" {
			method = "POST"
		}
		w := linkPageRequest(h, method, path+suffix, `{"password":"fixture-password"}`)
		if w.Code != 404 || w.Body.String() != "{\"error\":\"not found\"}\n" {
			t.Fatal("expired token was accepted or disclosed link state")
		}
		linkPageHeaders(t, w)
	}
	if len(f.calls) != 0 {
		t.Fatal("invalid link reached Telegram")
	}
}

func TestLinkPageStatus(t *testing.T) {
	for _, status := range []string{"unlinked", "password", "linked"} {
		t.Run(status, func(t *testing.T) {
			h, f := newTelegramFixtureHub(t)
			f.link = telegramLink{Status: status}
			if status == "unlinked" {
				f.link.URI = telegramFixtureURI
			}
			path, _ := mintTelegramLinkPage(t, h)
			w := linkPageRequest(h, "GET", path+"/status", "")
			var got telegramLink
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got != f.link {
				t.Fatal("page status does not report the client link state")
			}
			linkPageHeaders(t, w)
			f.last(t, "link")
			authenticated := request(h, "GET", "telegram/link", "")
			if w.Body.String() != authenticated.Body.String() || w.Header().Get("Content-Type") != authenticated.Header().Get("Content-Type") {
				t.Fatal("page status differs from authenticated status")
			}
		})
	}
}

func TestLinkPageQR(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	f.link = telegramLink{Status: "unlinked", URI: telegramFixtureURI}
	path, _ := mintTelegramLinkPage(t, h)
	var previous []byte
	for _, uri := range []string{telegramFixtureURI, "tg://login?token=fixture-rotated-qr-token"} {
		f.link.URI = uri
		w := linkPageRequest(h, "GET", path+"/qr.png?t=123", "")
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
			t.Fatal("page QR is not a PNG")
		}
		linkPageHeaders(t, w)
		if _, err := png.Decode(bytes.NewReader(w.Body.Bytes())); err != nil {
			t.Fatal("page QR contains invalid PNG data")
		}
		authenticated := request(h, "GET", "telegram/link.png", "")
		if authenticated.Code != 200 || !bytes.Equal(w.Body.Bytes(), authenticated.Body.Bytes()) {
			t.Fatal("page QR differs from authenticated QR")
		}
		if previous != nil && bytes.Equal(previous, w.Body.Bytes()) {
			t.Fatal("page QR did not follow the rotated login URI")
		}
		previous = append([]byte(nil), w.Body.Bytes()...)
	}
	for _, status := range []string{"password", "linked"} {
		f.link = telegramLink{Status: status}
		w := linkPageRequest(h, "GET", path+"/qr.png", "")
		if w.Code != 404 || w.Header().Get("Content-Type") == "image/png" {
			t.Fatal("page QR exposed without a pending login URI")
		}
		linkPageHeaders(t, w)
	}
}

func TestLinkPagePassword(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	f.link = telegramLink{Status: "password"}
	path, _ := mintTelegramLinkPage(t, h)
	for _, tc := range []struct {
		body string
		code int
		want string
	}{
		{`{"password":"fixture-wrong"}`, 401, "{\"error\":\"telegram password invalid\"}\n"},
		{`{"password":"fixture-password"}`, 200, "{\"status\":\"linked\"}\n"},
	} {
		w := linkPageRequest(h, "POST", path+"/password", tc.body)
		if w.Code != tc.code || w.Body.String() != tc.want {
			t.Fatalf("page password response: %d %s", w.Code, w.Body.String())
		}
		linkPageHeaders(t, w)
		f.last(t, "password")
	}
	if f.link.Status != "linked" || len(f.calls) != 2 {
		t.Fatal("page password did not reach the client exactly once per request")
	}
	if w := linkPageRequest(h, "GET", path+"/status", ""); w.Code != 200 || w.Body.String() != "{\"status\":\"linked\"}\n" {
		t.Fatal("link token stopped working after login")
	}
	if w := linkPageRequest(h, "GET", path, ""); w.Code != 200 {
		t.Fatal("linked page is unavailable before expiry")
	}
}

func TestLinkPageMintKeepsTokens(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	f.link = telegramLink{Status: "unlinked", URI: telegramFixtureURI}
	first, _ := mintTelegramLinkPage(t, h)
	second, _ := mintTelegramLinkPage(t, h)
	if first == second {
		t.Fatal("mint reused a link token")
	}
	for range 3 {
		for _, page := range []string{first, second} {
			for _, suffix := range []string{"", "/status", "/qr.png"} {
				if w := linkPageRequest(h, "GET", page+suffix, ""); w.Code != 200 {
					t.Fatal("mint or repeated access invalidated a live token")
				}
			}
		}
	}
	f.link = telegramLink{Status: "password"}
	if w := linkPageRequest(h, "POST", first+"/password", `{"password":"fixture-password"}`); w.Code != 200 {
		t.Fatal("earlier token cannot complete login")
	}
	if w := linkPageRequest(h, "GET", second, ""); w.Code != 200 {
		t.Fatal("redeeming one token invalidated another")
	}
}

func TestLinkPageDisabled(t *testing.T) {
	h := newHub(testKey)
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		t.Error("disabled Telegram link page fell through to WhatsApp")
		w.WriteHeader(http.StatusOK)
	})
	w := request(h, "POST", "telegram/link-page", "")
	if w.Code != 404 || w.Body.String() != "{\"error\":\"not found\"}\n" {
		t.Fatal("disabled Telegram mint is not 404")
	}
	linkPageHeaders(t, w)
	w = linkPageRequest(h, "GET", "/link/fixture-token", "")
	if w.Code != 404 || w.Body.String() != "{\"error\":\"not found\"}\n" {
		t.Fatal("disabled Telegram page is not 404")
	}
	linkPageHeaders(t, w)
}

func TestLinkPageUnknownRoutes(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	path, _ := mintTelegramLinkPage(t, h)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/link/"},
		{"GET", path + "/"},
		{"GET", path + "/unknown"},
		{"GET", path + "/status/extra"},
		{"POST", path},
		{"POST", path + "/status"},
		{"POST", path + "/qr.png"},
		{"GET", path + "/password"},
	} {
		w := linkPageRequest(h, tc.method, tc.path, "")
		if w.Code != 404 || w.Body.String() != "{\"error\":\"not found\"}\n" {
			t.Fatalf("unexpected route accepted for method %s", tc.method)
		}
		linkPageHeaders(t, w)
	}
	if w := request(h, "PUT", "telegram/link-page", ""); w.Code != 404 {
		t.Fatal("link page accepts unsupported method")
	}
	if len(f.calls) != 0 {
		t.Fatal("unknown route reached Telegram")
	}
}

func TestLinkPageTokenNotLogged(t *testing.T) {
	h, _ := newTelegramFixtureHub(t)
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	path, _ := mintTelegramLinkPage(t, h)
	for _, suffix := range []string{"", "/status", "/qr.png", "/password"} {
		linkPageRequest(h, "GET", path+suffix, "")
	}
	if strings.Contains(output.String(), strings.TrimPrefix(path, "/link/")) || !strings.Contains(output.String(), "path=/link/...") {
		t.Fatal("link token is exposed in request logs or redaction is unverified")
	}
}

func currentTelegramLinkPage(t *testing.T, h *hub) (string, time.Time) {
	t.Helper()
	w := request(h, "GET", "telegram/link-page", "")
	var result map[string]string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result) != 2 {
		t.Fatalf("current page response status: %d", w.Code)
	}
	linkPageHeaders(t, w)
	expires, err := time.Parse(time.RFC3339, result["expires"])
	if err != nil || !strings.HasPrefix(result["path"], "/link/") {
		t.Fatal("current page did not return path and expiry")
	}
	return result["path"], expires
}

func TestLinkPageBoundedTokens(t *testing.T) {
	h, _ := newTelegramFixtureHub(t)
	var paths []string
	for range 12 {
		path, _ := mintTelegramLinkPage(t, h)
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
			if w.Code != 200 {
				t.Fatal("one of the newest eight tokens is unavailable")
			}
			live++
		}
		if len(h.telegram.linkPages) != live {
			t.Fatal("token list contains non-live or excess entries")
		}
		if live != min(len(paths), 8) {
			t.Fatalf("live pages = %d, want %d", live, min(len(paths), 8))
		}
	}
}

func TestLinkPageGETDoesNotMint(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	if w := request(h, "GET", "telegram/link-page", ""); w.Code != 404 {
		t.Fatal("GET minted a page when none existed")
	}
	now := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	h.telegram.linkPageNow = func() time.Time { return now }
	var paths []string
	var expires time.Time
	for range 8 {
		var path string
		path, expires = mintTelegramLinkPage(t, h)
		paths = append(paths, path)
		now = now.Add(time.Minute)
	}
	for range 3 {
		current, expiry := currentTelegramLinkPage(t, h)
		if current != paths[len(paths)-1] || !expiry.Equal(expires) {
			t.Fatal("GET changed the newest page or its expiry")
		}
	}
	if len(f.calls) != 0 {
		t.Fatal("GET or mint contacted Telegram")
	}
	for _, page := range paths {
		if w := linkPageRequest(h, "GET", page, ""); w.Code != 200 {
			t.Fatal("GET evicted an existing token")
		}
	}
	mintTelegramLinkPage(t, h)
	for i, page := range paths {
		want := 200
		if i == 0 {
			want = 404
		}
		if w := linkPageRequest(h, "GET", page, ""); w.Code != want {
			t.Fatal("GET changed token eviction order")
		}
	}
}

func TestLinkPageGETRequiresBearer(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	path, _ := mintTelegramLinkPage(t, h)
	for _, auth := range []string{"", "Bearer wrong"} {
		r := httptest.NewRequest("GET", "/v1/wazig/telegram/link-page", nil)
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 || strings.Contains(w.Body.String(), path) || len(f.calls) != 0 {
			t.Fatal("unauthenticated GET disclosed a page or contacted Telegram")
		}
		linkPageHeaders(t, w)
	}
	if current, _ := currentTelegramLinkPage(t, h); current != path {
		t.Fatal("unauthenticated GET changed the newest page")
	}
}

func TestLinkPageGETAndPublicExpire(t *testing.T) {
	h, f := newTelegramFixtureHub(t)
	now := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	h.telegram.linkPageNow = func() time.Time { return now }
	first, _ := mintTelegramLinkPage(t, h)
	now = now.Add(time.Hour)
	second, expires := mintTelegramLinkPage(t, h)
	now = now.Add(23 * time.Hour)
	if w := linkPageRequest(h, "GET", first, ""); w.Code != 404 {
		t.Fatal("first token did not expire at 24 hours")
	}
	current, expiry := currentTelegramLinkPage(t, h)
	if current != second || !expiry.Equal(expires) {
		t.Fatal("older token expiry changed the newest live page")
	}
	if w := linkPageRequest(h, "GET", second, ""); w.Code != 200 {
		t.Fatal("older token expiry invalidated the newer token")
	}
	now = expires
	for _, page := range []string{first, second} {
		if w := linkPageRequest(h, "GET", page, ""); w.Code != 404 {
			t.Fatal("expired token was accepted")
		}
	}
	if w := request(h, "GET", "telegram/link-page", ""); w.Code != 404 {
		t.Fatal("GET returned an expired page")
	}
	if len(f.calls) != 0 || len(h.telegram.linkPages) != 0 {
		t.Fatal("expiry retained tokens or contacted Telegram")
	}
}

func TestLinkPagePersistsAfterRestart(t *testing.T) {
	dir := t.TempDir()
	app, session := filepath.Join(dir, "app"), filepath.Join(dir, "session")
	if os.WriteFile(app, []byte("api_id=1\napi_hash="+strings.Repeat("a", 32)+"\n"), 0600) != nil {
		t.Fatal("fixture app creation failed")
	}
	h, f := newTelegramFixtureHub(t)
	restart := func() {
		t.Helper()
		provider, err := newTelegramProvider(session, app, h.events)
		if err != nil {
			t.Fatal("Telegram provider restart failed")
		}
		provider.client = f
		h.telegram = provider
	}
	restart()
	first, _ := mintTelegramLinkPage(t, h)
	second, expires := mintTelegramLinkPage(t, h)
	restart()
	for _, page := range []string{first, second} {
		if w := linkPageRequest(h, "GET", page, ""); w.Code != 200 {
			t.Fatal("minted token did not survive restart")
		}
	}
	if current, expiry := currentTelegramLinkPage(t, h); current != second || !expiry.Equal(expires) {
		t.Fatal("restart changed the newest page or expiry")
	}
	statePath := session + ".link-pages.json"
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal("link page state unavailable")
	}
	info, err := os.Stat(statePath)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("link page state permissions unsafe")
	}
	for range 3 {
		currentTelegramLinkPage(t, h)
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("GET changed persisted tokens")
	}
	for range 7 {
		mintTelegramLinkPage(t, h)
	}
	restart()
	data, err := os.ReadFile(statePath)
	var pages []telegramLinkPage
	if err != nil || json.Unmarshal(data, &pages) != nil || len(pages) != 8 {
		t.Fatal("persisted token list is not bounded to eight")
	}
	if w := linkPageRequest(h, "GET", first, ""); w.Code != 404 {
		t.Fatal("restart lost oldest-first eviction")
	}
	if w := linkPageRequest(h, "GET", second, ""); w.Code != 200 {
		t.Fatal("restart evicted a newer token too soon")
	}
	h.telegram.linkPagesPath = dir
	w := request(h, "POST", "telegram/link-page", "")
	if w.Code != 500 || w.Body.String() != "{\"error\":\"link page unavailable\"}\n" {
		t.Fatal("failed persistence returned a minted token or private error")
	}
	for _, page := range pages {
		if w := linkPageRequest(h, "GET", "/link/"+page.Token, ""); w.Code != 200 {
			t.Fatal("failed mint invalidated an existing token")
		}
	}
	restart()
	if len(h.telegram.linkPages) != 8 {
		t.Fatal("failed mint changed persisted tokens")
	}
	pages[0].Expires = time.Now().Add(-time.Hour)
	if h.telegram.saveLinkPages(pages) != nil {
		t.Fatal("expired state fixture write failed")
	}
	restart()
	if len(h.telegram.linkPages) != 7 {
		t.Fatal("restart retained an expired token")
	}
	if w := linkPageRequest(h, "GET", "/link/"+pages[0].Token, ""); w.Code != 404 {
		t.Fatal("restart accepted an expired token")
	}
	mintTelegramLinkPage(t, h)
	data, err = os.ReadFile(statePath)
	if err != nil || json.Unmarshal(data, &pages) != nil || len(pages) != 8 {
		t.Fatal("mint retained expired tokens in persisted state")
	}
	for _, page := range pages {
		if !time.Now().Before(page.Expires) {
			t.Fatal("persisted token has expired")
		}
	}
}

func TestLinkPageCorruptStateStillStarts(t *testing.T) {
	dir := t.TempDir()
	app, session := filepath.Join(dir, "app"), filepath.Join(dir, "session")
	if os.WriteFile(app, []byte("api_id=1\napi_hash="+strings.Repeat("a", 32)+"\n"), 0600) != nil {
		t.Fatal("fixture app creation failed")
	}
	if os.WriteFile(session+".link-pages.json", []byte("{not json"), 0600) != nil {
		t.Fatal("corrupt state fixture write failed")
	}
	provider, err := newTelegramProvider(session, app, nil)
	if err != nil {
		t.Fatal("a corrupt link page state file stopped the hub starting")
	}
	if len(provider.linkPages) != 0 {
		t.Fatal("corrupt link page state was trusted")
	}
}

package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type telegramLinkPage struct {
	Token   string
	Expires time.Time
}

func (t *telegramProvider) pruneLinkPages() time.Time {
	now := time.Now()
	if t.linkPageNow != nil {
		now = t.linkPageNow()
	}
	live := t.linkPages[:0]
	for _, page := range t.linkPages {
		if now.Before(page.Expires) {
			live = append(live, page)
		}
	}
	if len(live) > 8 {
		live = live[len(live)-8:]
	}
	t.linkPages = live
	return now
}

func (t *telegramProvider) saveLinkPages(pages []telegramLinkPage) error {
	f, err := os.CreateTemp(filepath.Dir(t.linkPagesPath), ".telegram-link-pages-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(pages); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), t.linkPagesPath)
}

func (t *telegramProvider) mintLinkPage(w http.ResponseWriter, r *http.Request) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		fail(w, http.StatusInternalServerError, "link page unavailable")
		return
	}
	t.linkPageMu.Lock()
	now := t.pruneLinkPages()
	page := telegramLinkPage{Token: base64.RawURLEncoding.EncodeToString(random[:]), Expires: now.Add(24 * time.Hour)}
	pages := append(append([]telegramLinkPage(nil), t.linkPages...), page)
	if len(pages) > 8 {
		pages = pages[len(pages)-8:]
	}
	if t.linkPagesPath != "" {
		if err := t.saveLinkPages(pages); err != nil {
			t.linkPageMu.Unlock()
			fail(w, http.StatusInternalServerError, "link page unavailable")
			return
		}
	}
	t.linkPages = pages
	t.linkPageMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"path": "/link/" + page.Token, "expires": page.Expires.UTC().Format(time.RFC3339)})
}

func (t *telegramProvider) currentLinkPage(w http.ResponseWriter, r *http.Request) {
	t.linkPageMu.Lock()
	t.pruneLinkPages()
	if len(t.linkPages) == 0 {
		t.linkPageMu.Unlock()
		fail(w, http.StatusNotFound, "not found")
		return
	}
	page := t.linkPages[len(t.linkPages)-1]
	t.linkPageMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"path": "/link/" + page.Token, "expires": page.Expires.UTC().Format(time.RFC3339)})
}

func (t *telegramProvider) linkPageRoute(w http.ResponseWriter, r *http.Request) {
	token, route, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/link/"), "/")
	t.linkPageMu.Lock()
	t.pruneLinkPages()
	valid := 0
	for _, page := range t.linkPages {
		valid |= subtle.ConstantTimeCompare([]byte(token), []byte(page.Token))
	}
	t.linkPageMu.Unlock()
	if valid != 1 {
		fail(w, http.StatusNotFound, "not found")
		return
	}
	switch {
	case r.URL.Path == "/link/"+token && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, telegramLinkPageHTML)
	case route == "status" && r.Method == http.MethodGet:
		t.linkRoute(w, r, "telegram/link")
	case route == "qr.png" && r.Method == http.MethodGet:
		t.linkRoute(w, r, "telegram/link.png")
	case route == "password" && r.Method == http.MethodPost:
		t.linkRoute(w, r, "telegram/password")
	default:
		fail(w, http.StatusNotFound, "not found")
	}
}

const telegramLinkPageHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Link Telegram</title>
<style>
body { font: 18px/1.5 system-ui, sans-serif; max-width: 32rem; margin: 2rem auto; padding: 0 1rem; color: #18212b; background: #fff; }
img { display: block; width: 100%; max-width: 360px; height: auto; margin: 1rem auto; }
[hidden] { display: none; }
input, button { box-sizing: border-box; width: 100%; font: inherit; padding: .7rem; margin: .4rem 0; }
button { cursor: pointer; }
#error { color: #a12020; overflow-wrap: anywhere; }
</style>
</head>
<body>
<h1>Link Telegram</h1>
<p id="instructions">On your phone open Telegram, Settings, Devices, Link Desktop Device, and scan this code.</p>
<img id="qr" alt="Telegram linking QR code" hidden>
<form id="login" hidden>
<label for="password">Telegram cloud password</label>
<input id="password" type="password" autocomplete="current-password" required>
<button type="submit">Link Telegram</button>
</form>
<p id="message" role="status"></p>
<p id="error" role="alert"></p>
<script>
const base = location.pathname + '/';
const pngPath = base + 'qr.png';
const qr = document.getElementById('qr');
const login = document.getElementById('login');
const password = document.getElementById('password');
const button = login.querySelector('button');
const error = document.getElementById('error');
let linked = false;
let lastStatus = '';
async function refreshCode() {
  try {
    const response = await fetch(pngPath + "?t=" + Date.now());
    if (response.status === 404) {
      qr.hidden = true;
      if (lastStatus === 'linked') {
        document.getElementById('instructions').hidden = true;
        document.getElementById('message').textContent = 'Telegram is linked. You can close this page.';
      }
      return;
    }
    if (!response.ok) return;
    const nextURL = URL.createObjectURL(await response.blob());
    const previousURL = qr.src;
    qr.src = nextURL;
    qr.hidden = lastStatus !== 'unlinked';
    if (previousURL) URL.revokeObjectURL(previousURL);
  } catch {}
}
async function update() {
  const response = await fetch(base + 'status', {cache: 'no-store'});
  if (!response.ok) throw new Error(response.status === 404 ? 'This link is unavailable. Request a new link.' : 'Unable to check Telegram status.');
  const state = await response.json();
  lastStatus = state.status;
  linked = state.status === 'linked';
  qr.hidden = state.status !== 'unlinked';
  login.hidden = state.status !== 'password';
  document.getElementById('instructions').hidden = linked;
  document.getElementById('message').textContent = linked ? 'Telegram is linked. You can close this page.' : '';
  if (linked) {
    qr.removeAttribute('src');
    error.textContent = '';
  }
}
async function poll() {
  try {
    await update();
  } catch (failure) {
    error.textContent = failure.message;
  }
  if (!linked) setTimeout(poll, 3000);
}
login.addEventListener('submit', async function(event) {
  event.preventDefault();
  button.disabled = true;
  error.textContent = '';
  try {
    const response = await fetch(base + 'password', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({password: password.value}),
      cache: 'no-store'
    });
    const result = await response.json();
    if (!response.ok) throw new Error(result.error || 'Unable to link Telegram.');
    password.value = '';
    await update();
  } catch (failure) {
    error.textContent = failure.message;
  } finally {
    button.disabled = false;
  }
});
refreshCode();
setInterval(refreshCode, 5000);
poll();
</script>
</body>
</html>
`

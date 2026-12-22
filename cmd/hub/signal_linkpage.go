package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type signalLinkPage struct {
	Token   string
	Expires time.Time
}

func (s *signalProvider) pruneLinkPages() time.Time {
	now := time.Now()
	if s.linkPageNow != nil {
		now = s.linkPageNow()
	}
	live := s.linkPages[:0]
	for _, page := range s.linkPages {
		if now.Before(page.Expires) {
			live = append(live, page)
		}
	}
	if len(live) > 8 {
		live = live[len(live)-8:]
	}
	s.linkPages = live
	return now
}

func (s *signalProvider) mintLinkPage(w http.ResponseWriter, r *http.Request) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		fail(w, http.StatusInternalServerError, "link page unavailable")
		return
	}
	s.linkPageMu.Lock()
	now := s.pruneLinkPages()
	page := signalLinkPage{Token: base64.RawURLEncoding.EncodeToString(random[:]), Expires: now.Add(24 * time.Hour)}
	pages := append(append([]signalLinkPage(nil), s.linkPages...), page)
	if len(pages) > 8 {
		pages = pages[len(pages)-8:]
	}
	if s.store != nil {
		if err := s.store.saveLinkPages(pages); err != nil {
			s.linkPageMu.Unlock()
			fail(w, http.StatusInternalServerError, "link page unavailable")
			return
		}
	}
	s.linkPages = pages
	s.linkPageMu.Unlock()
	pageURL := url.URL{Scheme: "https", Host: r.Host, Path: "/link/signal/" + page.Token}
	writeJSON(w, http.StatusOK, map[string]string{"url": pageURL.String()})
}

func (s *signalProvider) currentLinkPage(w http.ResponseWriter, r *http.Request) {
	s.linkPageMu.Lock()
	s.pruneLinkPages()
	if len(s.linkPages) == 0 {
		s.linkPageMu.Unlock()
		fail(w, http.StatusNotFound, "not found")
		return
	}
	page := s.linkPages[len(s.linkPages)-1]
	s.linkPageMu.Unlock()
	pageURL := url.URL{Scheme: "https", Host: r.Host, Path: "/link/signal/" + page.Token}
	writeJSON(w, http.StatusOK, map[string]string{"url": pageURL.String(), "expires": page.Expires.Format(time.RFC3339)})
}

func (s *signalProvider) linkPageRoute(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/link/signal/"), ".png")
	s.linkPageMu.Lock()
	s.pruneLinkPages()
	valid := 0
	for _, page := range s.linkPages {
		valid |= subtle.ConstantTimeCompare([]byte(token), []byte(page.Token))
	}
	s.linkPageMu.Unlock()
	if valid != 1 || r.Method != http.MethodGet {
		fail(w, http.StatusNotFound, "not found")
		return
	}
	if r.URL.Path == "/link/signal/"+token+".png" {
		s.linkRoute(w, r, true)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	uri, err := s.link(ctx)
	if err != nil {
		signalError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if uri == "" {
		io.WriteString(w, signalLinkedPageHTML)
		return
	}
	fmt.Fprintf(w, signalLinkPageHTML, html.EscapeString(r.URL.Path+".png"))
}

const signalLinkPageHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Link Signal</title>
</head>
<body>
<h1>Link Signal</h1>
<p id="instructions">Open Signal &gt; Settings &gt; Linked devices &gt; Link new device and scan this code.</p>
<img id="code" alt="Signal linking QR code" hidden>
<script>
const pngPath = "%s";
const image = document.getElementById("code");
const instructions = document.getElementById("instructions");
async function refreshCode() {
  try {
    const response = await fetch(pngPath + "?t=" + Date.now());
    if (response.status === 404) {
      image.hidden = true;
      instructions.textContent = "Signal is linked. You can close this page.";
      return;
    }
    if (!response.ok) return;
    const nextURL = URL.createObjectURL(await response.blob());
    const previousURL = image.src;
    image.src = nextURL;
    image.hidden = false;
    if (previousURL) URL.revokeObjectURL(previousURL);
  } catch {}
}
refreshCode();
setInterval(refreshCode, 5000);
</script>
</body>
</html>
`

const signalLinkedPageHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Signal linked</title>
</head>
<body>
<p>Signal is linked. You can close this page.</p>
</body>
</html>
`

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

func mediaDiagnostic(timeout, locked bool, raw []byte) {
	class := "unknown"
	status := 0
	if timeout {
		class = "timeout"
	} else if locked {
		class = "lock"
	} else {
		var envelope struct {
			Success bool   `json:"success"`
			Error   string `json:"error"`
		}
		if json.Unmarshal(raw, &envelope) == nil && !envelope.Success {
			switch envelope.Error {
			case "download failed with status code 403":
				class, status = "provider-unavailable", 403
			case "download failed with status code 404":
				class, status = "provider-unavailable", 404
			case "download failed with status code 410":
				class, status = "provider-unavailable", 410
			case "no url present", "message has no downloadable media metadata (run `wacli sync` first)":
				class = "missing-metadata"
			}
		}
	}
	log.Printf("media diagnostic provider=whatsapp class=%s status=%d", class, status)
}

type mediaQueue struct {
	mu       sync.Mutex
	inflight map[string]bool
	failures map[string]time.Time
}

func (q *mediaQueue) start(key string, failureTTL time.Duration) (bool, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if at, ok := q.failures[key]; ok {
		if time.Since(at) < failureTTL {
			return false, true
		}
		delete(q.failures, key)
	}
	if q.inflight[key] {
		return false, false
	}
	if q.inflight == nil {
		q.inflight = map[string]bool{}
	}
	q.inflight[key] = true
	return true, false
}

func (q *mediaQueue) result(key string, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err == nil {
		delete(q.failures, key)
		return
	}
	if isLockErr(err) {
		return
	}
	if q.failures == nil || len(q.failures) >= 1024 {
		q.failures = map[string]time.Time{}
	}
	q.failures[key] = time.Now()
}

func (q *mediaQueue) done(key string) {
	q.mu.Lock()
	delete(q.inflight, key)
	q.mu.Unlock()
}

type waMsg struct {
	MsgID        string `json:"MsgID"`
	ChatJID      string `json:"ChatJID"`
	SenderJID    string `json:"SenderJID"`
	FromMe       *bool  `json:"FromMe"`
	Revoked      bool   `json:"Revoked"`
	DeletedForMe bool   `json:"DeletedForMe"`
	LocalPath    string `json:"LocalPath"`
	Filename     string `json:"Filename"`
	MimeType     string `json:"MimeType"`
	MediaType    string `json:"MediaType"`
	Timestamp    string `json:"Timestamp"`
}

func (b *Bridge) handleMedia(w http.ResponseWriter, r *http.Request) {
	account := r.PathValue("account")
	_, chat, err := resolveID(account, r.PathValue("chat"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	_, msg, err := resolveID(account, r.PathValue("msg"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if chat == "status@broadcast" {
		b.handleStatusMedia(w, r, account, msg)
		return
	}
	cli, err := b.cli(account)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	row, err := messageRow(cli, chat, msg)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	key := account + "\x00" + chat + "\x00" + msg
	if row.LocalPath != "" {
		if f, err := os.Open(row.LocalPath); err == nil {
			if st, err := f.Stat(); err == nil && !st.IsDir() {
				defer f.Close()
				b.media.result(key, nil)
				if row.MimeType != "" {
					w.Header().Set("Content-Type", row.MimeType)
				}
				w.Header().Set("X-Content-Type-Options", "nosniff")
				disp := "attachment"
				if strings.HasPrefix(row.MimeType, "image/") || strings.HasPrefix(row.MimeType, "audio/") || strings.HasPrefix(row.MimeType, "video/") {
					disp = "inline"
				}
				if row.Filename != "" {
					w.Header().Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": row.Filename}))
				} else {
					w.Header().Set("Content-Disposition", disp)
				}
				w.Header().Set("ETag", fmt.Sprintf(`"%s-%d-%d"`, row.MsgID, st.Size(), st.ModTime().UnixNano()))
				http.ServeContent(w, r, row.Filename, st.ModTime(), f)
				return
			}
			f.Close()
		}
	}
	started, failed := b.media.start(key, b.mediaFailureTTL)
	if failed {
		writeJSON(w, http.StatusGone, map[string]any{"error": "media unavailable"})
		return
	}
	if started {
		go func() {
			defer b.media.done(key)
			b.dlSem <- struct{}{}
			defer func() { <-b.dlSem }()
			op := func(cli wacli) error {
				out, err := cli.run(whatsapp.Send, "media", "download", "--chat", chat, "--id", msg)
				if err == nil {
					_, err = whatsapp.Unwrap(out)
					if err != nil {
						mediaDiagnostic(false, false, out)
					}
				}
				b.media.result(key, err)
				if isLockErr(err) {
					return errStoreLocked
				}
				if err != nil {
					return errors.New("media download failed")
				}
				return nil
			}
			b.runStoreOp(nil, nil, account, b.mediaTimeout, kindMediaReady, chat, op)
		}()
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "pending"})
}

func messageRow(cli wacli, chat, msg string) (*waMsg, error) {
	out, err := cli.run(whatsapp.Read, "messages", "show", "--chat", chat, "--id", msg)
	if err != nil {
		return nil, err
	}
	data, err := whatsapp.Unwrap(out)
	if err != nil {
		return nil, err
	}
	var row waMsg
	if err := json.Unmarshal(data, &row); err != nil {
		return nil, err
	}
	if row.MsgID == "" {
		return nil, fmt.Errorf("message %s not found in %s", msg, chat)
	}
	return &row, nil
}

type avatarCache struct {
	mu      sync.Mutex
	keep    time.Duration
	entries map[string]avatarEntry
}

type avatarEntry struct {
	body        []byte
	contentType string
	at          time.Time
}

func newAvatarCache(keep time.Duration) *avatarCache {
	return &avatarCache{keep: keep, entries: map[string]avatarEntry{}}
}

func (c *avatarCache) get(key string) (avatarEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || time.Since(e.at) > c.keep {
		return avatarEntry{}, false
	}
	return e, true
}

func (c *avatarCache) put(key string, e avatarEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = e
}

func validAvatarURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "https" {
		return false
	}
	host := u.Hostname()
	return strings.HasSuffix(host, ".whatsapp.net")
}

func (b *Bridge) handleAvatar(w http.ResponseWriter, r *http.Request) {
	account := r.PathValue("account")
	_, jid, err := resolveID(account, r.PathValue("jid"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if e, ok := b.avatars.get(account + "\x00" + jid); ok {
		serveAvatar(w, e)
		return
	}
	none := func() error {
		b.avatars.put(account+"\x00"+jid, avatarEntry{at: time.Now()})
		return errNoAvatar
	}
	op := func(cli wacli) error {
		out, err := cli.run(whatsapp.Send, "profile", "picture-info", "--jid", jid)
		if err != nil {
			log.Printf("picture-info %s: %v", account, err)
			if isLockErr(err) {
				return err
			}
			return none()
		}
		data, err := whatsapp.Unwrap(out)
		if err != nil {
			log.Printf("picture-info %s: %v", account, err)
			return none()
		}
		var pic struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(data, &pic); err != nil || pic.URL == "" || !validAvatarURL(pic.URL) {
			return none()
		}
		resp, err := b.httpClient.Get(pic.URL)
		if err != nil {
			return none()
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return none()
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if err != nil {
			return none()
		}
		b.avatars.put(account+"\x00"+jid, avatarEntry{body: body, contentType: resp.Header.Get("Content-Type"), at: time.Now()})
		return nil
	}
	status := b.runStoreOp(w, r, account, b.timeout, "", jid, op)
	switch status {
	case http.StatusOK:
		if e, ok := b.avatars.get(account + "\x00" + jid); ok {
			serveAvatar(w, e)
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no avatar"})
	case http.StatusAccepted:
		writeJSON(w, status, map[string]any{"status": "queued"})
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no avatar"})
	}
}

var errNoAvatar = errors.New("no avatar")

func serveAvatar(w http.ResponseWriter, e avatarEntry) {
	if e.body == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no avatar"})
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if e.contentType != "" {
		w.Header().Set("Content-Type", e.contentType)
	}
	w.WriteHeader(http.StatusOK)
	w.Write(e.body)
}

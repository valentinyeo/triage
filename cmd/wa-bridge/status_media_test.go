package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type statusCDNTransport struct {
	base *url.URL
}

func (tr statusCDNTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	u := *r.URL
	u.Scheme, u.Host = tr.base.Scheme, tr.base.Host
	r = r.Clone(r.Context())
	r.URL = &u
	return http.DefaultTransport.RoundTrip(r)
}

func statusTestKeys(key []byte, kind string) []byte {
	info := map[string]string{"image": "WhatsApp Image Keys", "video": "WhatsApp Video Keys", "audio": "WhatsApp Audio Keys", "document": "WhatsApp Document Keys"}[kind]
	extract := hmac.New(sha256.New, make([]byte, sha256.Size))
	extract.Write(key)
	var expanded, prev []byte
	for i := byte(1); len(expanded) < 112; i++ {
		h := hmac.New(sha256.New, extract.Sum(nil))
		h.Write(prev)
		h.Write([]byte(info))
		h.Write([]byte{i})
		prev = h.Sum(nil)
		expanded = append(expanded, prev...)
	}
	return expanded
}

func encryptedTestStatus(t *testing.T, plaintext []byte, kind string) (key, encrypted, plainHash, encHash []byte) {
	t.Helper()
	key = bytes.Repeat([]byte{0x42}, 32)
	expanded := statusTestKeys(key, kind)
	padding := aes.BlockSize - len(plaintext)%aes.BlockSize
	padded := append(append([]byte(nil), plaintext...), bytes.Repeat([]byte{byte(padding)}, padding)...)
	block, err := aes.NewCipher(expanded[16:48])
	if err != nil {
		t.Fatal(err)
	}
	encrypted = make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, expanded[:16]).CryptBlocks(encrypted, padded)
	h := hmac.New(sha256.New, expanded[48:80])
	h.Write(expanded[:16])
	h.Write(encrypted)
	encrypted = append(encrypted, h.Sum(nil)[:10]...)
	p, e := sha256.Sum256(plaintext), sha256.Sum256(encrypted)
	return key, encrypted, p[:], e[:]
}

func insertTestStatusMedia(t *testing.T, db *sql.DB, id, kind, directPath string, key, plainHash, encHash []byte, length int) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO status_messages(msg_id,ts,from_me,media_type,mime_type,filename,direct_path,
		media_key,file_sha256,file_enc_sha256,file_length) VALUES (?, ?, 0, ?, 'image/jpeg', 'status.jpg', ?, ?, ?, ?, ?)`,
		id, time.Now().Unix()-60, kind, directPath, key, plainHash, encHash, length)
	if err != nil {
		t.Fatal(err)
	}
}

func waitStatusMediaDone(t *testing.T, b *Bridge, id string) {
	t.Helper()
	key := "business\x00status@broadcast\x00" + id
	if !waitFor(t, func() bool {
		b.media.mu.Lock()
		defer b.media.mu.Unlock()
		return !b.media.inflight[key]
	}) {
		t.Fatal("status download did not finish")
	}
}

func TestStatusMediaDecryptAndCache(t *testing.T) {
	for _, kind := range []string{"image", "video", "audio", "document"} {
		t.Run(kind, func(t *testing.T) {
			plain := []byte("known plaintext status bytes\x00\xff")
			key, encrypted, plainHash, encHash := encryptedTestStatus(t, plain, kind)
			var downloads atomic.Int32
			release := make(chan struct{})
			var once sync.Once
			cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				downloads.Add(1)
				if r.URL.RequestURI() != "/encrypted?token=fixture" {
					t.Errorf("CDN URL = %s", r.URL)
				}
				<-release
				w.Write(encrypted)
			}))
			t.Cleanup(cdn.Close)
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			b, fakes, srv, _ := testBridge(t, nil)
			u, _ := url.Parse(cdn.URL)
			b.httpClient.Transport = statusCDNTransport{base: u}
			db := statusTestDB(t, b, "business")
			insertTestStatusMedia(t, db, "MEDIA", kind, "/encrypted?token=fixture", key, plainHash, encHash, len(plain))
			path := "/v1/media/business/status@broadcast/MEDIA"
			for i := 0; i < 4; i++ {
				status, body := getJSON(t, srv, readToken, path)
				if status != 202 || strings.TrimSpace(string(body)) != `{"status":"pending"}` {
					t.Fatalf("pending = %d %s", status, body)
				}
			}
			once.Do(func() { close(release) })
			waitStatusMediaDone(t, b, "MEDIA")
			status, body := getJSON(t, srv, readToken, path)
			if status != 200 || !bytes.Equal(body, plain) {
				t.Fatalf("decrypted = %d %q, want %q", status, body, plain)
			}
			cached := filepath.Join(b.stateDir, "status-media", "business", "MEDIA.jpg")
			if got, err := os.ReadFile(cached); err != nil || !bytes.Equal(got, plain) {
				t.Fatalf("cached = %q, %v", got, err)
			}
			if downloads.Load() != 1 || len(fakes["business"].calls) != 0 {
				t.Fatalf("downloads = %d; wacli calls = %v", downloads.Load(), fakes["business"].calls)
			}
			events := ringEvents(b)
			if len(events) != 1 || events[0].Kind != kindMediaReady || events[0].Chat != "status@broadcast" || events[0].Account != "business" {
				t.Fatalf("events = %+v", events)
			}
			req, _ := http.NewRequest("GET", srv.URL+path, nil)
			req.Header.Set("Authorization", "Bearer "+readToken)
			req.Header.Set("Range", "bytes=2-5")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 206 || !bytes.Equal(body, plain[2:6]) || resp.Header.Get("ETag") == "" || resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Content-Type") != "image/jpeg" {
				t.Fatalf("range = %d %q headers %v", resp.StatusCode, body, resp.Header)
			}
			req.Header.Del("Range")
			req.Header.Set("If-None-Match", resp.Header.Get("ETag"))
			status, _ = doReq(t, req)
			if status != 304 {
				t.Fatalf("ETag = %d", status)
			}
		})
	}
}

func TestStatusMediaFailures(t *testing.T) {
	for _, failure := range []string{"mac", "encrypted-hash", "plaintext-hash", "missing-hash", "key", "length", "short", "block-size", "padding", "type", "http", "redirect", "unsafe-path"} {
		t.Run(failure, func(t *testing.T) {
			plain := []byte("known status plaintext")
			key, encrypted, plainHash, encHash := encryptedTestStatus(t, plain, "image")
			kind, directPath, length := "image", "/encrypted", len(plain)
			switch failure {
			case "mac":
				encrypted[len(encrypted)-1] ^= 1
				h := sha256.Sum256(encrypted)
				encHash = h[:]
			case "encrypted-hash":
				encHash[0] ^= 1
			case "plaintext-hash":
				plainHash[0] ^= 1
			case "missing-hash":
				plainHash = nil
			case "key":
				key = key[:3]
			case "length":
				length++
			case "short":
				encrypted = encrypted[:5]
			case "block-size":
				encrypted = encrypted[:len(encrypted)-1]
				h := sha256.Sum256(encrypted)
				encHash = h[:]
			case "padding":
				padding := aes.BlockSize - len(plain)%aes.BlockSize
				encrypted[len(encrypted)-10-aes.BlockSize-1] ^= byte(padding)
				keys := statusTestKeys(key, "image")
				h := hmac.New(sha256.New, keys[48:80])
				h.Write(keys[:16])
				h.Write(encrypted[:len(encrypted)-10])
				copy(encrypted[len(encrypted)-10:], h.Sum(nil)[:10])
				sum := sha256.Sum256(encrypted)
				encHash = sum[:]
			case "type":
				kind = "unknown"
			case "unsafe-path":
				directPath = "//evil.invalid/media"
			}
			var downloads atomic.Int32
			cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				downloads.Add(1)
				if failure == "http" {
					w.WriteHeader(410)
					return
				}
				if failure == "redirect" {
					http.Redirect(w, r, "/redirected", http.StatusFound)
					return
				}
				w.Write(encrypted)
			}))
			defer cdn.Close()
			b, fakes, srv, _ := testBridge(t, nil)
			u, _ := url.Parse(cdn.URL)
			b.httpClient.Transport = statusCDNTransport{base: u}
			db := statusTestDB(t, b, "business")
			insertTestStatusMedia(t, db, "BAD", kind, directPath, key, plainHash, encHash, length)
			path := "/v1/media/business/status@broadcast/BAD"
			status, body := getJSON(t, srv, readToken, path)
			if status != 202 {
				t.Fatalf("first = %d %s", status, body)
			}
			waitStatusMediaDone(t, b, "BAD")
			for i := 0; i < 3; i++ {
				status, body = getJSON(t, srv, readToken, path)
				if status != 410 || strings.TrimSpace(string(body)) != `{"error":"media unavailable"}` {
					t.Fatalf("failure = %d %s", status, body)
				}
			}
			files, _ := filepath.Glob(filepath.Join(b.stateDir, "status-media", "business", "*"))
			if len(files) != 0 || len(ringEvents(b)) != 0 || len(fakes["business"].calls) != 0 {
				t.Fatal("failure cached plaintext, emitted ready, or invoked wacli")
			}
			wantDownloads := int32(1)
			if failure == "unsafe-path" {
				wantDownloads = 0
			}
			if downloads.Load() != wantDownloads {
				t.Fatalf("downloads = %d, want %d", downloads.Load(), wantDownloads)
			}
		})
	}
}

func TestStatusMediaExpiryAndIsolation(t *testing.T) {
	b, _, srv, _ := testBridge(t, nil)
	business := statusTestDB(t, b, "business")
	personal := statusTestDB(t, b, "personal")
	insertTestStatusMedia(t, business, "CACHED", "image", "", nil, nil, nil, 0)
	insertTestStatusMedia(t, personal, "CACHED", "image", "", nil, nil, nil, 0)
	for _, account := range []string{"business", "personal"} {
		dir := filepath.Join(b.stateDir, "status-media", account)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"CACHED", "EXPIRED"} {
			path := filepath.Join(dir, id+".jpg")
			if err := os.WriteFile(path, []byte(account), 0o600); err != nil {
				t.Fatal(err)
			}
			if id == "EXPIRED" {
				old := time.Now().Add(-49 * time.Hour)
				if err := os.Chtimes(path, old, old); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for _, account := range []string{"business", "personal"} {
		status, body := getJSON(t, srv, readToken, "/v1/media/"+account+"/status@broadcast/CACHED")
		if status != 200 || string(body) != account {
			t.Fatalf("isolated cache = %d %s", status, body)
		}
		if _, err := os.Stat(filepath.Join(b.stateDir, "status-media", account, "EXPIRED.jpg")); !os.IsNotExist(err) {
			t.Fatalf("expired cache survived: %v", err)
		}
	}
	status, _ := getJSON(t, srv, "bad-token", "/v1/media/business/status@broadcast/CACHED")
	if status != 401 {
		t.Fatalf("unauthed cache = %d", status)
	}
	status, _ = getJSON(t, srv, readToken, "/v1/media/business/status@broadcast/business:CACHED")
	if status != 200 {
		t.Fatalf("prefixed msg = %d", status)
	}
}

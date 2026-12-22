package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var statusMediaID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

var errStatusMedia = errors.New("status media unavailable")

type statusMedia struct {
	mimeType, filename, mediaType, directPath string
	mediaKey, fileSHA256, fileEncSHA256       []byte
	fileLength                                int64
}

func (b *Bridge) handleStatusMedia(w http.ResponseWriter, r *http.Request, account, msg string) {
	b.pruneStatusMedia()
	if !statusMediaID.MatchString(msg) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid status id"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), b.timeout)
	defer cancel()
	db, err := b.statusDB(ctx, account)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "status store unavailable"})
		return
	}
	var row statusMedia
	err = db.QueryRowContext(ctx, `SELECT COALESCE(mime_type,''), COALESCE(filename,''),
		COALESCE(media_type,''), COALESCE(direct_path,''), media_key, file_sha256,
		file_enc_sha256, COALESCE(file_length,0) FROM status_messages WHERE msg_id = ?`, msg).
		Scan(&row.mimeType, &row.filename, &row.mediaType, &row.directPath,
			&row.mediaKey, &row.fileSHA256, &row.fileEncSHA256, &row.fileLength)
	db.Close()
	if err != nil {
		writeJSON(w, http.StatusGone, map[string]any{"error": "media unavailable"})
		return
	}
	path := filepath.Join(b.stateDir, "status-media", account, msg+statusMediaExt(row.mimeType))
	key := account + "\x00status@broadcast\x00" + msg
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		if st, err := f.Stat(); err == nil && st.Mode().IsRegular() {
			b.media.result(key, nil)
			if row.mimeType != "" {
				w.Header().Set("Content-Type", row.mimeType)
			}
			w.Header().Set("X-Content-Type-Options", "nosniff")
			disp := "attachment"
			if strings.HasPrefix(row.mimeType, "image/") || strings.HasPrefix(row.mimeType, "audio/") || strings.HasPrefix(row.mimeType, "video/") {
				disp = "inline"
			}
			w.Header().Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": row.filename}))
			w.Header().Set("ETag", fmt.Sprintf(`"%s-%d-%d"`, msg, st.Size(), st.ModTime().UnixNano()))
			http.ServeContent(w, r, row.filename, st.ModTime(), f)
			return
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
			ctx, cancel := context.WithTimeout(context.Background(), b.mediaTimeout)
			defer cancel()
			select {
			case b.dlSem <- struct{}{}:
				defer func() { <-b.dlSem }()
			case <-ctx.Done():
				b.media.result(key, errStatusMedia)
				return
			}
			err := b.downloadStatusMedia(ctx, row, path)
			b.media.result(key, err)
			if err == nil {
				b.events.emit(account, "status@broadcast", kindMediaReady, nowTS())
			}
		}()
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "pending"})
}

func statusMediaExt(mimeType string) string {
	mt, _, _ := mime.ParseMediaType(mimeType)
	switch mt {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "video/mp4":
		return ".mp4"
	case "audio/ogg", "application/ogg":
		return ".ogg"
	case "audio/mpeg":
		return ".mp3"
	case "application/pdf":
		return ".pdf"
	default:
		return ".bin"
	}
}

func (b *Bridge) pruneStatusMedia() {
	filepath.WalkDir(filepath.Join(b.stateDir, "status-media"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if st, err := d.Info(); err == nil && time.Since(st.ModTime()) > 48*time.Hour {
				os.Remove(path)
			}
		}
		return nil
	})
}

func (b *Bridge) downloadStatusMedia(ctx context.Context, row statusMedia, path string) error {
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
		return nil
	}
	if !strings.HasPrefix(row.directPath, "/") || strings.HasPrefix(row.directPath, "//") || strings.Contains(row.directPath, "://") {
		return errStatusMedia
	}
	u, err := url.Parse(row.directPath)
	if err != nil || u.Host != "" || u.Scheme != "" || u.Fragment != "" {
		return errStatusMedia
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(b.statusCDNBase, "/")+row.directPath, nil)
	if err != nil {
		return errStatusMedia
	}
	req.Header.Set("Origin", "https://web.whatsapp.com")
	req.Header.Set("Referer", "https://web.whatsapp.com/")
	client := *b.httpClient
	client.Timeout = b.mediaTimeout
	resp, err := client.Do(req)
	if err != nil {
		return errStatusMedia
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errStatusMedia
	}
	const maxDownload = 64<<20 + aes.BlockSize + 10
	encrypted, err := io.ReadAll(io.LimitReader(resp.Body, maxDownload+1))
	if err != nil || len(encrypted) > maxDownload {
		return errStatusMedia
	}
	plain, err := decryptStatusMedia(row, encrypted)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return errStatusMedia
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".status-*")
	if err != nil {
		return errStatusMedia
	}
	defer os.Remove(f.Name())
	_, err = f.Write(plain)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errStatusMedia
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return errStatusMedia
	}
	return nil
}

func decryptStatusMedia(row statusMedia, encrypted []byte) ([]byte, error) {
	info := map[string]string{"image": "WhatsApp Image Keys", "video": "WhatsApp Video Keys", "audio": "WhatsApp Audio Keys", "document": "WhatsApp Document Keys"}[row.mediaType]
	if info == "" || len(row.mediaKey) != 32 || len(row.fileSHA256) != sha256.Size || len(row.fileEncSHA256) != sha256.Size || len(encrypted) < aes.BlockSize+10 {
		return nil, errStatusMedia
	}
	sum := sha256.Sum256(encrypted)
	if !hmac.Equal(sum[:], row.fileEncSHA256) {
		return nil, errStatusMedia
	}
	keys, err := hkdf.Key(sha256.New, row.mediaKey, nil, info, 112)
	if err != nil {
		return nil, errStatusMedia
	}
	iv, cipherKey, macKey := keys[:16], keys[16:48], keys[48:80]
	ciphertext, mac := encrypted[:len(encrypted)-10], encrypted[len(encrypted)-10:]
	if len(ciphertext)%aes.BlockSize != 0 {
		return nil, errStatusMedia
	}
	h := hmac.New(sha256.New, macKey)
	h.Write(iv)
	h.Write(ciphertext)
	if !hmac.Equal(h.Sum(nil)[:10], mac) {
		return nil, errStatusMedia
	}
	block, err := aes.NewCipher(cipherKey)
	if err != nil {
		return nil, errStatusMedia
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ciphertext)
	padding := int(plain[len(plain)-1])
	if padding < 1 || padding > aes.BlockSize || !bytes.Equal(plain[len(plain)-padding:], bytes.Repeat([]byte{byte(padding)}, padding)) {
		return nil, errStatusMedia
	}
	plain = plain[:len(plain)-padding]
	if row.fileLength > 0 && int64(len(plain)) != row.fileLength {
		return nil, errStatusMedia
	}
	sum = sha256.Sum256(plain)
	if !hmac.Equal(sum[:], row.fileSHA256) {
		return nil, errStatusMedia
	}
	return plain, nil
}

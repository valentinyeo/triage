package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type slackUploadInput struct {
	Chat     string
	Text     string
	ReplyTo  string
	ClientID string
	Filename string
	Bytes    []byte
	PTT      string
}

var slackUploadTimestamp = regexp.MustCompile(`^[0-9]{1,16}\.[0-9]{1,9}$`)
var slackUploadFileID = regexp.MustCompile(`^F[A-Z0-9]+$`)

func parseSlackUpload(contentType string, body []byte) (slackUploadInput, error) {
	var input slackUploadInput
	kind, params, err := mime.ParseMediaType(contentType)
	if err != nil || kind != "multipart/form-data" || params["boundary"] == "" {
		return input, errors.New("invalid multipart")
	}
	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	seen := map[string]bool{}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return input, errors.New("invalid multipart")
		}
		name := part.FormName()
		if seen[name] {
			part.Close()
			return input, errors.New("duplicate multipart field")
		}
		seen[name] = true
		limit := int64(65536)
		if name == "file" {
			limit = 64 << 20
		}
		value, err := io.ReadAll(io.LimitReader(part, limit+1))
		part.Close()
		if err != nil || int64(len(value)) > limit {
			return input, errors.New("invalid multipart field")
		}
		switch name {
		case "chat":
			input.Chat = string(value)
		case "text":
			input.Text = string(value)
		case "reply_to":
			input.ReplyTo = string(value)
		case "client_id":
			input.ClientID = string(value)
		case "account":
			if string(value) != "hub" {
				return input, errors.New("invalid account")
			}
		case "ptt":
			if string(value) != "true" && string(value) != "false" && len(value) != 0 {
				return input, errors.New("invalid ptt")
			}
			input.PTT = string(value)
		case "file":
			_, disposition, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
			if err != nil {
				return input, errors.New("invalid file name")
			}
			input.Filename = disposition["filename"]
			input.Bytes = value
		default:
			return input, errors.New("invalid multipart field")
		}
	}
	if input.Chat == "" || input.ClientID == "" || len(input.ClientID) > 128 || len(input.Text) > 40000 || len(input.Filename) == 0 || len(input.Filename) > 255 || input.Filename == "." || input.Filename == ".." || len(input.Bytes) == 0 || input.Filename != filepath.Base(input.Filename) || strings.ContainsAny(input.Filename, "\\/\x00\r\n") || (input.ReplyTo != "" && !slackUploadTimestamp.MatchString(input.ReplyTo)) {
		return input, errors.New("invalid upload")
	}
	return input, nil
}

func slackUploadURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Host == "files.slack.com" && u.Fragment == "" && strings.HasPrefix(u.Path, "/upload/v1/") && !strings.Contains(u.EscapedPath(), "%") && !strings.Contains(u.Path, "..")
}

func newSlackUploadClient() *http.Client {
	client := newSlackImageClient()
	client.Timeout = 5 * time.Minute
	return client
}

func uploadSlackBytes(ctx context.Context, client *http.Client, raw string, data []byte) error {
	if !slackUploadURL(raw) {
		return errSlack
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, raw, bytes.NewReader(data))
	if err != nil {
		return errSlack
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		return errSlack
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errSlack
	}
	return nil
}

type slackUploadFile struct {
	ID     string `json:"id"`
	Shares struct {
		Public map[string][]struct {
			TS       string `json:"ts"`
			ThreadTS string `json:"thread_ts"`
		} `json:"public"`
		Private map[string][]struct {
			TS       string `json:"ts"`
			ThreadTS string `json:"thread_ts"`
		} `json:"private"`
	} `json:"shares"`
}

func slackUploadSharedTS(file slackUploadFile, channel, thread string) string {
	var found string
	for _, shares := range []map[string][]struct {
		TS       string `json:"ts"`
		ThreadTS string `json:"thread_ts"`
	}{file.Shares.Public, file.Shares.Private} {
		for _, share := range shares[channel] {
			if !slackUploadTimestamp.MatchString(share.TS) || (thread != "" && share.ThreadTS != thread) || (thread == "" && share.ThreadTS != "" && share.ThreadTS != share.TS) {
				continue
			}
			if found != "" && found != share.TS {
				return ""
			}
			found = share.TS
		}
	}
	return found
}

func slackUploadFingerprint(input slackUploadInput) string {
	h := sha256.New()
	for _, value := range [][]byte{[]byte(input.Chat), []byte(input.Text), []byte(input.ReplyTo), []byte(input.ClientID), []byte(input.Filename), input.Bytes, []byte(input.PTT)} {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(value)))
		h.Write(size[:])
		h.Write(value)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (h *hub) slackUpload(w http.ResponseWriter, r *http.Request, chat, channel string, body []byte, t *slackTeam) {
	input, err := parseSlackUpload(r.Header.Get("Content-Type"), body)
	if err != nil || input.Chat != chat {
		fail(w, http.StatusBadRequest, "invalid Slack upload")
		return
	}
	unknown := sendReply{ClientID: input.ClientID, Status: "unknown", TS: time.Now().UTC().Format(time.RFC3339Nano)}
	key := "send\x00" + input.ClientID
	t.mu.Lock()
	saved := t.sends[key]
	if saved != nil && !saved.file {
		t.mu.Unlock()
		fail(w, http.StatusConflict, "Slack upload client id conflict")
		return
	}
	var marker *pendingSend
	if saved == nil {
		marker = &pendingSend{file: true}
		t.sends[key] = marker
	}
	t.mu.Unlock()
	if marker != nil {
		defer func() {
			t.mu.Lock()
			if t.sends[key] == marker {
				delete(t.sends, key)
			}
			t.mu.Unlock()
		}()
	}
	fingerprint := slackUploadFingerprint(input)
	lock, record, err := h.uploadLedger.lock(t.id, input.ClientID, fingerprint)
	if err != nil {
		writeJSON(w, http.StatusConflict, unknown)
		return
	}
	defer lock.close()
	if record.Fingerprint != fingerprint {
		fail(w, http.StatusConflict, "Slack upload client id conflict")
		return
	}
	if record.Stage == "starting" {
		var grant struct {
			UploadURL string `json:"upload_url"`
			FileID    string `json:"file_id"`
		}
		if t.call(r.Context(), "files.getUploadURLExternal", url.Values{"filename": {input.Filename}, "length": {strconv.Itoa(len(input.Bytes))}}, false, &grant) != nil || !slackUploadFileID.MatchString(grant.FileID) || !slackUploadURL(grant.UploadURL) || uploadSlackBytes(r.Context(), t.uploadClient, grant.UploadURL, input.Bytes) != nil {
			writeJSON(w, http.StatusConflict, unknown)
			return
		}
		record.Stage = "completing"
		record.FileID = grant.FileID
		if lock.write(record) != nil {
			writeJSON(w, http.StatusConflict, unknown)
			return
		}
		files, _ := json.Marshal([]map[string]string{{"id": grant.FileID, "title": input.Filename}})
		form := url.Values{"files": {string(files)}, "channel_id": {channel}}
		if input.Text != "" {
			form.Set("initial_comment", input.Text)
		}
		if input.ReplyTo != "" {
			form.Set("thread_ts", input.ReplyTo)
		}
		var completed map[string]any
		_ = t.call(r.Context(), "files.completeUploadExternal", form, false, &completed)
	}
	if record.Stage == "completing" {
		var info struct {
			File slackUploadFile `json:"file"`
		}
		if t.call(r.Context(), "files.info", url.Values{"file": {record.FileID}}, false, &info) == nil && info.File.ID == record.FileID {
			if ts := slackUploadSharedTS(info.File, channel, input.ReplyTo); ts != "" {
				record.Stage = "sent"
				record.MessageID = ts
				if record.Checks == 0 {
					record.Checks = 1
				}
				if lock.write(record) != nil {
					writeJSON(w, http.StatusConflict, unknown)
					return
				}
				t.invalidate(channel)
				h.events.emit(sseEvent{Chat: chat, Kind: "send"})
			}
		}
	}
	if record.Stage == "sent" && slackUploadTimestamp.MatchString(record.MessageID) {
		writeJSON(w, http.StatusOK, sendReply{ClientID: input.ClientID, Status: "sent", MsgID: record.MessageID, TS: slackTimestamp(record.MessageID)})
		return
	}
	writeJSON(w, http.StatusConflict, unknown)
}

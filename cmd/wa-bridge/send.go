package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

const (
	sendKeep         = 7 * 24 * time.Hour
	sendCompactEvery = 500
	maxUpload        = 64 << 20
)

var errSendParse = errors.New("wacli send response unparseable")

var errNotParticipant = errors.New("you are not a participant in that group")

func isSendRefusal(err error) bool {
	return err != nil && (errors.Is(err, errNotParticipant) || strings.Contains(strings.ToLower(err.Error()), "not participating in that group"))
}

func definiteNoSend(err error) bool {
	return isLockErr(err) || isSendRefusal(err) || (err != nil && wacliRefusal(err))
}

type sendResult struct {
	ClientID string `json:"client_id"`
	MsgID    string `json:"msg_id,omitempty"`
	TS       string `json:"ts"`
	Status   string `json:"status"`
	Error    string `json:"error,omitempty"`
}

type sendLine struct {
	Key string `json:"key"`
	sendResult
}

const (
	statusSent    = "sent"
	statusUnknown = "unknown"
)

var errAttempted = errors.New("send already attempted with unknown outcome")

type sendStore struct {
	mu      sync.Mutex
	path    string
	keep    time.Duration
	appends int
	saved   map[string]sendResult
	pending map[string]*pendingSend
}

type pendingSend struct {
	done chan struct{}
	res  sendResult
	err  error
}

func newSendStore(path string, keep time.Duration) (*sendStore, error) {
	s := &sendStore{
		path:    path,
		keep:    keep,
		saved:   map[string]sendResult{},
		pending: map[string]*pendingSend{},
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *sendStore) load() error {
	f, err := os.Open(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	cut := time.Now().Add(-s.keep)
	var kept []sendLine
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line0 := sc.Bytes()
		if len(line0) == 0 {
			continue
		}
		var line sendLine
		if err := json.Unmarshal(line0, &line); err != nil {
			log.Printf("send log: skipping bad line in %s: %v", s.path, err)
			continue
		}
		if line.Key == "" {
			continue
		}
		if ts, err := time.Parse(time.RFC3339, line.TS); err == nil && ts.Before(cut) {
			continue
		}
		kept = append(kept, line)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, line := range kept {
		res := line.sendResult
		s.saved[line.Key] = res
	}
	if len(kept) > 0 {
		return s.compactLocked()
	}
	return nil
}

func (s *sendStore) compactLocked() error {
	tmp := s.path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	bw := bufio.NewWriter(f)
	for key, res := range s.saved {
		if err := writeResult(bw, key, res); err != nil {
			f.Close()
			os.Remove(tmp)
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func writeResult(bw *bufio.Writer, key string, res sendResult) error {
	line, err := json.Marshal(sendLine{Key: key, sendResult: res})
	if err != nil {
		return err
	}
	_, err = bw.Write(append(line, '\n'))
	return err
}

func (s *sendStore) appendLocked(key string, res sendResult) {
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		log.Printf("send log: %v", err)
		return
	}
	bw := bufio.NewWriter(f)
	if err := writeResult(bw, key, res); err != nil {
		log.Printf("send log: %v", err)
	}
	bw.Flush()
	f.Close()
	s.appends++
	if s.appends >= sendCompactEvery {
		s.appends = 0
		if err := s.compactLocked(); err != nil {
			log.Printf("send log: compact: %v", err)
		}
	}
}

func (s *sendStore) markAttempted(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.saved[key]; ok {
		return
	}
	res := sendResult{TS: nowTS(), Status: statusUnknown}
	s.saved[key] = res
	s.appendLocked(key, res)
}

func (s *sendStore) do(key string, fn func(started func()) (sendResult, error)) (res sendResult, stored bool, err error) {
	s.mu.Lock()
	if p, ok := s.pending[key]; ok {
		s.mu.Unlock()
		<-p.done
		if p.err != nil {
			return sendResult{}, false, p.err
		}
		return p.res, true, nil
	}
	if r, ok := s.saved[key]; ok {
		s.mu.Unlock()
		if r.Status == statusUnknown {
			return sendResult{}, false, errAttempted
		}
		return r, true, nil
	}
	p := &pendingSend{done: make(chan struct{})}
	s.pending[key] = p
	s.mu.Unlock()

	res, err = fn(s.markAttemptedWith(key))
	p.res, p.err = res, err
	close(p.done)

	s.mu.Lock()
	delete(s.pending, key)
	if err != nil {
		if definiteNoSend(err) {
			delete(s.saved, key)
			if cErr := s.compactLocked(); cErr != nil {
				log.Printf("send log: compact: %v", cErr)
			}
		}
	} else {
		s.saved[key] = res
		s.appendLocked(key, res)
	}
	s.mu.Unlock()
	return res, false, err
}

func (s *sendStore) markAttemptedWith(key string) func() {
	return func() { s.markAttempted(key) }
}

func (s *sendStore) lookup(key string) (sendResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, ok := s.saved[key]
	return res, ok
}

type sendRequest struct {
	Account  string `json:"account"`
	Chat     string `json:"chat"`
	Text     string `json:"text"`
	ReplyTo  string `json:"reply_to"`
	ClientID string `json:"client_id"`
	PTT      bool   `json:"ptt"`
}

func (b *Bridge) handleSend(w http.ResponseWriter, r *http.Request) {
	var req sendRequest
	var uploadPath, uploadName string
	if ct := r.Header.Get("Content-Type"); strings.HasPrefix(ct, "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			var mbErr *http.MaxBytesError
			if errors.As(err, &mbErr) {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "upload exceeds 64 MB"})
			} else {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid multipart form: " + err.Error()})
			}
			return
		}
		defer r.MultipartForm.RemoveAll()
		v := r.MultipartForm.Value
		get := func(k string) string {
			if vs := v[k]; len(vs) > 0 {
				return vs[0]
			}
			return ""
		}
		req = sendRequest{
			Account:  get("account"),
			Chat:     get("chat"),
			Text:     get("text"),
			ReplyTo:  get("reply_to"),
			ClientID: get("client_id"),
			PTT:      get("ptt") == "true",
		}
		if req.Text == "" {
			req.Text = get("caption")
		}
		var err error
		uploadPath, uploadName, err = saveUpload(r.MultipartForm, filepath.Join(b.stateDir, "tmp"))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		defer func() {
			if uploadPath != "" {
				os.Remove(uploadPath)
			}
		}()
	} else {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unreadable body"})
			return
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json: " + err.Error()})
			return
		}
	}
	if req.Chat == "" || req.ClientID == "" || (req.Text == "" && uploadPath == "") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "chat, client_id and text (or a file) are required"})
		return
	}
	if len(req.ClientID) > maxClientID {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "client_id exceeds 128 characters"})
		return
	}
	account, chat, err := resolveID(req.Account, req.Chat)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	cli, err := b.cliFor(account, b.timeout, whatsapp.NoLockWait)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	replyTo := ""
	if req.ReplyTo != "" {
		if _, replyTo, err = resolveID(account, req.ReplyTo); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	}
	sub := "send text"
	if uploadPath != "" {
		sub = "send file"
	}
	res, stored, err := b.sends.do(sendKey(r, req.ClientID), func(started func()) (sendResult, error) {
		var args []string
		if uploadPath != "" {
			args = []string{"send", "file", "--to", chat, "--file", uploadPath}
			if uploadName != "" {
				args = append(args, "--filename", uploadName)
			}
			if req.Text != "" {
				args = append(args, "--caption", req.Text)
			}
			if req.PTT {
				args = append(args, "--ptt")
			}
		} else {
			args = []string{"send", "text", "--to", chat, "--message", req.Text}
		}
		if replyTo != "" {
			args = append(args, "--reply-to", replyTo)
		}
		started()
		out, err := runSend(cli, args)
		if err != nil {
			return sendResult{}, err
		}
		return parseSendEnvelope(out, req.ClientID)
	})
	if err != nil {
		b.answerSendError(w, r, err, req.ClientID, sub, account, chat, kindSend)
		return
	}
	if !stored {
		b.events.emit(account, chat, kindSend, nowTS())
	}
	writeJSON(w, http.StatusOK, res)
}

func (b *Bridge) answerSendError(w http.ResponseWriter, r *http.Request, err error, clientID, sub, account, chat, kind string) {
	switch {
	case errors.Is(err, errAttempted):
		writeJSON(w, http.StatusConflict, map[string]any{"client_id": clientID, "status": statusUnknown})
	case isLockErr(err):
		log.Printf("%s %s: %v", sub, account, err)
		writeJSON(w, http.StatusServiceUnavailable, sendResult{
			ClientID: clientID,
			TS:       nowTS(),
			Status:   "busy",
			Error:    "wacli " + sub + ": store busy, retry",
		})
	case isSendRefusal(err):
		log.Printf("%s %s: %v", sub, account, err)
		writeJSON(w, http.StatusForbidden, sendResult{
			ClientID: clientID,
			TS:       nowTS(),
			Status:   "error",
			Error:    errNotParticipant.Error(),
		})
	default:
		log.Printf("%s %s: %v", sub, account, err)
		b.events.emit(account, chat, kind, nowTS())
		writeJSON(w, http.StatusBadGateway, sendResult{
			ClientID: clientID,
			TS:       nowTS(),
			Status:   "error",
			Error:    "wacli " + sub + " failed",
		})
	}
}

func parseSendEnvelope(out []byte, clientID string) (sendResult, error) {
	res := sendResult{ClientID: clientID, TS: nowTS(), Status: statusSent}
	data, err := whatsapp.Unwrap(out)
	if err != nil {
		if isSendRefusal(err) {
			return res, errNotParticipant
		}
		return res, errSendParse
	}
	var d struct {
		ID        string `json:"id"`
		MessageID string `json:"message_id"`
		Timestamp string `json:"timestamp"`
		TS        string `json:"ts"`
	}
	if len(data) > 0 && string(data) != "null" {
		if err := json.Unmarshal(data, &d); err != nil {
			return res, errSendParse
		}
	}
	if d.ID != "" {
		res.MsgID = d.ID
	} else {
		res.MsgID = d.MessageID
	}
	if d.Timestamp != "" {
		res.TS = d.Timestamp
	} else if d.TS != "" {
		res.TS = d.TS
	}
	return res, nil
}

func saveUpload(form *multipart.Form, dir string) (path, filename string, err error) {
	var fh *multipart.FileHeader
	for _, fhs := range form.File {
		if len(fhs) > 0 {
			fh = fhs[0]
			break
		}
	}
	if fh == nil {
		return "", "", nil
	}
	f, err := fh.Open()
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	tmp, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		return "", "", err
	}
	defer tmp.Close()
	if _, err := io.Copy(tmp, f); err != nil {
		os.Remove(tmp.Name())
		return "", "", err
	}
	return tmp.Name(), fh.Filename, nil
}

type reactRequest struct {
	Account  string  `json:"account"`
	Chat     string  `json:"chat"`
	Msg      string  `json:"msg"`
	Emoji    *string `json:"emoji"`
	ClientID string  `json:"client_id"`
}

func (b *Bridge) handleReact(w http.ResponseWriter, r *http.Request) {
	var req reactRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json: " + err.Error()})
		return
	}
	if req.Chat == "" || req.Msg == "" || req.Emoji == nil || req.ClientID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "account, chat, msg, emoji and client_id are required"})
		return
	}
	if len(req.ClientID) > maxClientID {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "client_id exceeds 128 characters"})
		return
	}
	account, chat, err := resolveID(req.Account, req.Chat)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	_, msg, err := resolveID(account, req.Msg)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	cli, err := b.cliFor(account, b.timeout, whatsapp.NoLockWait)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	sender := ""
	if row, err := messageRow(cli, chat, msg); err == nil {
		sender = row.SenderJID
	} else {
		log.Printf("react %s: %v", account, err)
	}
	res, stored, err := b.sends.do(sendKey(r, req.ClientID), func(started func()) (sendResult, error) {
		args := []string{"send", "react", "--to", chat, "--id", msg, "--reaction", *req.Emoji}
		if sender != "" {
			args = append(args, "--sender", sender)
		}
		started()
		out, err := runSend(cli, args)
		if err != nil {
			return sendResult{}, err
		}
		return parseSendEnvelope(out, req.ClientID)
	})
	if err != nil {
		b.answerSendError(w, r, err, req.ClientID, "send react", account, chat, kindReact)
		return
	}
	if !stored {
		b.events.emit(account, chat, kindReact, nowTS())
	}
	writeJSON(w, http.StatusOK, res)
}

func chatHash(chat string) string {
	return sha256Hex(chat)[:12]
}

type chatRequest struct {
	Account  string `json:"account"`
	Chat     string `json:"chat"`
	Archived bool   `json:"archived"`
}

func (b *Bridge) handleMarkRead(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	if req.Chat == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "chat is required"})
		return
	}
	account, chat, err := resolveID(req.Account, req.Chat)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	op := func(cli wacli) error {
		args := []string{"chats", "mark-read", "--chat", chat}
		if b.markReadReceipts() {
			args = append(args, "--receipts")
		}
		_, err := cli.run(whatsapp.Send, args...)
		if err == nil {
			log.Printf("mark-read ok account=%s chat=%s", account, chatHash(chat))
		}
		return err
	}
	status := b.runStoreOp(w, r, account, b.timeout, kindRead, chat, op)
	b.writeStoreStatus(w, status, "wacli chats mark-read")
}

func (b *Bridge) runStoreOp(w http.ResponseWriter, r *http.Request, account string, timeout time.Duration, kind, chat string, op func(cli wacli) error) int {
	cli, err := b.cliFor(account, timeout, firstLockWait)
	if err != nil {
		if w != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown account"})
		}
		return 0
	}
	return b.runResolvedStoreOp(w, r, account, timeout, kind, chat, op, cli)
}

func (b *Bridge) runResolvedStoreOp(w http.ResponseWriter, r *http.Request, account string, timeout time.Duration, kind, chat string, op func(cli wacli) error, cli wacli) int {
	opErr := op(cli)
	if opErr == nil {
		if kind != "" {
			b.events.emit(account, chat, kind, nowTS())
		}
		return http.StatusOK
	}
	if (!isLockErr(opErr) && !errors.Is(opErr, errTimedOut)) || b.pauser == nil {
		log.Printf("store op %s %s: %v", kind, account, opErr)
		return http.StatusBadGateway
	}
	if w == nil {
		if qerr := b.pauser.runAndWait(account, timeout, kind, chat, op); qerr != nil {
			log.Printf("store op %s %s: %v", kind, account, qerr)
		}
		return 0
	}
	if kind == kindRead && b.noQueuedReads && b.pauser.estimate(account) > b.pauser.respondWait {
		log.Printf("store op %s %s: sync paused recently, not queued", kind, account)
		return http.StatusServiceUnavailable
	}
	status, _ := b.pauser.run(account, timeout, kind, chat, op)
	return status
}

func (b *Bridge) writeStoreStatus(w http.ResponseWriter, status int, sub string) {
	switch status {
	case http.StatusOK:
		writeJSON(w, status, map[string]any{"ok": true})
	case http.StatusAccepted:
		writeJSON(w, status, map[string]any{"status": "queued"})
	case 0:
	default:
		writeJSON(w, status, map[string]any{"error": sub + " failed"})
	}
}

func (b *Bridge) markReadReceipts() bool {
	b.receiptsOnce.Do(func() {
		b.receiptsOK = false
		for _, a := range b.accounts() {
			cli, err := b.cli(a)
			if err != nil {
				continue
			}
			out, err := cli.run(whatsapp.Read, "chats", "mark-read", "--help")
			if err != nil {
				continue
			}
			b.receiptsOK = strings.Contains(string(out), "--receipts")
			return
		}
	})
	return b.receiptsOK
}

func (b *Bridge) handleArchive(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	if req.Chat == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "chat is required"})
		return
	}
	account, chat, err := resolveID(req.Account, req.Chat)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	cmd := "unarchive"
	if req.Archived {
		cmd = "archive"
	}
	op := func(cli wacli) error {
		_, err := cli.run(whatsapp.Send, "chats", cmd, "--chat", chat)
		return err
	}
	status := b.runStoreOp(w, r, account, b.timeout, kindArchive, chat, op)
	b.writeStoreStatus(w, status, "wacli chats "+cmd)
}

var sendLockRetry = time.Minute

func runSend(cli wacli, args []string) ([]byte, error) {
	deadline := time.Now().Add(sendLockRetry)
	for {
		out, err := cli.run(whatsapp.Send, args...)
		if !isLockErr(err) || time.Now().After(deadline) {
			return out, err
		}
		time.Sleep(2 * time.Second)
	}
}

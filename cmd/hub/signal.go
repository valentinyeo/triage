package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/boombuler/barcode"
	"github.com/boombuler/barcode/qr"
)

type signalProvider struct {
	url         string
	client      *http.Client
	stream      *http.Client
	store       *signalStore
	events      *eventHub
	nextID      atomic.Int64
	mu          sync.Mutex
	linkMu      sync.Mutex
	account     string
	self        string
	namesAt     time.Time
	linkURI     string
	linkAt      time.Time
	ctx         context.Context
	cancel      context.CancelFunc
	reconnect   time.Duration
	attachments string
	uploads     string

	linkPageMu  sync.Mutex
	linkPages   []signalLinkPage
	linkPageNow func() time.Time
}

type signalFailure struct {
	status int
	retry  int64
}

func (e *signalFailure) Error() string { return "Signal request failed" }

func newSignalProvider(rawURL, dbPath string, events *eventHub) (*signalProvider, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || !net.ParseIP(u.Hostname()).IsLoopback() {
		return nil, errors.New("invalid Signal loopback URL")
	}
	if dbPath == "" {
		return nil, errors.New("Signal database path required")
	}
	store, err := openSignalStore(dbPath)
	if err != nil {
		return nil, errors.New("Signal database unavailable")
	}
	pages, err := store.linkPages()
	if err != nil {
		store.db.Close()
		return nil, errors.New("Signal link pages unavailable")
	}
	ctx, cancel := context.WithCancel(context.Background())
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, _ := os.UserHomeDir()
		data = filepath.Join(home, ".local", "share")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	streamTransport := transport.Clone()
	streamTransport.ResponseHeaderTimeout = 15 * time.Second
	s := &signalProvider{linkPages: pages, url: strings.TrimRight(rawURL, "/"), client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, stream: &http.Client{Transport: streamTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, store: store, events: events, ctx: ctx, cancel: cancel, reconnect: time.Second, attachments: filepath.Join(data, "signal-cli", "attachments"), uploads: filepath.Join(filepath.Dir(dbPath), "signal-uploads")}
	s.pruneLinkPages()
	return s, nil
}

func (s *signalProvider) close() {
	s.cancel()
	s.client.CloseIdleConnections()
	s.stream.CloseIdleConnections()
	s.store.db.Close()
}

func signalResultFailure(raw json.RawMessage, code int, message string) error {
	var result struct {
		Results []struct {
			Type  string `json:"type"`
			Token string `json:"token"`
			Retry int64  `json:"retryAfterSeconds"`
		} `json:"results"`
	}
	json.Unmarshal(raw, &result)
	status := 0
	retry := int64(0)
	for _, r := range result.Results {
		if r.Token != "" {
			return &signalFailure{status: http.StatusForbidden}
		}
		if r.Type == "RATE_LIMIT_FAILURE" {
			status = http.StatusTooManyRequests
			retry = max(retry, r.Retry)
		} else if r.Type != "" && r.Type != "SUCCESS" && status == 0 {
			status = http.StatusBadGateway
		}
	}
	lower := strings.ToLower(message)
	if strings.Contains(lower, "captcha") || strings.Contains(lower, "proof required") {
		return &signalFailure{status: http.StatusForbidden}
	}
	if code == -5 || strings.Contains(lower, "rate limit") {
		status = http.StatusTooManyRequests
	}
	if status != 0 {
		return &signalFailure{status: status, retry: retry}
	}
	if code != 0 {
		return &signalFailure{status: http.StatusBadGateway}
	}
	return nil
}

func (s *signalProvider) rpc(ctx context.Context, method string, params map[string]any, out any) error {
	id := s.nextID.Add(1)
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return &signalFailure{status: http.StatusBadGateway}
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url+"/api/v1/rpc", bytes.NewReader(data))
	if err != nil {
		return &signalFailure{status: http.StatusBadGateway}
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(r)
	if err != nil {
		return &signalFailure{status: http.StatusBadGateway}
	}
	defer resp.Body.Close()
	var reply struct {
		ID     int64           `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Data    struct {
				Response json.RawMessage `json:"response"`
			} `json:"data"`
		} `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&reply) != nil || reply.ID != id {
		return &signalFailure{status: http.StatusBadGateway}
	}
	if reply.Error != nil {
		if err := signalResultFailure(reply.Error.Data.Response, reply.Error.Code, reply.Error.Message); err != nil {
			return err
		}
		return &signalFailure{status: http.StatusBadGateway}
	}
	if resp.StatusCode != http.StatusOK {
		return &signalFailure{status: http.StatusBadGateway}
	}
	if err := signalResultFailure(reply.Result, 0, ""); err != nil {
		return err
	}
	if out != nil && json.Unmarshal(reply.Result, out) != nil {
		return &signalFailure{status: http.StatusBadGateway}
	}
	return nil
}

func signalError(w http.ResponseWriter, err error) {
	var f *signalFailure
	if errors.As(err, &f) {
		if f.status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", strconv.FormatInt(f.retry, 10))
			writeJSON(w, f.status, map[string]any{"error": "signal rate limited", "retry_after": f.retry})
			return
		}
		if f.status == http.StatusForbidden {
			fail(w, f.status, "signal captcha required")
			return
		}
	}
	fail(w, http.StatusBadGateway, "Signal unavailable")
}

func (s *signalProvider) linkedAccount(ctx context.Context) (string, error) {
	var accounts []struct {
		Number string `json:"number"`
	}
	if err := s.rpc(ctx, "listAccounts", nil, &accounts); err != nil {
		return "", err
	}
	if len(accounts) == 0 {
		return "", nil
	}
	if len(accounts) != 1 || accounts[0].Number == "" {
		return "", errors.New("Signal needs one account")
	}
	return accounts[0].Number, nil
}

func (s *signalProvider) identity(ctx context.Context) (string, string, error) {
	account, err := s.linkedAccount(ctx)
	if err != nil || account == "" {
		return "", "", err
	}
	s.mu.Lock()
	cachedAccount, cachedSelf := s.account, s.self
	s.mu.Unlock()
	if cachedAccount == account && cachedSelf != "" {
		return account, cachedSelf, nil
	}
	self := account
	var statuses []struct {
		UUID string `json:"uuid"`
	}
	if err := s.rpc(ctx, "getUserStatus", map[string]any{"account": account, "recipient": []string{account}}, &statuses); err != nil {
		return "", "", err
	}
	if len(statuses) == 1 && statuses[0].UUID != "" {
		self = statuses[0].UUID
	}
	if err := s.store.bind(account); err != nil {
		return "", "", err
	}
	s.mu.Lock()
	s.account, s.self = account, self
	s.mu.Unlock()
	return account, self, nil
}

func signalChat(recipient string) string { return "signal:" + recipient }

func signalGroup(id string) (string, error) {
	b, err := base64.StdEncoding.DecodeString(id)
	if err != nil {
		b, err = base64.RawStdEncoding.DecodeString(id)
	}
	if err != nil || len(b) == 0 {
		return "", errors.New("invalid Signal group")
	}
	return "signal:group:" + base64.RawURLEncoding.EncodeToString(b), nil
}

func signalTarget(chat, self string) (map[string]any, error) {
	recipient := strings.TrimPrefix(chat, "signal:")
	if !strings.HasPrefix(chat, "signal:") || recipient == "" || strings.ContainsAny(recipient, "/\\\x00\r\n") {
		return nil, errors.New("invalid Signal chat")
	}
	if strings.HasPrefix(recipient, "group:") {
		b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(recipient, "group:"))
		if err != nil || len(b) == 0 {
			return nil, errors.New("invalid Signal group")
		}
		return map[string]any{"groupId": base64.StdEncoding.EncodeToString(b)}, nil
	}
	if recipient == self {
		return map[string]any{"noteToSelf": true}, nil
	}
	if strings.Contains(recipient, ":") {
		return nil, errors.New("invalid Signal recipient")
	}
	return map[string]any{"recipient": []string{recipient}}, nil
}

func signalMessageID(author string, ts int64) string { return author + ":" + strconv.FormatInt(ts, 10) }
func signalTime(ts int64) string                     { return time.UnixMilli(ts).UTC().Format(time.RFC3339Nano) }
func splitSignalID(id string) (string, int64, error) {
	i := strings.LastIndexByte(id, ':')
	if i < 1 {
		return "", 0, errors.New("invalid Signal message")
	}
	ts, err := strconv.ParseInt(id[i+1:], 10, 64)
	if err != nil || ts <= 0 {
		return "", 0, errors.New("invalid Signal message")
	}
	return id[:i], ts, nil
}

func (s *signalProvider) refreshNames(ctx context.Context, account string) error {
	s.mu.Lock()
	fresh := time.Since(s.namesAt) < 30*time.Second
	s.mu.Unlock()
	if fresh {
		return nil
	}
	var contacts []struct {
		UUID    string `json:"uuid"`
		Number  string `json:"number"`
		Name    string `json:"name"`
		Profile struct {
			Given  string `json:"givenName"`
			Family string `json:"familyName"`
		} `json:"profile"`
	}
	if err := s.rpc(ctx, "listContacts", map[string]any{"account": account, "allRecipients": true}, &contacts); err != nil {
		return err
	}
	for _, c := range contacts {
		id := c.UUID
		if id == "" {
			id = c.Number
		}
		name := c.Name
		if name == "" {
			name = strings.TrimSpace(c.Profile.Given + " " + c.Profile.Family)
		}
		if id != "" {
			if err := s.store.name(signalChat(id), name, "direct"); err != nil {
				return err
			}
		}
	}
	var groups []struct {
		ID      string            `json:"id"`
		Name    string            `json:"name"`
		Members []json.RawMessage `json:"members"`
	}
	if err := s.rpc(ctx, "listGroups", map[string]any{"account": account}, &groups); err != nil {
		return err
	}
	for _, g := range groups {
		id, err := signalGroup(g.ID)
		if err != nil {
			continue
		}
		if err = s.store.name(id, g.Name, "group"); err != nil {
			return err
		}
		if g.Members != nil {
			if err = s.store.members(id, len(g.Members)); err != nil {
				return err
			}
		}
	}
	s.mu.Lock()
	s.namesAt = time.Now()
	s.mu.Unlock()
	return nil
}

func (s *signalProvider) chats(ctx context.Context, query url.Values) []map[string]any {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	account, _, err := s.identity(ctx)
	if err != nil || account == "" {
		return nil
	}
	s.refreshNames(ctx, account)
	rows, err := s.store.chats(query)
	if err != nil {
		return nil
	}
	return rows
}

func (s *signalProvider) link(ctx context.Context) (string, error) {
	account, err := s.linkedAccount(ctx)
	if err != nil {
		return "", err
	}
	if account != "" {
		return "", nil
	}
	s.linkMu.Lock()
	defer s.linkMu.Unlock()
	if s.linkURI != "" && time.Since(s.linkAt) <= 60*time.Second {
		return s.linkURI, nil
	}
	var result struct {
		URI string `json:"deviceLinkUri"`
	}
	if err := s.rpc(ctx, "startLink", nil, &result); err != nil {
		return "", err
	}
	if !strings.HasPrefix(result.URI, "sgnl://linkdevice?") {
		return "", errors.New("Signal link unavailable")
	}
	s.linkURI, s.linkAt = result.URI, time.Now()
	go func(uri string) {
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
		defer cancel()
		err := s.rpc(ctx, "finishLink", map[string]any{"deviceLinkUri": uri, "deviceName": "Wazig hub"}, nil)
		s.linkMu.Lock()
		if s.linkURI == uri {
			if err == nil {
				s.linkURI = ""
			} else {
				s.linkAt = time.Time{}
			}
		}
		s.linkMu.Unlock()
	}(result.URI)
	return result.URI, nil
}

func (s *signalProvider) linkRoute(w http.ResponseWriter, r *http.Request, pngRoute bool) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	uri, err := s.link(ctx)
	if err != nil {
		signalError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !pngRoute {
		if uri == "" {
			writeJSON(w, http.StatusOK, map[string]string{"status": "linked"})
		} else {
			writeJSON(w, http.StatusOK, map[string]string{"status": "unlinked", "uri": uri})
		}
		return
	}
	if uri == "" {
		fail(w, http.StatusNotFound, "Signal already linked")
		return
	}
	code, err := qr.Encode(uri, qr.M, qr.Auto)
	if err != nil {
		signalError(w, err)
		return
	}
	side := code.Bounds().Dx() * 6
	code, err = barcode.Scale(code, side, side)
	if err != nil {
		signalError(w, err)
		return
	}
	img := image.NewRGBA(image.Rect(0, 0, side+48, side+48))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(24, 24, side+24, side+24), code, image.Point{}, draw.Src)
	var data bytes.Buffer
	if png.Encode(&data, img) != nil {
		fail(w, http.StatusBadGateway, "Signal QR unavailable")
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Write(data.Bytes())
}

func (s *signalProvider) route(w http.ResponseWriter, r *http.Request, path, chat string, body []byte) {
	if _, err := signalTarget(chat, ""); err != nil {
		fail(w, http.StatusBadRequest, "invalid Signal chat")
		return
	}
	if path == "messages" && r.Method == http.MethodGet {
		rows, err := s.store.messages(chat, r.URL.Query().Get("before"), queryLimit(r, 80))
		if err != nil {
			fail(w, http.StatusBadRequest, "Signal history unavailable")
			return
		}
		writeJSON(w, http.StatusOK, rows)
		return
	}
	if strings.HasPrefix(path, "media/") && r.Method == http.MethodGet {
		s.media(w, r, path, chat)
		return
	}
	if r.Method != http.MethodPost || (path != "send" && path != "react" && path != "mark-read") {
		fail(w, http.StatusBadGateway, "Signal action unsupported")
		return
	}
	var input slackWrite
	var attachment string
	var uploaded *signalAttachment
	keepUpload := false
	defer func() {
		if uploaded != nil && !keepUpload {
			os.Remove(uploaded.Path)
		}
	}()
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if path != "send" || r.ParseMultipartForm(64<<20) != nil {
			fail(w, http.StatusBadRequest, "invalid multipart form")
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		input = slackWrite{Chat: chat, Text: r.FormValue("text"), ClientID: r.FormValue("client_id")}
		file, header, err := r.FormFile("file")
		if err != nil {
			fail(w, http.StatusBadRequest, "file required")
			return
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, 64<<20))
		if err != nil {
			fail(w, http.StatusBadRequest, "invalid file")
			return
		}
		contentType, _, err := mime.ParseMediaType(header.Header.Get("Content-Type"))
		if err != nil {
			contentType = http.DetectContentType(data)
		}
		if err := os.MkdirAll(s.uploads, 0700); err != nil {
			signalError(w, err)
			return
		}
		saved, err := os.CreateTemp(s.uploads, "upload-")
		if err != nil {
			signalError(w, err)
			return
		}
		uploaded = &signalAttachment{Filename: filepath.Base(header.Filename), ContentType: contentType, Size: int64(len(data)), Path: saved.Name()}
		_, writeErr := saved.Write(data)
		closeErr := saved.Close()
		if writeErr != nil || closeErr != nil {
			fail(w, http.StatusBadGateway, "Signal upload unavailable")
			return
		}
		attachment = "data:" + contentType + ";filename=" + url.PathEscape(filepath.Base(header.Filename)) + ";base64," + base64.StdEncoding.EncodeToString(data)
	} else if json.Unmarshal(body, &input) != nil {
		fail(w, http.StatusBadRequest, "invalid json")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	account, self, err := s.identity(ctx)
	if err != nil {
		signalError(w, err)
		return
	}
	if account == "" {
		fail(w, http.StatusBadGateway, "Signal unlinked")
		return
	}
	params, err := signalTarget(chat, self)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid Signal chat")
		return
	}
	params["account"] = account
	if path == "mark-read" {
		if err := s.markRead(ctx, account, chat, input.MessageID); err != nil {
			signalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	method := "send"
	if path == "react" {
		if input.Emoji == "" {
			fail(w, http.StatusBadRequest, "emoji required")
			return
		}
		author, ts, err := splitSignalID(input.Msg)
		if err != nil {
			fail(w, http.StatusBadRequest, "invalid Signal message")
			return
		}
		method = "sendReaction"
		params["targetAuthor"], params["targetTimestamp"], params["emoji"] = author, ts, input.Emoji
	} else {
		if input.Text == "" && attachment == "" {
			fail(w, http.StatusBadRequest, "message required")
			return
		}
		params["message"] = input.Text
		if attachment != "" {
			params["attachments"] = []string{attachment}
		}
		if input.ReplyTo != "" {
			author, ts, err := splitSignalID(input.ReplyTo)
			if err != nil {
				fail(w, http.StatusBadRequest, "invalid Signal reply")
				return
			}
			params["quoteAuthor"], params["quoteTimestamp"] = author, ts
		}
	}
	var result struct {
		Timestamp int64 `json:"timestamp"`
	}
	if err := s.rpc(ctx, method, params, &result); err != nil {
		signalError(w, err)
		return
	}
	if result.Timestamp <= 0 {
		fail(w, http.StatusBadGateway, "Signal send failed")
		return
	}
	m := signalMessage{Chat: chat, ID: signalMessageID(self, result.Timestamp), Author: self, TS: result.Timestamp, Text: input.Text, FromMe: true, Quote: input.ReplyTo}
	if path == "react" {
		m.ReactionTo, m.Emoji = input.Msg, input.Emoji
	}
	if uploaded != nil {
		m.Attachments = []signalAttachment{*uploaded}
	}
	if err := s.store.put(m); err != nil {
		signalError(w, err)
		return
	}
	keepUpload = true
	kind := "msg"
	if path == "react" {
		kind = "reaction"
	}
	s.events.emit(sseEvent{Chat: chat, TS: signalTime(m.TS), Kind: kind})
	writeJSON(w, http.StatusOK, sendReply{ClientID: input.ClientID, MsgID: m.ID, TS: signalTime(m.TS), Status: "sent"})
}

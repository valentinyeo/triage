package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/valentin-yeo/triage/internal/slack"
)

type hub struct {
	key          string
	teams        map[string]*slackTeam
	teamIDs      []string
	waURL        *url.URL
	waKey        string
	waClient     *http.Client
	events       *eventHub
	signal       *signalProvider
	telegram     *telegramProvider
	uploadLedger *slackUploadLedger
	cohereKey    string
	cohereURL    string
	cohereClient *http.Client
}

func newHub(key string) *hub {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	return &hub{key: key, teams: map[string]*slackTeam{}, waClient: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, events: newEventHub()}
}

func readKey(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", errors.New("key file unavailable")
	}
	key := strings.TrimSpace(string(b))
	if len(key) < 32 || strings.ContainsAny(key, "\r\n") {
		return "", errors.New("invalid key file")
	}
	return key, nil
}

func defaultTokens() string {
	if userHome, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(userHome, ".config", "triage", "slack-workspaces.json")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	home := os.Getenv("TRIAGE_HOME")
	if home == "" {
		userHome, _ := os.UserHomeDir()
		home = filepath.Join(userHome, "projects", "triage")
	}
	return filepath.Join(home, "slack-workspaces.json")
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8800", "listen address")
	keyFile := flag.String("key-file", "", "file containing the hub bearer key")
	tokens := flag.String("tokens", defaultTokens(), "Slack workspace metadata; credentials come from 1Password")
	teams := flag.String("slack-teams", "", "comma-separated Slack team ids")
	waURL := flag.String("wa-url", "", "wa-bridge base URL; empty disables WhatsApp")
	waKeyFile := flag.String("wa-key-file", "", "file containing the wa-bridge bearer key")
	cohereKeyFile := flag.String("cohere-key-file", "", "file containing the Cohere API key; empty disables transcription")
	signalURL := flag.String("signal-url", "", "loopback signal-cli HTTP URL; empty disables Signal")
	signalDB := flag.String("signal-db", "", "SQLite history path; required when Signal is enabled")
	telegramSession := flag.String("telegram-session", "", "private Telegram session file; requires telegram-app-file")
	telegramAppFile := flag.String("telegram-app-file", "", "private Telegram API application file; requires telegram-session")
	flag.Parse()
	key, err := readKey(*keyFile)
	if err != nil {
		log.Fatal(err)
	}
	h := newHub(key)
	h.uploadLedger = &slackUploadLedger{dir: filepath.Join(filepath.Dir(*keyFile), "slack-uploads")}
	if strings.TrimSpace(*teams) != "" {
		cfg, err := slack.LoadConfig(*tokens)
		if err != nil {
			log.Fatal("Slack sign-ins unavailable")
		}
		for _, id := range strings.Split(*teams, ",") {
			id = strings.TrimSpace(id)
			ws, ok := cfg.Workspaces[id]
			if id == "" || strings.Contains(id, ":") || !ok || ws.XOXC == "" || cfg.Cookie(ws) == "" {
				log.Fatal("invalid Slack team configuration")
			}
			if h.teams[id] != nil {
				continue
			}
			t := newSlackTeam(id, ws, cfg.Cookie(ws))
			h.teams[id] = t
			h.teamIDs = append(h.teamIDs, id)
		}
	}
	if *waURL != "" && *waKeyFile != "" {
		u, err := url.Parse(*waURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			log.Fatal("invalid wa-bridge URL")
		}
		h.waURL = u
		h.waKey, err = readKey(*waKeyFile)
		if err != nil {
			log.Fatal(err)
		}
	}
	if *cohereKeyFile != "" {
		h.cohereKey, err = readKey(*cohereKeyFile)
		if err != nil {
			log.Fatal(err)
		}
	}
	if *signalURL != "" {
		h.signal, err = newSignalProvider(*signalURL, *signalDB, h.events)
		if err != nil {
			log.Fatal(err)
		}
		defer h.signal.close()
	}
	if *telegramSession != "" && *telegramAppFile != "" {
		h.telegram, err = newTelegramProvider(*telegramSession, *telegramAppFile, h.events)
		if err != nil {
			log.Fatal(err)
		}
	}
	go h.run(context.Background())
	server := &http.Server{Addr: *listen, Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	log.Print("hub listening")
	if server.ListenAndServe() != nil {
		log.Fatal("hub server stopped")
	}
}

type responseRecorder struct {
	http.ResponseWriter
	status int
	rows   int
}

func (w *responseRecorder) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	if status >= 100 && status < 200 && status != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *responseRecorder) Flush() {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *responseRecorder) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	if recorder, ok := w.(*responseRecorder); ok {
		value := reflect.ValueOf(v)
		if value.Kind() == reflect.Slice {
			recorder.rows = value.Len()
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func (h *hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	recorder := &responseRecorder{ResponseWriter: w, rows: -1}
	path := r.URL.Path
	for _, prefix := range []string{"/v1/wazig/media/", "/v1/wazig/avatar/", "/v1/wazig/workspace-icon/", "/link/"} {
		if strings.HasPrefix(path, prefix) {
			path = prefix + "..."
			break
		}
	}
	provider := "other"
	if strings.HasPrefix(r.URL.Path, "/v1/wazig/media/") {
		chat, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/wazig/media/"), "/")
		provider = "whatsapp"
		for _, name := range []string{"slack", "signal", "telegram"} {
			if strings.HasPrefix(chat, name+":") {
				provider = name
				break
			}
		}
	}
	defer func() {
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		log.Printf("req method=%s path=%s status=%d rows=%d ms=%d provider=%s", r.Method, path, status, recorder.rows, time.Since(start).Milliseconds(), provider)
	}()
	var timing *requestTiming
	route := "other"
	switch r.URL.Path {
	case "/v1/wazig/chats":
		route = "chats"
	case "/v1/wazig/messages":
		route = "messages"
	case "/v1/wazig/send":
		route = "send"
	case "/v1/wazig/react":
		route = "react"
	case "/v1/wazig/mark-read":
		route = "mark-read"
	case "/v1/wazig/transcribe":
		route = "transcribe"
	case "/v1/wazig/transcribe/status":
		route = "transcribe-status"
	}
	timing = &requestTiming{methods: map[string]methodTiming{}}
	r = r.WithContext(context.WithValue(r.Context(), timingKey{}, timing))
	defer func() { timing.log(route, time.Since(start)) }()
	h.serve(recorder, r)
}

func (h *hub) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/version" {
		serveVersion(w, r)
		return
	}
	if r.URL.Path == "/signal-status" {
		h.serveSignalStatus(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/link/") || r.URL.Path == "/v1/wazig/telegram/link-page" || r.URL.Path == "/v1/wazig/signal/link-page" {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Robots-Tag", "noindex")
	}
	if strings.HasPrefix(r.URL.Path, "/link/signal/") {
		if h.signal == nil {
			fail(w, http.StatusNotFound, "not found")
		} else {
			h.signal.linkPageRoute(w, r)
		}
		return
	}
	if strings.HasPrefix(r.URL.Path, "/link/") {
		if h.telegram == nil {
			fail(w, http.StatusNotFound, "not found")
		} else {
			h.telegram.linkPageRoute(w, r)
		}
		return
	}
	provided := r.Header.Get("Authorization")
	got := sha256.Sum256([]byte(strings.TrimPrefix(provided, "Bearer ")))
	want := sha256.Sum256([]byte(h.key))
	if !strings.HasPrefix(provided, "Bearer ") || len(h.key) < 32 || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/v1/wazig/") {
		fail(w, http.StatusNotFound, "not found")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1/wazig/")
	if path == "telegram/link-page" {
		if h.telegram == nil || (r.Method != http.MethodPost && r.Method != http.MethodGet) {
			fail(w, http.StatusNotFound, "not found")
			return
		}
		if r.Method == http.MethodGet {
			h.telegram.currentLinkPage(w, r)
		} else {
			h.telegram.mintLinkPage(w, r)
		}
		return
	}
	if path == "signal/link-page" {
		if h.signal == nil || (r.Method != http.MethodPost && r.Method != http.MethodGet) {
			fail(w, http.StatusNotFound, "not found")
			return
		}
		if r.Method == http.MethodGet {
			h.signal.currentLinkPage(w, r)
		} else {
			h.signal.mintLinkPage(w, r)
		}
		return
	}
	if path == "slack/emoji" || strings.HasPrefix(path, "slack/emoji/") {
		h.slackEmoji(w, r, path)
		return
	}
	if path == "events" && r.Method == http.MethodGet {
		h.serveEvents(w, r)
		return
	}
	if path == "chats" && r.Method == http.MethodGet {
		h.chats(w, r)
		return
	}
	if strings.HasPrefix(path, "workspace-icon/") {
		if r.Method != http.MethodGet {
			fail(w, http.StatusNotFound, "not found")
			return
		}
		h.workspaceIcon(w, r, strings.TrimPrefix(path, "workspace-icon/"))
		return
	}
	if h.signal != nil && (path == "signal/link" || path == "signal/link.png") {
		if r.Method != http.MethodGet {
			fail(w, http.StatusNotFound, "not found")
			return
		}
		h.signal.linkRoute(w, r, path == "signal/link.png")
		return
	}
	if h.telegram != nil && (path == "telegram/link" || path == "telegram/link.png" || path == "telegram/password") {
		h.telegram.linkRoute(w, r, path)
		return
	}
	if path == "transcribe/status" && r.Method == http.MethodGet {
		h.serveTranscribeStatus(w, r)
		return
	}
	if path == "transcribe" && r.Method == http.MethodPost {
		h.serveTranscribe(w, r)
		return
	}
	chat := r.URL.Query().Get("chat")
	var body []byte
	if r.Method == http.MethodPost {
		var err error
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			body, err = io.ReadAll(io.LimitReader(r.Body, (64<<20)+1))
			if err != nil || len(body) > 64<<20 {
				fail(w, http.StatusRequestEntityTooLarge, "upload exceeds 64 MB")
				return
			}
			_, params, parseErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if parseErr != nil {
				fail(w, http.StatusBadRequest, "invalid multipart form")
				return
			}
			parts := multipart.NewReader(bytes.NewReader(body), params["boundary"])
			for {
				part, partErr := parts.NextPart()
				if partErr == io.EOF {
					break
				}
				if partErr != nil {
					fail(w, http.StatusBadRequest, "invalid multipart form")
					return
				}
				if part.FormName() == "chat" {
					value, e := io.ReadAll(part)
					if e != nil {
						fail(w, http.StatusBadRequest, "invalid multipart form")
						return
					}
					chat = string(value)
				}
				part.Close()
			}
		} else {
			body, err = io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
			if err != nil || len(body) > 1<<20 {
				fail(w, http.StatusBadRequest, "invalid body")
				return
			}
			var fields struct {
				Chat string `json:"chat"`
			}
			if json.Unmarshal(body, &fields) != nil {
				fail(w, http.StatusBadRequest, "invalid json")
				return
			}
			chat = fields.Chat
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	if strings.HasPrefix(path, "media/") || strings.HasPrefix(path, "avatar/") {
		parts := strings.Split(path, "/")
		if len(parts) > 1 {
			chat = parts[1]
		}
	}
	if h.telegram != nil && strings.HasPrefix(chat, "telegram:") {
		h.telegram.route(w, r, path, chat, body)
		return
	}
	if h.signal != nil && strings.HasPrefix(chat, "signal:") {
		h.signal.route(w, r, path, chat, body)
		return
	}
	if strings.HasPrefix(chat, "slack:") {
		ids := strings.Split(chat, ":")
		if len(ids) != 3 || ids[2] == "" || h.teams[ids[1]] == nil {
			fail(w, http.StatusNotFound, "unknown Slack chat")
			return
		}
		h.slackRoute(w, r, path, chat, ids[2], body, h.teams[ids[1]])
		return
	}
	h.proxyWA(w, r, path, chat)
}

func queryLimit(r *http.Request, fallback int) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n <= 0 {
		return fallback
	}
	return min(n, 500)
}

var chatProviders = map[string]bool{"": true, "whatsapp": true, "slack": true, "signal": true, "telegram": true}

func (h *hub) whatsappChats(ctx context.Context, query string) ([]map[string]any, string) {
	resp, err := h.waRequest(ctx, http.MethodGet, "chats", query, nil, nil)
	if err != nil {
		log.Printf("whatsapp chats err=request")
		return nil, "WhatsApp unavailable"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Printf("whatsapp chats err=status status=%d", resp.StatusCode)
		return nil, "WhatsApp chats unavailable"
	}
	var rows []map[string]any
	if json.NewDecoder(resp.Body).Decode(&rows) != nil {
		log.Printf("whatsapp chats err=decode")
		return nil, "WhatsApp chats unavailable"
	}
	for _, row := range rows {
		if row == nil {
			log.Printf("whatsapp chats err=null_row")
			return nil, "WhatsApp chats unavailable"
		}
		row["provider"] = "whatsapp"
	}
	return rows, ""
}

func (h *hub) chats(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	provider := strings.ToLower(strings.TrimSpace(query.Get("provider")))
	if !chatProviders[provider] {
		fail(w, http.StatusBadRequest, "unknown provider")
		return
	}
	query.Del("provider")
	wants := func(name string) bool { return provider == "" || provider == name }
	rows := make([]map[string]any, 0)
	attempted, succeeded, lastErr := 0, 0, ""
	if wants("whatsapp") && h.waURL != nil {
		attempted++
		if got, code := h.whatsappChats(r.Context(), query.Encode()); code != "" {
			lastErr = code
		} else {
			succeeded++
			rows = append(rows, got...)
		}
	}
	if wants("slack") {
		for _, id := range h.teamIDs {
			attempted++
			got, err := h.teams[id].chats(r.Context(), query)
			if err != nil {
				log.Printf("slack chats team=%s err=%v", id, err)
				lastErr = "Slack chats unavailable"
				continue
			}
			succeeded++
			rows = append(rows, got...)
		}
	}
	if wants("signal") && h.signal != nil {
		attempted++
		succeeded++
		rows = append(rows, h.signal.chats(r.Context(), query)...)
	}
	if wants("telegram") && h.telegram != nil {
		attempted++
		succeeded++
		rows = append(rows, h.telegram.chats(r.Context(), query)...)
	}
	if attempted > 0 && succeeded == 0 {
		fail(w, http.StatusBadGateway, lastErr)
		return
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, _ := rows[i]["last_message_ts"].(string)
		b, _ := rows[j]["last_message_ts"].(string)
		at, _ := time.Parse(time.RFC3339Nano, a)
		bt, _ := time.Parse(time.RFC3339Nano, b)
		if at.Equal(bt) {
			ai, _ := rows[i]["jid"].(string)
			bi, _ := rows[j]["jid"].(string)
			return ai < bi
		}
		return at.After(bt)
	})
	if n := queryLimit(r, 250); len(rows) > n {
		rows = rows[:n]
	}
	writeJSON(w, http.StatusOK, rows)
}

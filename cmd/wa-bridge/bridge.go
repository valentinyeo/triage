package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

type wacli interface {
	run(mode whatsapp.Mode, args ...string) ([]byte, error)
}

type cliRunner struct {
	bin      string
	store    string
	timeout  time.Duration
	lockWait whatsapp.LockWait
}

var errStoreLocked = errors.New("store locked")

var errTimedOut = errors.New("timed out")

func isLockErr(err error) bool { return err != nil && errors.Is(err, errStoreLocked) }

var cliSlots = make(chan struct{}, maxConcurrentCLI)

func (c cliRunner) run(mode whatsapp.Mode, args ...string) ([]byte, error) {
	full := whatsapp.ArgsWait(c.store, mode, c.lockWait, args)
	ctx := context.Background()
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.bin, full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cliSlots <- struct{}{}
	err := cmd.Run()
	<-cliSlots
	if err != nil {
		if len(args) >= 2 && args[0] == "media" && args[1] == "download" {
			mediaDiagnostic(ctx.Err() != nil, strings.Contains(strings.ToLower(stderr.String()), "lock"), stderr.Bytes())
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("wacli %s: %w", whatsapp.SubPath(args), errTimedOut)
		}
		if strings.Contains(strings.ToLower(stderr.String()), "lock") {
			return nil, fmt.Errorf("wacli %s: %w", whatsapp.SubPath(args), errStoreLocked)
		}
		return nil, fmt.Errorf("wacli %s: %w (stderr: %s)", whatsapp.SubPath(args), err, whatsapp.RedactStderr(stderr.String(), args))
	}
	return stdout.Bytes(), nil
}

type config struct {
	statusCDNBase    string
	storeRoot        string
	accountsCSV      string
	wacliBin         string
	keysFile         string
	stateDir         string
	timeout          time.Duration
	mediaTimeout     time.Duration
	pollEvery        time.Duration
	hbEvery          time.Duration
	syncUnitTemplate string
	newCLI           cliFactory
	noQueuedReads    bool
}

type cliFactory func(account, store string, timeout time.Duration, lockWait whatsapp.LockWait) wacli

type Bridge struct {
	statusCDNBase    string
	storeRoot        string
	accountsFixed    []string
	wacliBin         string
	keysFile         string
	stateDir         string
	timeout          time.Duration
	mediaTimeout     time.Duration
	mediaFailureTTL  time.Duration
	pollEvery        time.Duration
	hbEvery          time.Duration
	lockWait         whatsapp.LockWait
	syncUnitTemplate string
	newCLI           cliFactory
	noQueuedReads    bool

	events     *eventRing
	sends      *sendStore
	media      *mediaQueue
	pauser     *pauser
	dlSem      chan struct{}
	avatars    *avatarCache
	httpClient *http.Client

	pollMu   sync.Mutex
	lastChat map[string]map[string]string
	activity map[string]string
	pollErr  map[string]string

	receiptsOnce sync.Once
	receiptsOK   bool
}

func newBridge(cfg config) (*Bridge, error) {
	if cfg.pollEvery <= 0 {
		cfg.pollEvery = 2 * time.Second
	}
	if cfg.hbEvery <= 0 {
		cfg.hbEvery = 20 * time.Second
	}
	if cfg.timeout <= 0 {
		cfg.timeout = 30 * time.Second
	}
	if cfg.mediaTimeout <= 0 {
		cfg.mediaTimeout = 10 * time.Minute
	}
	if cfg.wacliBin == "" {
		cfg.wacliBin = "wacli"
	}
	if cfg.statusCDNBase == "" {
		cfg.statusCDNBase = "https://mmg.whatsapp.net"
	}
	b := &Bridge{
		statusCDNBase:    cfg.statusCDNBase,
		storeRoot:        cfg.storeRoot,
		accountsFixed:    parseAccounts(cfg.accountsCSV),
		wacliBin:         cfg.wacliBin,
		keysFile:         cfg.keysFile,
		stateDir:         cfg.stateDir,
		timeout:          cfg.timeout,
		mediaTimeout:     cfg.mediaTimeout,
		mediaFailureTTL:  15 * time.Minute,
		pollEvery:        cfg.pollEvery,
		hbEvery:          cfg.hbEvery,
		lockWait:         whatsapp.DefaultLockWait,
		syncUnitTemplate: cfg.syncUnitTemplate,
		noQueuedReads:    cfg.noQueuedReads,
		newCLI:           cfg.newCLI,
		lastChat:         map[string]map[string]string{},
		activity:         map[string]string{},
		pollErr:          map[string]string{},
		events:           newEventRing(eventKeep),
		media:            &mediaQueue{},
		dlSem:            make(chan struct{}, maxMediaDownloads),
		avatars:          newAvatarCache(24 * time.Hour),
		httpClient: &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if b.newCLI == nil {
		b.newCLI = func(account, store string, timeout time.Duration, lockWait whatsapp.LockWait) wacli {
			return cliRunner{bin: b.wacliBin, store: store, timeout: timeout, lockWait: lockWait}
		}
	}
	if b.syncUnitTemplate != "" {
		b.pauser = newPauser(b.syncUnitTemplate, execUnitRunner{}, func(account, chat, kind string) {
			b.events.emit(account, chat, kind, nowTS())
		})
		b.pauser.newCLI = func(account string, timeout time.Duration) (wacli, error) {
			return b.cliFor(account, timeout, whatsapp.PausedLockWait)
		}
	}
	if err := os.MkdirAll(filepath.Join(b.stateDir, "tmp"), 0o700); err != nil {
		return nil, fmt.Errorf("state dir: %w", err)
	}
	sends, err := newSendStore(filepath.Join(b.stateDir, "sends.jsonl"), sendKeep)
	if err != nil {
		return nil, err
	}
	b.sends = sends
	return b, nil
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

func (b *Bridge) cliFor(account string, timeout time.Duration, lockWait whatsapp.LockWait) (wacli, error) {
	if !whatsapp.ValidAccount(account) {
		return nil, fmt.Errorf("unknown account %q", account)
	}
	store, err := whatsapp.StorePath(b.storeRoot, account)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(store); err != nil {
		return nil, fmt.Errorf("unknown account %q (no store at %s)", account, store)
	}
	return b.newCLI(account, store, timeout, lockWait), nil
}

func (b *Bridge) cli(account string) (wacli, error) {
	return b.cliFor(account, b.timeout, b.lockWait)
}

func (b *Bridge) accounts() []string {
	if b.accountsFixed != nil {
		return b.accountsFixed
	}
	return discoverAccounts(b.storeRoot)
}

func parseAccounts(csv string) []string {
	if strings.TrimSpace(csv) == "" {
		return nil
	}
	var out []string
	for _, a := range strings.Split(csv, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

func discoverAccounts(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if e.Name() == "wacli" {
			names = append(names, "personal")
			continue
		}
		if rest, ok := strings.CutPrefix(e.Name(), "wacli-"); ok && rest != "" && whatsapp.ValidAccount(rest) {
			names = append(names, rest)
		}
	}
	sort.Strings(names)
	return names
}

const (
	maxConcurrentCLI  = 4
	maxMediaDownloads = 2
	maxSSESubscribers = 20
	maxClientID       = 128
)

type ctxDevice struct{}

func deviceKey(r *http.Request) keyEntry {
	k, _ := r.Context().Value(ctxDevice{}).(keyEntry)
	return k
}

func sendKey(r *http.Request, clientID string) string {
	return deviceKey(r).Name + "\x00" + r.URL.Path + "\x00" + clientID
}

func (b *Bridge) routes() *http.ServeMux {
	mux := http.NewServeMux()
	h := func(pattern string, fn http.HandlerFunc) { mux.HandleFunc(pattern, b.wrap(fn)) }
	h("GET /v1/health", b.handleHealth)
	h("GET /v1/accounts", b.handleAccounts)
	h("GET /v1/chats", b.handleChats)
	h("GET /v1/messages", b.handleMessages)
	h("GET /v1/statuses", b.handleStatuses)
	h("GET /v1/groups", b.handleGroups)
	h("GET /v1/media/{account}/{chat}/{msg}", b.handleMedia)
	h("GET /v1/avatar/{account}/{jid}", b.handleAvatar)
	h("POST /v1/send", b.handleSend)
	h("POST /v1/react", b.handleReact)
	h("POST /v1/delete", b.handleDelete)
	h("POST /v1/mark-read", b.handleMarkRead)
	h("POST /v1/archive", b.handleArchive)
	h("POST /v1/archive-batch", b.handleArchiveBatch)
	h("GET /v1/events", b.handleEvents)
	return mux
}

func (b *Bridge) wrap(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		keys, err := loadKeys(b.keysFile)
		if err != nil {
			log.Printf("keys: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "keys unavailable"})
			return
		}
		key, ok, status := authorize(keys, r)
		if !ok {
			log.Printf("auth %s %s %d", r.Method, r.URL.Path, status)
			writeJSON(w, status, map[string]any{"error": "unauthorized"})
			return
		}
		lw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		fn(lw, r.WithContext(context.WithValue(r.Context(), ctxDevice{}, key)))
		log.Printf("%s %s %s %d %s", key.Name, r.Method, r.URL.Path, lw.status, time.Since(start).Round(time.Millisecond))
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func splitPrefix(id string) (account, bare string) {
	if a, rest, ok := strings.Cut(id, ":"); ok && a != "" && whatsapp.ValidAccount(a) {
		return a, rest
	}
	return "", id
}

func resolveID(accountParam, id string) (account, bare string, err error) {
	pa, bare := splitPrefix(id)
	if accountParam != "" && pa != "" && pa != accountParam {
		return "", "", fmt.Errorf("id %q belongs to account %q, request says %q", id, pa, accountParam)
	}
	if pa != "" {
		return pa, bare, nil
	}
	if accountParam == "" {
		return "", "", fmt.Errorf("id %q carries no account and none was given", id)
	}
	return accountParam, id, nil
}

func prefixRow(row json.RawMessage, account string, fields ...string) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(row, &m); err != nil {
		return nil, fmt.Errorf("parse row: %w", err)
	}
	for _, f := range fields {
		if v, ok := m[f]; ok {
			var s string
			if json.Unmarshal(v, &s) == nil && s != "" {
				prefixed, err := json.Marshal(account + ":" + s)
				if err != nil {
					return nil, err
				}
				m[f] = prefixed
			}
		}
	}
	return json.Marshal(m)
}

func prefixRows(raw json.RawMessage, account string, fields ...string) ([]json.RawMessage, error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("parse rows: %w", err)
	}
	out := make([]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		p, err := prefixRow(row, account, fields...)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func atoiDefault(s string, def, max int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return def
	}
	if max > 0 && n > max {
		n = max
	}
	return n
}

func nowTS() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func (b *Bridge) requestAccounts(param string) []string {
	if param != "" {
		return []string{param}
	}
	return b.accounts()
}

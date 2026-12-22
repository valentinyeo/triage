package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"
)

const (
	pollEveryDefault      = 10 * time.Second
	heartbeatEveryDefault = 20 * time.Second
	ringWindow            = 24 * time.Hour
	clientBuffer          = 64
)

type sseEvent struct {
	ID      int64  `json:"id"`
	Account string `json:"account"`
	Chat    string `json:"chat"`
	TS      string `json:"ts"`
	Kind    string `json:"kind"`

	at time.Time
}

type convState struct {
	Latest   string
	Unread   int
	Mentions int
}

type convRaw struct {
	ID       string          `json:"id"`
	Latest   json.RawMessage `json:"latest"`
	Unread   int             `json:"unread_count"`
	Mentions int             `json:"mention_count"`
}

func parseCounts(body []byte) map[string]convState {
	var raw struct {
		Channels []convRaw `json:"channels"`
		IMs      []convRaw `json:"ims"`
		MPIMs    []convRaw `json:"mpims"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil
	}
	m := map[string]convState{}
	for _, arr := range [][]convRaw{raw.Channels, raw.IMs, raw.MPIMs} {
		for _, c := range arr {
			if c.ID == "" {
				continue
			}
			m[c.ID] = convState{Latest: parseTS(c.Latest), Unread: c.Unread, Mentions: c.Mentions}
		}
	}
	return m
}

func parseTS(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		TS string `json:"ts"`
	}
	if json.Unmarshal(raw, &o) == nil {
		return o.TS
	}
	return ""
}

func formatSSE(e sseEvent) []byte {
	data, _ := json.Marshal(e)
	return []byte(fmt.Sprintf("id: %d\ndata: %s\n\n", e.ID, data))
}

type eventHub struct {
	mu      sync.Mutex
	nextID  int64
	ring    []sseEvent
	seen    map[string]convState
	clients map[chan []byte]struct{}
}

func newEventHub() *eventHub {
	return &eventHub{seen: map[string]convState{}, clients: map[chan []byte]struct{}{}}
}

func (h *eventHub) join(lastID string) (chan []byte, []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan []byte, clientBuffer)
	h.clients[ch] = struct{}{}
	if lastID == "" {
		return ch, h.resetLocked()
	}
	id, err := strconv.ParseInt(lastID, 10, 64)
	if err != nil {
		return ch, h.resetLocked()
	}
	if len(h.ring) > 0 && id < h.ring[0].ID {
		return ch, h.resetLocked()
	}
	var b []byte
	for _, e := range h.ring {
		if e.ID > id {
			b = append(b, formatSSE(e)...)
		}
	}
	return ch, b
}

func (h *eventHub) resetLocked() []byte {
	return []byte(fmt.Sprintf("id: %d\nevent: reset\ndata: {}\n\n", h.nextID))
}

func (h *eventHub) leave(ch chan []byte) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.clients, ch)
	return len(h.clients) == 0
}

func (h *eventHub) emitLocked(e sseEvent) {
	h.nextID++
	e.ID = h.nextID
	e.at = time.Now()
	h.ring = append(h.ring, e)
	deadline := e.at.Add(-ringWindow)
	cut := 0
	for cut < len(h.ring) && h.ring[cut].at.Before(deadline) {
		cut++
	}
	if cut > 0 {
		h.ring = append(h.ring[:0], h.ring[cut:]...)
	}
	raw := formatSSE(e)
	for c := range h.clients {
		select {
		case c <- raw:
		default:
		}
	}
}

func (h *eventHub) diff(account string, counts map[string]convState) {
	chats := make([]string, 0, len(counts))
	for c := range counts {
		chats = append(chats, c)
	}
	sort.Strings(chats)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, chat := range chats {
		st := counts[chat]
		prev, ok := h.seen[chat]
		if !ok {
			h.seen[chat] = st
			continue
		}
		if st.Latest != "" && st.Latest != prev.Latest {
			h.emitLocked(sseEvent{Account: account, Chat: chat, TS: st.Latest, Kind: "msg"})
		}
		if st.Unread < prev.Unread {
			ts := st.Latest
			if ts == "" {
				ts = prev.Latest
			}
			h.emitLocked(sseEvent{Account: account, Chat: chat, TS: ts, Kind: "read"})
		}
		h.seen[chat] = st
	}
}

func (b *bridge) ensurePoller() {
	b.pollMu.Lock()
	defer b.pollMu.Unlock()
	if b.pollStop == nil {
		b.pollStop = make(chan struct{})
		go b.pollLoop(b.pollStop)
	}
}

func (b *bridge) stopPoller() {
	b.pollMu.Lock()
	defer b.pollMu.Unlock()
	if b.pollStop != nil {
		close(b.pollStop)
		b.pollStop = nil
	}
}

func (b *bridge) pollLoop(stop chan struct{}) {
	t := time.NewTicker(b.pollEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			b.pollOnce()
		}
	}
}

func (b *bridge) pollOnce() {
	b.limit.wait("users.counts")
	status, body, _, err := b.callUpstream("users.counts", url.Values{})
	if err != nil || status != http.StatusOK || !okTrue(body) {
		return
	}
	b.hub.diff(b.accountID(), parseCounts(body))
}

func (b *bridge) serveEvents(w http.ResponseWriter, r *http.Request) {
	if !b.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "not_authed"})
		return
	}
	fl, _ := w.(http.Flusher)
	ch, initial := b.hub.join(r.Header.Get("Last-Event-ID"))
	defer func() {
		if b.hub.leave(ch) {
			b.stopPoller()
		}
	}()
	b.ensurePoller()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if len(initial) > 0 {
		w.Write(initial)
	}
	if fl != nil {
		fl.Flush()
	}
	hb := time.NewTicker(b.heartbeatEvery)
	defer hb.Stop()
	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-hb.C:
			w.Write([]byte(": hb\n\n"))
			if fl != nil {
				fl.Flush()
			}
		case raw := <-ch:
			w.Write(raw)
			if fl != nil {
				fl.Flush()
			}
		}
	}
}

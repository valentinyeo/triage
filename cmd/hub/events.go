package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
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
	Account string `json:"account,omitempty"`
	Chat    string `json:"chat,omitempty"`
	TS      string `json:"ts"`
	Kind    string `json:"kind"`
	at      time.Time
}

type eventHub struct {
	mu      sync.Mutex
	nextID  int64
	ring    []sseEvent
	clients map[chan sseEvent]struct{}
}

func newEventHub() *eventHub {
	return &eventHub{nextID: time.Now().UnixMicro(), clients: map[chan sseEvent]struct{}{}}
}

func (h *eventHub) pruneLocked() {
	cut := 0
	deadline := time.Now().Add(-ringWindow)
	for cut < len(h.ring) && h.ring[cut].at.Before(deadline) {
		cut++
	}
	if cut > 0 {
		h.ring = append(h.ring[:0], h.ring[cut:]...)
	}
}

func (h *eventHub) emit(e sseEvent) sseEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextID++
	e.ID = h.nextID
	e.at = time.Now()
	if e.TS == "" {
		e.TS = e.at.UTC().Format(time.RFC3339Nano)
	}
	h.pruneLocked()
	h.ring = append(h.ring, e)
	for ch := range h.clients {
		select {
		case ch <- e:
		default:
			delete(h.clients, ch)
			close(ch)
		}
	}
	return e
}

func (h *eventHub) join(last string) (chan sseEvent, []sseEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneLocked()
	ch := make(chan sseEvent, clientBuffer)
	h.clients[ch] = struct{}{}
	id, err := strconv.ParseInt(last, 10, 64)
	first := h.nextID + 1
	if len(h.ring) > 0 {
		first = h.ring[0].ID
	}
	if err != nil || id < first-1 || id > h.nextID {
		return ch, []sseEvent{{ID: h.nextID, Kind: "reset", TS: time.Now().UTC().Format(time.RFC3339Nano)}}
	}
	replay := make([]sseEvent, 0)
	for _, e := range h.ring {
		if e.ID > id {
			replay = append(replay, e)
		}
	}
	return ch, replay
}

func (h *eventHub) leave(ch chan sseEvent) {
	h.mu.Lock()
	delete(h.clients, ch)
	h.mu.Unlock()
}

func writeSSE(w http.ResponseWriter, f http.Flusher, e sseEvent) bool {
	data, err := json.Marshal(e)
	if err != nil {
		return false
	}
	if _, err = fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.ID, data); err != nil {
		return false
	}
	f.Flush()
	return true
}

func (h *hub) serveEvents(w http.ResponseWriter, r *http.Request) {
	f, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	ch, replay := h.events.join(r.Header.Get("Last-Event-ID"))
	defer h.events.leave(ch)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	f.Flush()
	for _, e := range replay {
		if !writeSSE(w, f, e) {
			return
		}
	}
	hb := time.NewTicker(heartbeatEveryDefault)
	defer hb.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-ch:
			if !ok || !writeSSE(w, f, e) {
				return
			}
		case <-hb.C:
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil {
				return
			}
			f.Flush()
		}
	}
}

func (h *hub) pollSlack(ctx context.Context) {
	for _, id := range h.teamIDs {
		t := h.teams[id]
		counts, err := t.counts(ctx, false)
		if err != nil {
			if !t.pollFailed {
				h.events.emit(sseEvent{Kind: "reset"})
			}
			t.pollFailed = true
			continue
		}
		if t.pollFailed || t.seen == nil {
			t.cache.invalidateMethod("conversations.list")
			h.events.emit(sseEvent{Kind: "reset"})
		}
		t.pollFailed = false
		channels := make([]string, 0, len(counts))
		for channel := range counts {
			channels = append(channels, channel)
		}
		sort.Strings(channels)
		for _, channel := range channels {
			st := counts[channel]
			prev, had := t.seen[channel]
			chat := "slack:" + id + ":" + channel
			if had && st.Latest != "" && st.Latest != prev.Latest {
				t.cache.invalidateChannel(channel)
				h.events.emit(sseEvent{Chat: chat, Kind: "msg", TS: slackTimestamp(st.Latest)})
			} else if !had && t.seen != nil {
				t.cache.invalidateMethod("conversations.list")
				h.events.emit(sseEvent{Chat: chat, Kind: "msg", TS: slackTimestamp(st.Latest)})
			}
			if had && (st.Unread != prev.Unread || st.Mentions != prev.Mentions) {
				h.events.emit(sseEvent{Chat: chat, Kind: "read", TS: slackTimestamp(st.Latest)})
			}
		}
		for channel := range t.seen {
			if _, ok := counts[channel]; !ok {
				t.cache.invalidateMethod("conversations.list")
				t.cache.invalidateChannel(channel)
				h.events.emit(sseEvent{Chat: "slack:" + id + ":" + channel, Kind: "msg"})
			}
		}
		t.seen = counts
	}
}

func (h *hub) run(ctx context.Context) {
	if h.telegram != nil {
		go h.telegram.run(ctx)
	}
	if h.signal != nil {
		go h.signal.run(ctx)
	}
	if h.waURL != nil {
		go h.runWAEvents(ctx)
	}
	h.pollSlack(ctx)
	ticker := time.NewTicker(pollEveryDefault)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.pollSlack(ctx)
		}
	}
}

func (h *hub) runWAEvents(ctx context.Context) {
	last := ""
	ticker := time.NewTicker(pollEveryDefault)
	defer ticker.Stop()
	for {
		h.waEventSession(ctx, &last)
		if ctx.Err() != nil {
			return
		}
		h.events.emit(sseEvent{Kind: "reset"})
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *hub) waEventSession(ctx context.Context, last *string) {
	headers := http.Header{}
	if *last != "" {
		headers.Set("Last-Event-ID", *last)
	}
	resp, err := h.waRequest(ctx, http.MethodGet, "events", "", nil, headers)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	reader := bufio.NewReader(resp.Body)
	id := ""
	data := make([]string, 0)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if len(data) > 0 {
				var e sseEvent
				n, parseErr := strconv.ParseInt(id, 10, 64)
				if parseErr != nil || json.Unmarshal([]byte(strings.Join(data, "\n")), &e) != nil || e.ID != n || e.Kind == "" {
					return
				}
				if e.Account != "" && e.Chat != "" && !strings.Contains(e.Chat, ":") {
					e.Chat = e.Account + ":" + e.Chat
				}
				h.events.emit(e)
				*last = id
			}
			id = ""
			data = data[:0]
		} else if strings.HasPrefix(line, "id:") {
			id = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		} else if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
}

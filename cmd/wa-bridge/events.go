package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

const (
	eventKeep = 24 * time.Hour
	pollLimit = 100
)

const (
	kindMsg        = "msg"
	kindRead       = "read"
	kindArchive    = "archive"
	kindMediaReady = "media-ready"
	kindReact      = "react"
	kindSend       = "send"
	kindDelete     = "delete"
	kindReset      = "reset"
)

type ringEvent struct {
	ID      int64  `json:"id"`
	Account string `json:"account"`
	Chat    string `json:"chat"`
	TS      string `json:"ts"`
	Kind    string `json:"kind"`
}

type eventRing struct {
	mu   sync.Mutex
	next int64
	evs  []ringEvent
	keep time.Duration
	subs map[chan ringEvent]struct{}
}

func newEventRing(keep time.Duration) *eventRing {
	return &eventRing{next: time.Now().UnixMilli(), keep: keep, subs: map[chan ringEvent]struct{}{}}
}

func (r *eventRing) emit(account, chat, kind, ts string) ringEvent {
	if ts == "" {
		ts = nowTS()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ev := ringEvent{ID: r.next, Account: account, Chat: chat, TS: ts, Kind: kind}
	r.next++
	r.evs = append(r.evs, ev)
	if i := r.firstExpiredLocked(); i > 0 {
		r.evs = r.evs[i:]
	}
	for ch := range r.subs {
		select {
		case ch <- ev:
		default:
			delete(r.subs, ch)
			close(ch)
		}
	}
	return ev
}

func (r *eventRing) firstExpiredLocked() int {
	cut := time.Now().Add(-r.keep)
	for i, ev := range r.evs {
		ts, err := time.Parse(time.RFC3339, ev.TS)
		if err != nil || !ts.Before(cut) {
			return i
		}
	}
	return 0
}

func (r *eventRing) subscribe() (ch chan ringEvent, replay []ringEvent, maxID int64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.subs) >= maxSSESubscribers {
		return nil, nil, 0, fmt.Errorf("event stream limit of %d reached", maxSSESubscribers)
	}
	ch = make(chan ringEvent, 256)
	r.subs[ch] = struct{}{}
	return ch, slices.Clone(r.evs), r.next - 1, nil
}

func (r *eventRing) unsubscribe(ch chan ringEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.subs, ch)
}

func (b *Bridge) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	last := parseLastEventID(r.Header.Get("Last-Event-ID"))
	ch, replay, maxID, err := b.events.subscribe()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "too many event streams"})
		return
	}
	defer b.events.unsubscribe(ch)

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	lastSent := int64(0)
	if last == 0 {
		writeSSE(w, flusher, ringEvent{ID: maxID, Kind: kindReset, TS: nowTS()})
		lastSent = maxID
	} else {
		first := int64(0)
		if len(replay) > 0 {
			first = replay[0].ID
		}
		if last < first-1 || last > maxID {
			writeSSE(w, flusher, ringEvent{ID: maxID, Kind: kindReset, TS: nowTS()})
			lastSent = maxID
		}
		for _, ev := range replay {
			if ev.ID > last && ev.ID > lastSent {
				writeSSE(w, flusher, ev)
				lastSent = ev.ID
			}
		}
	}

	hb := time.NewTicker(b.hbEvery)
	defer hb.Stop()
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev.ID > lastSent {
				writeSSE(w, flusher, ev)
				lastSent = ev.ID
			}
		case <-hb.C:
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

func writeSSE(w http.ResponseWriter, f http.Flusher, ev ringEvent) {
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "id: %d\ndata: %s\n\n", ev.ID, data)
	f.Flush()
}

func parseLastEventID(s string) int64 {
	id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || id < 0 {
		return 0
	}
	return id
}

func (b *Bridge) pollLoop(ctx context.Context) {
	tick := time.NewTicker(b.pollEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			b.pollOnce()
		}
	}
}

func (b *Bridge) pollOnce() {
	for _, account := range b.accounts() {
		b.pollAccount(account)
	}
}

func (b *Bridge) pollAccount(account string) {
	cli, err := b.cli(account)
	if err != nil {
		b.notePollErr(account, err)
		return
	}
	out, err := cli.run(whatsapp.Read, "chats", "list", "--limit", strconv.Itoa(pollLimit))
	if err != nil {
		b.notePollErr(account, err)
		return
	}
	data, err := whatsapp.Unwrap(out)
	if err != nil {
		b.notePollErr(account, err)
		return
	}
	checked, err := whatsapp.DecodeList(data, "chats")
	if err != nil {
		b.notePollErr(account, err)
		return
	}
	rows := make([]struct {
		JID           string `json:"jid"`
		LastMessageTS string `json:"last_message_ts"`
	}, len(checked))
	for i, raw := range checked {
		if err := json.Unmarshal(raw, &rows[i]); err != nil {
			b.notePollErr(account, fmt.Errorf("parse chats json: %w", err))
			return
		}
	}
	b.pollMu.Lock()
	prev, had := b.lastChat[account]
	delete(b.pollErr, account)
	b.pollMu.Unlock()

	cur := make(map[string]string, len(rows))
	var maxTS time.Time
	for _, row := range rows {
		if row.JID == "" {
			continue
		}
		ts, perr := time.Parse(time.RFC3339, row.LastMessageTS)
		if perr != nil {
			continue
		}
		cur[row.JID] = row.LastMessageTS
		if had && prev[row.JID] != row.LastMessageTS {
			b.events.emit(account, row.JID, kindMsg, row.LastMessageTS)
		}
		if ts.After(maxTS) {
			maxTS = ts
		}
	}
	b.pollMu.Lock()
	b.lastChat[account] = cur
	if !maxTS.IsZero() {
		b.activity[account] = maxTS.UTC().Format(time.RFC3339)
	}
	b.pollMu.Unlock()
}

func (b *Bridge) notePollErr(account string, err error) {
	b.pollMu.Lock()
	if b.pollErr[account] == err.Error() {
		b.pollMu.Unlock()
		return
	}
	b.pollErr[account] = err.Error()
	b.pollMu.Unlock()
	log.Printf("poll %s: %v", account, err)
}

func (b *Bridge) lastActivity(account string) string {
	b.pollMu.Lock()
	defer b.pollMu.Unlock()
	return b.activity[account]
}

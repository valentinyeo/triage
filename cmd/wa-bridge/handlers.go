package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

func (b *Bridge) handleHealth(w http.ResponseWriter, r *http.Request) {
	rows := make([]map[string]any, 0, 8)
	for _, a := range b.accounts() {
		state, _, err := b.authStatus(a)
		if err != nil {
			log.Printf("auth status %s: %v", a, err)
		}
		rows = append(rows, map[string]any{
			"account":       a,
			"state":         state,
			"last_event_at": b.lastActivity(a),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": rows})
}

func (b *Bridge) handleAccounts(w http.ResponseWriter, r *http.Request) {
	rows := make([]map[string]any, 0, 8)
	for _, a := range b.accounts() {
		state, jid, err := b.authStatus(a)
		if err != nil {
			log.Printf("auth status %s: %v", a, err)
		}
		rows = append(rows, map[string]any{
			"account":       a,
			"jid":           jid,
			"state":         state,
			"last_event_at": b.lastActivity(a),
		})
	}
	writeJSON(w, http.StatusOK, rows)
}

func (b *Bridge) authStatus(account string) (state, jid string, err error) {
	state = "logged_out"
	cli, err := b.cli(account)
	if err != nil {
		return state, "", err
	}
	out, err := cli.run(whatsapp.Read, "auth", "status")
	if err != nil {
		return state, "", err
	}
	data, err := whatsapp.Unwrap(out)
	if err != nil {
		return state, "", err
	}
	var st struct {
		Authenticated bool   `json:"authenticated"`
		LinkedJID     string `json:"linked_jid"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return state, "", err
	}
	if st.Authenticated {
		state = "linked"
	}
	return state, st.LinkedJID, nil
}

func (b *Bridge) handleChats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := atoiDefault(q.Get("limit"), 250, 500)
	rows := make([]json.RawMessage, 0, 64)
	for _, a := range b.requestAccounts(q.Get("account")) {
		cli, err := b.cli(a)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		args := []string{"chats", "list", "--limit", strconv.Itoa(limit)}
		if s := strings.ToLower(q.Get("archived")); s == "true" || s == "1" {
			args = append(args, "--archived")
		} else if s == "false" || s == "0" {
			args = append(args, "--no-archived")
		}
		if s := strings.ToLower(q.Get("unread")); s == "true" || s == "1" {
			args = append(args, "--unread")
		} else if s == "false" || s == "0" {
			args = append(args, "--no-unread")
		}
		out, err := cli.run(whatsapp.Read, args...)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		data, err := whatsapp.Unwrap(out)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		chatRows, err := whatsapp.DecodeList(data, "chats")
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		for _, row := range chatRows {
			got, err := prefixRow(row, a, "jid")
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
				return
			}
			rows = append(rows, got)
		}
	}
	writeJSON(w, http.StatusOK, rows)
}

func (b *Bridge) handleMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("chat") == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "chat is required"})
		return
	}
	account, chat, err := resolveID(q.Get("account"), q.Get("chat"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	limit := atoiDefault(q.Get("limit"), 80, 500)
	beforeID, beforeRaw, beforeTS, err := parseBefore(q.Get("before"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if beforeID != "" {
		_, bare, berr := resolveID(account, beforeID)
		if berr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": berr.Error()})
			return
		}
		beforeID = bare
	}
	cli, err := b.cli(account)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	args := []string{"messages", "list", "--chat", chat, "--limit", strconv.Itoa(limit)}
	if beforeRaw != "" {
		args = append(args, "--before", beforeRaw)
	}
	out, err := cli.run(whatsapp.Read, args...)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	data, err := whatsapp.Unwrap(out)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	msgs, err := whatsapp.DecodeList(data, "messages")
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	rows := make([]json.RawMessage, 0, len(msgs))
	for _, row := range msgs {
		var m struct {
			MsgID     string `json:"MsgID"`
			Timestamp string `json:"Timestamp"`
		}
		if err := json.Unmarshal(row, &m); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		if beforeID != "" && m.MsgID == beforeID {
			continue
		}
		if !beforeTS.IsZero() {
			if ts, err := time.Parse(time.RFC3339, m.Timestamp); err == nil && ts.After(beforeTS) {
				continue
			}
		}
		p, err := prefixRow(row, account, "MsgID", "ChatJID")
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		rows = append(rows, p)
	}
	writeJSON(w, http.StatusOK, rows)
}

func parseBefore(s string) (msgID, raw string, ts time.Time, err error) {
	if s == "" {
		return "", "", time.Time{}, nil
	}
	for i := strings.LastIndex(s, ":"); i >= 0; i = strings.LastIndex(s[:i], ":") {
		if t, perr := time.Parse(time.RFC3339, s[i+1:]); perr == nil {
			return s[:i], s[i+1:], t.UTC(), nil
		}
	}
	if t, perr := time.Parse(time.RFC3339, s); perr == nil {
		return "", s, t.UTC(), nil
	}
	return "", "", time.Time{}, fmt.Errorf("invalid before %q: want <msg_id>:<ts>", s)
}

func (b *Bridge) handleGroups(w http.ResponseWriter, r *http.Request) {
	rows := make([]json.RawMessage, 0, 32)
	for _, a := range b.requestAccounts(r.URL.Query().Get("account")) {
		cli, err := b.cli(a)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		out, err := cli.run(whatsapp.Read, "groups", "list", "--limit", "500")
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		data, err := whatsapp.Unwrap(out)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		got, err := prefixRows(data, a, "JID")
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		rows = append(rows, got...)
	}
	writeJSON(w, http.StatusOK, rows)
}

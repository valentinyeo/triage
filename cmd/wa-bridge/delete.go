package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

const deleteForEveryoneWindow = 60 * time.Hour

type deleteRequest struct {
	Account  string `json:"account"`
	Chat     string `json:"chat"`
	Msg      string `json:"msg"`
	ClientID string `json:"client_id"`
}

func (b *Bridge) handleDelete(w http.ResponseWriter, r *http.Request) {
	var req deleteRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	if req.Chat == "" || req.Msg == "" || req.ClientID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "chat, msg and client_id are required"})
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
	if reason := deleteRefusal(cli, chat, msg); reason != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": reason})
		return
	}
	res, stored, err := b.sends.do(sendKey(r, req.ClientID), func(started func()) (sendResult, error) {
		started()
		out, err := b.runDelete(cli, account, chat, []string{"messages", "delete", "--chat", chat, "--id", msg})
		if err != nil {
			return sendResult{}, err
		}
		result, err := parseSendEnvelope(out, req.ClientID)
		if err != nil {
			return sendResult{}, err
		}
		result.Status = "deleted"
		return result, nil
	})
	if err != nil {
		if wacliRefusal(err) {
			log.Printf("delete %s: %v", account, err)
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "message cannot be deleted for everyone"})
			return
		}
		b.answerSendError(w, r, err, req.ClientID, "messages delete", account, chat, kindDelete)
		return
	}
	if !stored {
		b.events.emit(account, chat, kindDelete, nowTS())
	}
	writeJSON(w, http.StatusOK, res)
}

func (b *Bridge) runDelete(cli wacli, account, chat string, args []string) ([]byte, error) {
	if b.pauser == nil {
		return runSend(cli, args)
	}
	out, err := cli.run(whatsapp.Send, args...)
	if !isLockErr(err) {
		return out, err
	}
	err = b.pauser.runImmediate(account, b.timeout, "", chat, func(paused wacli) error {
		var opErr error
		out, opErr = paused.run(whatsapp.Send, args...)
		return opErr
	})
	return out, err
}

func deleteRefusal(cli wacli, chat, msg string) string {
	row, err := messageRow(cli, chat, msg)
	if err != nil {
		return ""
	}
	switch {
	case row.Revoked || row.DeletedForMe:
		return "message is already deleted"
	case row.FromMe != nil && !*row.FromMe:
		return "message was not sent by me"
	}
	if sent, err := time.Parse(time.RFC3339, row.Timestamp); err == nil && !sent.IsZero() && time.Since(sent) > deleteForEveryoneWindow {
		return "message is too old to delete for everyone"
	}
	return ""
}

func wacliRefusal(err error) bool {
	text := err.Error()
	for _, phrase := range []string{"not sent by me", "already deleted", "was deleted for me"} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

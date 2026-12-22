package main

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

type archiveBatchResult struct {
	Chat   string `json:"chat"`
	OK     bool   `json:"ok"`
	Status string `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (b *Bridge) handleArchiveBatch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Account string `json:"account"`
		Chats   []struct {
			Chat string `json:"chat"`
		} `json:"chats"`
		Archived bool `json:"archived"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	if err != nil || len(body) > 1<<20 || json.Unmarshal(body, &req) != nil || len(req.Chats) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid archive batch"})
		return
	}
	cmd := "unarchive"
	if req.Archived {
		cmd = "archive"
	}
	results := make([]archiveBatchResult, 0, len(req.Chats))
	for _, item := range req.Chats {
		result := archiveBatchResult{Chat: item.Chat}
		account, chat, err := resolveID(req.Account, item.Chat)
		if err != nil || chat == "" {
			result.Error = "invalid chat account"
		} else if cli, err := b.cliFor(account, b.timeout, firstLockWait); err != nil {
			result.Error = "unknown account"
		} else {
			op := func(cli wacli) error {
				_, err := cli.run(whatsapp.Send, "chats", cmd, "--chat", chat)
				return err
			}
			status := b.runResolvedStoreOp(w, r, account, b.timeout, kindArchive, chat, op, cli)
			switch status {
			case http.StatusOK:
				result.OK = true
			case http.StatusAccepted:
				result.OK = true
				result.Status = "queued"
			default:
				result.Error = "wacli chats " + cmd + " failed"
			}
		}
		results = append(results, result)
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

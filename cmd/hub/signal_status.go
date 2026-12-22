package main

import (
	"context"
	"net/http"
	"time"
)

func (h *hub) serveSignalStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.signal == nil {
		writeJSON(w, http.StatusOK, map[string]string{"signal": "disabled"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	account, err := h.signal.linkedAccount(ctx)
	switch {
	case err != nil:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"signal": "unreachable"})
	case account == "":
		writeJSON(w, http.StatusOK, map[string]string{"signal": "unlinked"})
	default:
		writeJSON(w, http.StatusOK, map[string]string{"signal": "linked"})
	}
}

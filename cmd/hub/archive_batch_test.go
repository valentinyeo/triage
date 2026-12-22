package main

import (
	"io"
	"net/http"
	"testing"
)

func TestArchiveBatchForwardedOnce(t *testing.T) {
	h := newHub(testKey)
	body := `{"account":"","chats":[{"chat":"personal:first@g.us"},{"chat":"business:last@g.us"}],"archived":true}`
	reply := `{"results":[{"chat":"personal:first@g.us","ok":false,"error":"archive failed"},{"chat":"business:last@g.us","ok":true}]}`
	calls := 0
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/archive-batch" || string(raw) != body {
			t.Errorf("batch forwarding: %s %s %s", r.Method, r.URL.Path, raw)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
	})
	w := request(h, "POST", "archive-batch", body)
	if w.Code != http.StatusOK || w.Body.String() != reply || calls != 1 {
		t.Fatalf("batch response = %d %s, upstream calls = %d", w.Code, w.Body.String(), calls)
	}
}

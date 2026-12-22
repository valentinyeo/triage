package wacall_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

type seen struct {
	path, auth string
	body       map[string]any
}

func call(t *testing.T, code int, args ...string) (seen, error) {
	t.Helper()
	var got seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/accounts" {
			w.Write([]byte(`[{"account":"business","jid":"111@s.whatsapp.net"},{"account":"personal","jid":"222@s.whatsapp.net"}]`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		got.path, got.auth = r.URL.Path, r.Header.Get("Authorization")
		json.Unmarshal(b, &got.body)
		w.WriteHeader(code)
		w.Write([]byte(`{"status":"queued"}`))
	}))
	defer srv.Close()
	home := t.TempDir()
	keyDir := filepath.Join(home, ".config", "wa-bridge")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "pc-forwarder.key"), []byte("test-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{"wa-call"}, args...)...)
	cmd.Env = append(os.Environ(), "HOME="+home, "WA_BRIDGE_URL="+srv.URL)
	err := cmd.Run()
	return got, err
}

func TestMarkReadSucceedsOnlyOn200(t *testing.T) {
	got, err := call(t, http.StatusOK, "mark-read", "123@s.whatsapp.net")
	if err != nil {
		t.Fatalf("mark-read answered 200 must succeed: %v", err)
	}
	if got.path != "/v1/mark-read" || got.auth != "Bearer test-key" || got.body["account"] != "personal" || got.body["chat"] != "123@s.whatsapp.net" {
		t.Fatalf("unexpected request %+v", got)
	}
	for _, code := range []int{http.StatusAccepted, http.StatusNoContent, http.StatusServiceUnavailable, http.StatusInternalServerError} {
		if _, err := call(t, code, "mark-read", "123@s.whatsapp.net"); err == nil {
			t.Errorf("mark-read answered %d reported success; only 200 means the chat is read", code)
		}
	}
}

func TestArchiveSendsFlag(t *testing.T) {
	got, err := call(t, http.StatusOK, "archive", "123@s.whatsapp.net", "true")
	if err != nil {
		t.Fatalf("archive answered 200 must succeed: %v", err)
	}
	if got.path != "/v1/archive" || got.body["archived"] != true || got.body["chat"] != "123@s.whatsapp.net" {
		t.Fatalf("unexpected request %+v", got)
	}
	if _, err := call(t, http.StatusBadGateway, "archive", "123@s.whatsapp.net", "true"); err == nil {
		t.Error("archive answered 502 reported success")
	}
}

func TestRemindSendsFromBusinessToPersonal(t *testing.T) {
	got, err := call(t, http.StatusOK, "remind", "evt-15", "Meeting in 15 min")
	if err != nil {
		t.Fatalf("remind answered 200 must succeed: %v", err)
	}
	if got.path != "/v1/send" || got.body["account"] != "business" || got.body["chat"] != "222@s.whatsapp.net" || got.body["text"] != "Meeting in 15 min" || got.body["client_id"] != "remind-evt-15" {
		t.Fatalf("unexpected request %+v", got)
	}
	if _, err := call(t, http.StatusBadGateway, "remind", "evt-15", "x"); err == nil {
		t.Error("remind answered 502 reported success")
	}
}

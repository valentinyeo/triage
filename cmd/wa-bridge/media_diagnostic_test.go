package main

import (
	"bytes"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

func TestMediaDiagnosticOnlyLogsAllowlistedClasses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout bool
		locked  bool
		raw     string
		want    string
	}{
		{"timeout", true, false, `private-canary`, "class=timeout status=0"},
		{"lock", false, true, `private-canary`, "class=lock status=0"},
		{"expired", false, false, `{"success":false,"error":"download failed with status code 410"}`, "class=provider-unavailable status=410"},
		{"forbidden", false, false, `{"success":false,"error":"download failed with status code 403"}`, "class=provider-unavailable status=403"},
		{"not-found", false, false, `{"success":false,"error":"download failed with status code 404"}`, "class=provider-unavailable status=404"},
		{"missing", false, false, `{"success":false,"error":"no url present"}`, "class=missing-metadata status=0"},
		{"canary", false, false, `{"success":false,"error":"private-canary download failed with status code 410"}`, "class=unknown status=0"},
		{"success", false, false, `{"success":true,"error":"download failed with status code 410"}`, "class=unknown status=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			old := log.Writer()
			log.SetOutput(&buf)
			defer log.SetOutput(old)
			mediaDiagnostic(tc.timeout, tc.locked, []byte(tc.raw))
			got := buf.String()
			if !strings.Contains(got, tc.want) || strings.Contains(got, "private-canary") {
				t.Fatal("unexpected diagnostic")
			}
		})
	}
}

func TestMediaDiagnosticOnRunnerFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"provider", `{"success":false,"error":"download failed with status code 410","extra":"private-canary"}`, "class=provider-unavailable status=410"},
		{"unknown", `{"success":false,"error":"private-canary"}`, "class=unknown status=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "wacli")
			script := "#!/bin/sh\nprintf '%s\\n' '" + tc.body + "' >&2\nexit 1\n"
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal("could not create fixture")
			}
			var buf bytes.Buffer
			old := log.Writer()
			log.SetOutput(&buf)
			defer log.SetOutput(old)
			cli := cliRunner{bin: bin, store: t.TempDir(), timeout: 5 * time.Second, lockWait: whatsapp.NoLockWait}
			if _, err := cli.run(whatsapp.Send, "media", "download", "--chat", "fixture-chat", "--id", "fixture-id"); err == nil {
				t.Fatal("expected runner failure")
			}
			got := buf.String()
			if !strings.Contains(got, tc.want) || strings.Contains(got, "private-canary") {
				t.Fatal("unexpected runner diagnostic")
			}
		})
	}
}

func TestMediaDiagnosticOnSuccessfulRunnerErrorEnvelope(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	b, fakes, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
		if mode == whatsapp.Read && len(args) >= 2 && args[0] == "messages" && args[1] == "show" {
			return envOK(`{"MsgID":"fixture-id","ChatJID":"fixture-chat"}`), nil
		}
		if mode == whatsapp.Send && len(args) >= 2 && args[0] == "media" && args[1] == "download" {
			return `{"success":false,"error":"download failed with status code 410","extra":"private-canary"}`, nil
		}
		return envOK(`null`), nil
	})
	status, _ := getJSON(t, srv, sendToken, "/v1/media/business/fixture-chat/fixture-id")
	if status != http.StatusAccepted {
		t.Fatal("expected pending response")
	}
	key := "business\x00fixture-chat\x00fixture-id"
	if !waitFor(t, func() bool {
		b.media.mu.Lock()
		defer b.media.mu.Unlock()
		return !b.media.inflight[key] && fakes["business"].countCalls("download") == 1
	}) {
		t.Fatal("download did not finish")
	}
	got := buf.String()
	if !strings.Contains(got, "class=provider-unavailable status=410") || strings.Contains(got, "private-canary") {
		t.Fatal("unexpected envelope diagnostic")
	}
	status, _ = getJSON(t, srv, sendToken, "/v1/media/business/fixture-chat/fixture-id")
	if status != http.StatusGone {
		t.Fatal("expected existing failure response")
	}
}

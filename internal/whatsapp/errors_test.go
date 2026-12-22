package whatsapp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSubPath(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, ""},
		{[]string{"send", "text", "--message", "CANARYTEXT-9f3"}, "send text"},
		{[]string{"messages", "search", "CANARYTEXT-9f3", "--limit", "3"}, "messages search"},
		{[]string{"users", "messages", "get", "--params", "CANARYTEXT-9f3"}, "users messages get"},
		{[]string{"+triage", "--query", "CANARYTEXT-9f3"}, "+triage"},
	} {
		if got := SubPath(tc.args); got != tc.want {
			t.Errorf("SubPath = %q, want %q", got, tc.want)
		}
	}
}

func TestRedactStderr(t *testing.T) {
	args := []string{"send", "text", "--message", "CANARYTEXT-9f3", "--to", "61400000000@s.whatsapp.net"}
	got := RedactStderr("failed: CANARYTEXT-9f3 to 61400000000@s.whatsapp.net\nSECOND-LINE", args)
	if got != "failed: [redacted] to [redacted]" {
		t.Fatalf("redaction = %q", got)
	}
	if got := RedactStderr(strings.Repeat("界", 205), args); len([]rune(got)) != 200 {
		t.Fatalf("truncated length = %d", len([]rune(got)))
	}
	if got := RedactStderr("CANARYTEXT-9f3", []string{"messages", "search", "CANARYTEXT-9f3"}); got != "[redacted]" {
		t.Fatalf("positional redaction = %q", got)
	}
	if got := RedactStderr("CANARYTEXT-9f3", []string{"send", "text", "--message=CANARYTEXT-9f3"}); got != "[redacted]" {
		t.Fatalf("inline flag redaction = %q", got)
	}
	if got := RedactStderr("CANARYTEXT-9f3", []string{"send", "text", "--first", "CANARY", "--second", "CANARYTEXT-9f3"}); got != "[redacted]" {
		t.Fatalf("overlapping argument redaction = %q", got)
	}
	if got := RedactStderr("failed: CANARYTEXT-9f3\nsecond part\nSECOND-LINE", []string{"send", "text", "--message", "CANARYTEXT-9f3\nsecond part"}); got != "failed: [redacted]" {
		t.Fatalf("multiline argument redaction = %q", got)
	}
}

func TestClientRunRedactsErrors(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "wacli")
	script := "#!/bin/sh\nprintf '%s\\n' 'failed: CANARYTEXT-9f3 to 61400000000@s.whatsapp.net' 'SECOND-LINE' >&2\nexit 7\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	client := &Client{Bin: bin, Account: "personal", Timeout: 5 * time.Second}
	for _, args := range [][]string{
		{"send", "text", "--message", "CANARYTEXT-9f3", "--to", "61400000000@s.whatsapp.net"},
		{"messages", "search", "CANARYTEXT-9f3", "--chat", "61400000000@s.whatsapp.net"},
	} {
		_, err := client.run(Send, args...)
		if err == nil {
			t.Fatal("expected error")
		}
		message := err.Error()
		for _, canary := range []string{"CANARYTEXT-9f3", "61400000000", "SECOND-LINE"} {
			if strings.Contains(message, canary) {
				t.Errorf("error leaks %q: %s", canary, message)
			}
		}
		if !strings.Contains(message, strings.Join(args[:2], " ")) || !strings.Contains(message, "exit status 7") || !strings.Contains(message, "[redacted]") {
			t.Errorf("missing safe diagnostic: %s", message)
		}
	}
}

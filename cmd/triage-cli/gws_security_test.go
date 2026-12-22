package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunGwsRedactsErrors(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' 'failed: CANARYTEXT-9f3 to 61400000000@s.whatsapp.net' 'SECOND-LINE' >&2\nexit 7\n"
	if err := os.WriteFile(filepath.Join(dir, "gws"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, args := range [][]string{
		{"users", "messages", "send", "--message", "CANARYTEXT-9f3", "--to", "61400000000@s.whatsapp.net"},
		{"+triage", "--message", "CANARYTEXT-9f3", "--to", "61400000000@s.whatsapp.net"},
	} {
		_, err := runGws(context.Background(), "", args...)
		if err == nil {
			t.Fatal("expected error")
		}
		message := err.Error()
		for _, canary := range []string{"CANARYTEXT-9f3", "61400000000", "SECOND-LINE"} {
			if strings.Contains(message, canary) {
				t.Errorf("error leaks %q: %s", canary, message)
			}
		}
		if !strings.Contains(message, "gws gmail "+args[0]) || !strings.Contains(message, "exit status 7") || !strings.Contains(message, "[redacted]") {
			t.Errorf("missing safe diagnostic: %s", message)
		}
		if args[0] == "users" && !strings.Contains(message, "users messages send") {
			t.Errorf("missing subcommand path: %s", message)
		}
	}
}

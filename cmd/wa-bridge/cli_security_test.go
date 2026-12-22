package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

func TestRunnerRedactsStderrAndDetectsRawLock(t *testing.T) {
	args := []string{"send", "text", "--message", "CANARYTEXT-9f3", "--to", "61400000000@s.whatsapp.net"}
	for _, locked := range []bool{false, true} {
		bin := filepath.Join(t.TempDir(), "wacli")
		stderr := "failed: CANARYTEXT-9f3 to 61400000000@s.whatsapp.net\nSECOND-LINE"
		if locked {
			stderr += "\nstore locked"
		}
		script := "#!/bin/sh\nprintf '%s' '" + stderr + "' >&2\nexit 7\n"
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		cli := cliRunner{bin: bin, store: t.TempDir(), timeout: 5 * time.Second, lockWait: whatsapp.NoLockWait}
		_, err := cli.run(whatsapp.Send, args...)
		if err == nil {
			t.Fatal("expected error")
		}
		message := err.Error()
		for _, canary := range []string{"CANARYTEXT-9f3", "61400000000", "SECOND-LINE"} {
			if strings.Contains(message, canary) {
				t.Errorf("error leaks %q: %s", canary, message)
			}
		}
		if !strings.Contains(message, "send text") || isLockErr(err) != locked {
			t.Errorf("path or lock detection lost: %s", message)
		}
		if !locked && (!strings.Contains(message, "exit status 7") || !strings.Contains(message, "[redacted]")) {
			t.Errorf("safe diagnostic lost: %s", message)
		}
	}
}

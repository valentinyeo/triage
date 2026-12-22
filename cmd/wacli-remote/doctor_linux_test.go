package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func doctor477(t *testing.T, args []string, state string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	fake := `import json, os, sys
name = os.path.basename(sys.argv[0])
state = os.environ.get("DOCTOR_STATE", "connected")
if name == "ssh":
    os.execvp("sh", ["sh", "-c", sys.argv[-1]])
elif name == "systemctl":
    if state == "service_error": sys.exit(1)
    print("ActiveState=" + ("inactive" if state == "inactive" else "active"))
    print("MainPID=123")
    print("InvocationID=current-run")
elif name == "journalctl":
    assert "_SYSTEMD_INVOCATION_ID=current-run" in sys.argv
    if state == "journal_error": sys.exit(1)
    if state != "no_event": print(json.dumps({"event": state if state in ["disconnected", "reconnecting", "logged_out"] else "connected", "ts": 1792634411306}))
elif name == "wacli":
    report = {"lock_held": True, "lock_owner_pid": 999 if state == "other_owner" else 123, "authenticated": state != "logged_out", "session_revoked": state == "logged_out", "connected": False, "connection_state": "locked_by_other_process"}
    if "messages" in sys.argv:
        assert "--read-only" in sys.argv
        if state == "messages_error": sys.exit(1)
        report = {"messages": [{"Timestamp": "2026-10-22T00:25:47Z"}]}
    elif "--json" not in sys.argv:
        print("CONNECTED false\nCONNECTION_STATE locked_by_other_process")
        sys.exit(0)
    assert "--read-only" in sys.argv and "--connect" not in sys.argv
    print(json.dumps({"success": True, "data": report, "error": None}))
`
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ssh", "wacli", "systemctl", "journalctl"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!"+python+"\n"+fake), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", "-c", remoteCommand(args))
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "DOCTOR_STATE="+state)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestDoctor477RemoteLiveSync(t *testing.T) {
	out, err := doctor477(t, []string{"doctor"}, "connected")
	if err != nil {
		t.Fatalf("doctor: %v: %s", err, out)
	}
	for _, want := range []string{"REMOTE_CLIENT  true (triage VM; no local WhatsApp session)", "SYNC_SERVICE  wacli-sync@wacli.service (active)", "CONNECTED  true", "CONNECTION_STATE  connected", "NEWEST_MESSAGE  2026-10-22T00:25:47Z", "LOCKED  true (expected: VM live sync owns the store lock)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in doctor output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "locked_by_other_process") || strings.Contains(out, "stop the running") {
		t.Fatalf("misleading local diagnostic: %s", out)
	}
	t.Log(strings.TrimSpace(out))
}

func TestDoctor477JSONHealth(t *testing.T) {
	for _, state := range []string{"connected", "inactive", "disconnected", "reconnecting", "logged_out", "no_event", "journal_error", "service_error", "messages_error", "other_owner"} {
		t.Run(state, func(t *testing.T) {
			out, err := doctor477(t, []string{"--json", "doctor", "--connect"}, state)
			var envelope struct {
				Success bool `json:"success"`
				Data    struct {
					RemoteClient    bool   `json:"remote_client"`
					Connected       *bool  `json:"connected"`
					ConnectionState string `json:"connection_state"`
					LockExpected    bool   `json:"lock_expected"`
				} `json:"data"`
			}
			if json.Unmarshal([]byte(out), &envelope) != nil || !envelope.Data.RemoteClient {
				t.Fatalf("not a remote doctor envelope: %s", out)
			}
			unknown := state == "no_event" || state == "journal_error" || state == "service_error"
			if unknown {
				if envelope.Data.Connected != nil || envelope.Data.ConnectionState != "unknown" || err == nil || envelope.Success {
					t.Fatalf("unknown health presented as known: %s (%v)", out, err)
				}
			} else if envelope.Data.Connected == nil || *envelope.Data.Connected != (state == "connected" || state == "messages_error" || state == "other_owner") {
				t.Fatalf("incorrect connection: %s", out)
			}
			if envelope.Data.LockExpected != (state != "other_owner" && state != "inactive" && state != "service_error") {
				t.Fatalf("incorrect lock attribution: %s", out)
			}
			if state == "messages_error" && (err == nil || envelope.Success) {
				t.Fatalf("missing messages query failure: %s", out)
			}
		})
	}
}

func TestDoctor477OtherCommandsPassThrough(t *testing.T) {
	for _, args := range [][]string{{"messages", "search", "doctor"}, {"send", "text", "--message", "doctor"}, {"--json", "chats", "list"}, {"doctor", "--help"}, {"--help"}, {"--store", "doctor", "chats", "list"}} {
		want := "wacli --store .local/state/wacli"
		for _, a := range args {
			want += " " + q(a)
		}
		if got := remoteCommand(args); got != want {
			t.Fatalf("%v changed: %q, want %q", args, got, want)
		}
	}
}

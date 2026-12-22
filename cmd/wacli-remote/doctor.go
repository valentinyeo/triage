package main

import "strings"

func q(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func remoteCommand(args []string) string {
	if doctorCommand(args) {
		mode := "text"
		for _, a := range args {
			if a == "--json" || a == "--json=true" {
				mode = "json"
			}
		}
		return "ssh -o BatchMode=yes -o ConnectTimeout=10 triage " + q("python3 -c "+q(doctorScript)+" "+mode)
	}
	remote := "wacli --store .local/state/wacli"
	for _, a := range args {
		remote += " " + q(a)
	}
	return remote
}

func doctorCommand(args []string) bool {
	command := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--help" || a == "-h" {
			return false
		}
		switch a {
		case "--store", "--account", "--timeout", "--lock-wait":
			i++
			continue
		}
		if !strings.HasPrefix(a, "-") {
			if command != "" {
				return false
			}
			command = a
		}
	}
	return command == "doctor"
}

const doctorScript = `import json, subprocess, sys

unit = "wacli-sync@wacli.service"
errors = []

def run(args, source):
    try:
        result = subprocess.run(args, capture_output=True, text=True, timeout=15, check=True)
        return result.stdout
    except (OSError, subprocess.SubprocessError):
        errors.append(source + " unavailable")
        return ""

def wacli(args, source):
    raw = run(["wacli", "--store", ".local/state/wacli", "--read-only", "--json"] + args, source)
    try:
        envelope = json.loads(raw)
        if envelope.get("success") is not True or not isinstance(envelope.get("data"), dict):
            raise ValueError()
        return envelope["data"]
    except (ValueError, TypeError, AttributeError):
        errors.append(source + " invalid response")
        return {}

service = dict(line.split("=", 1) for line in run(["systemctl", "--user", "show", unit, "--property=ActiveState", "--property=MainPID", "--property=InvocationID"], "sync service").splitlines() if "=" in line)
active = service.get("ActiveState")
doctor = wacli(["doctor"], "store doctor")
messages = wacli(["messages", "list", "--limit", "1"], "newest message")
newest = None
try:
    rows = messages["messages"]
    newest = rows[0]["Timestamp"] if rows else None
except (KeyError, IndexError, TypeError):
    errors.append("newest message invalid response")

state = "unknown"
source = "current sync service invocation journal"
connected = None
if doctor.get("session_revoked"):
    state, connected = "logged_out", False
    source = "store session_revoked"
elif active and active != "active":
    state, connected = "disconnected", False
    source = "sync service ActiveState"
elif active == "active" and service.get("InvocationID"):
    raw = run(["journalctl", "--user", "-u", unit, "_SYSTEMD_INVOCATION_ID=" + service["InvocationID"], "--no-pager", "-o", "cat", "-n", "1", "--grep", r'"event"\s*:\s*"(connected|disconnected|reconnecting|logged_out)"'], "sync connection")
    try:
        event = json.loads(raw)["event"]
        if event in ("connected", "disconnected", "reconnecting", "logged_out"):
            state, connected = event, event == "connected"
    except (ValueError, KeyError, TypeError):
        pass
if state == "unknown":
    errors.append("sync connection unknown; no current service connection event")

locked = doctor.get("lock_held")
expected = bool(locked and active == "active" and str(doctor.get("lock_owner_pid", 0)) == service.get("MainPID") and service.get("MainPID") != "0")
report = {"remote_client": True, "remote_host": "triage", "sync_service": unit, "service_active": active == "active" if active else None, "service_state": active or "unknown", "connected": connected, "connection_state": state, "connection_source": source, "newest_message_at": newest, "lock_held": locked, "lock_expected": expected}
if sys.argv[1] == "json":
    print(json.dumps({"success": not errors, "data": report, "error": "; ".join(errors) if errors else None}))
else:
    value = lambda v: "unknown" if v is None else str(v).lower()
    print("REMOTE_CLIENT  true (triage VM; no local WhatsApp session)")
    print("SYNC_SERVICE  " + unit + " (" + report["service_state"] + ")")
    print("CONNECTED  " + value(connected))
    print("CONNECTION_STATE  " + state + " (" + source + ")")
    print("NEWEST_MESSAGE  " + (newest or "unknown"))
    print("LOCKED  " + value(locked) + (" (expected: VM live sync owns the store lock)" if expected else " (not attributed to the VM live sync)"))
    if errors:
        print("ERROR  " + "; ".join(errors))
sys.exit(1 if errors else 0)
`

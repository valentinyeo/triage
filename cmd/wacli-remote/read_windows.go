package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

const (
	account       = "personal"
	vmMediaMarker = "/.local/state/wacli/media/"
)

var (
	bridge   = defaultBridgeURL()
	home     = os.Getenv("USERPROFILE")
	wacliDir = filepath.Join(home, ".wacli")
	mirror   = filepath.Join(wacliDir, "remote-media")
	client   = &http.Client{Timeout: 30 * time.Second}
	safeRel  = regexp.MustCompile(`^[A-Za-z0-9_.@-]+(/[A-Za-z0-9_.@-]+)*$`)
)

func defaultBridgeURL() string {
	if u := strings.TrimRight(os.Getenv("WA_BRIDGE_URL"), "/"); u != "" {
		return u
	}
	return "https://wa-bridge.example.com"
}

func flag(args []string, name string) string {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func has(args []string, word string) bool {
	for _, a := range args {
		if a == word {
			return true
		}
	}
	return false
}

func emit(data any) int {
	b, _ := json.Marshal(map[string]any{"success": true, "data": data, "error": nil})
	os.Stdout.Write(append(b, '\n'))
	return 0
}

func bridgeKey() string {
	b, _ := os.ReadFile(filepath.Join(wacliDir, "bridge-read.key"))
	return strings.TrimSpace(string(b))
}

func bridgeGet(path string, params url.Values) []byte {
	key := bridgeKey()
	if key == "" {
		return nil
	}
	params.Set("account", account)
	req, _ := http.NewRequest("GET", bridge+path+"?"+params.Encode(), nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 {
		return nil
	}
	return bytes.ReplaceAll(body, []byte(`"`+account+`:`), []byte(`"`))
}

func localPath(vmPath, chat, id string) string {
	if _, rel, ok := strings.Cut(vmPath, vmMediaMarker); ok && safeRel.MatchString(rel) {
		p := filepath.Join(mirror, filepath.FromSlash(rel))
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	m, _ := filepath.Glob(filepath.Join(mirror, "by-id", strings.NewReplacer(":", "_", "@", "_").Replace(chat), id+".*"))
	if len(m) > 0 {
		return m[0]
	}
	return ""
}

func fixPaths(rows []map[string]any) {
	for _, row := range rows {
		if t, _ := row["MediaType"].(string); t == "" {
			continue
		}
		vm, _ := row["LocalPath"].(string)
		chat, _ := row["ChatJID"].(string)
		id, _ := row["MsgID"].(string)
		row["LocalPath"] = localPath(vm, chat, id)
	}
}

func fastRead(args []string) (int, bool) {
	known := map[string]bool{"--json": true, "--read-only": true, "--archived": true, "--no-archived": true, "--unread": true}
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--chat" || a == "--limit":
			i++
		case known[a] || a == "chats" || a == "messages" || a == "groups" || a == "status" || a == "list":
		default:
			return 0, false
		}
	}
	p := url.Values{}
	if l := flag(args, "--limit"); l != "" {
		p.Set("limit", l)
	}
	switch {
	case has(args, "chats") && has(args, "list"):
		if has(args, "--archived") {
			p.Set("archived", "true")
		} else if has(args, "--no-archived") {
			p.Set("archived", "false")
		}
		if has(args, "--unread") {
			p.Set("unread", "true")
		}
		if b := bridgeGet("/v1/chats", p); b != nil {
			return emit(json.RawMessage(b)), true
		}
	case has(args, "messages") && has(args, "list") && flag(args, "--chat") != "":
		p.Set("chat", flag(args, "--chat"))
		if b := bridgeGet("/v1/messages", p); b != nil {
			if _, err := whatsapp.DecodeList(b, "messages"); err != nil {
				return 0, false
			}
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.UseNumber()
			var rows []map[string]any
			if dec.Decode(&rows) == nil {
				fixPaths(rows)
				return emit(map[string]any{"fts": true, "messages": rows}), true
			}
		}
	case has(args, "status") && has(args, "list"):
		if b := bridgeGet("/v1/statuses", p); b != nil {
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.UseNumber()
			var rows []map[string]any
			if dec.Decode(&rows) != nil || rows == nil {
				return 0, false
			}
			for _, row := range rows {
				id, ok := row["msg_id"].(string)
				if !ok || id == "" {
					return 0, false
				}
				row["local_path"] = localPath("", "status@broadcast", id)
			}
			return emit(map[string]any{"statuses": rows}), true
		}
	case has(args, "groups") && has(args, "list"):
		if b := bridgeGet("/v1/groups", url.Values{}); b != nil {
			return emit(json.RawMessage(b)), true
		}
	}
	return 0, false
}

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

func TestArchiveBatchIndependentResults(t *testing.T) {
	for _, archived := range []bool{true, false} {
		t.Run(map[bool]string{true: "archive", false: "unarchive"}[archived], func(t *testing.T) {
			var calls []string
			b, _, srv, _ := testBridge(t, func(mode whatsapp.Mode, args []string) (string, error) {
				if mode == whatsapp.Send {
					if len(args) != 4 || args[0] != "chats" || args[1] != map[bool]string{true: "archive", false: "unarchive"}[archived] || args[2] != "--chat" {
						t.Errorf("unexpected arguments: %v", args)
					}
					calls = append(calls, args[3])
					if args[3] == "rejected@g.us" {
						return "", errors.New("fixture operation failed")
					}
				}
				return envOK(`{"ok":true}`), nil
			})
			body := map[string]any{"account": "", "chats": []map[string]string{{"chat": "personal:first@g.us"}, {"chat": "personal:rejected@g.us"}, {"chat": "missing:unknown@g.us"}, {"chat": ""}, {"chat": "business:last@g.us"}}, "archived": archived}
			status, raw := postJSON(t, srv, sendToken, "/v1/archive-batch", string(mustJSONBytes(t, body)))
			if status != http.StatusOK {
				t.Fatalf("batch status = %d, want 200: %s", status, raw)
			}
			var reply struct {
				Results []struct {
					Chat  string `json:"chat"`
					OK    bool   `json:"ok"`
					Error string `json:"error"`
				} `json:"results"`
			}
			if json.Unmarshal(raw, &reply) != nil || len(reply.Results) != 5 {
				t.Fatalf("invalid batch results: %s", raw)
			}
			for i, result := range reply.Results {
				wantOK := i == 0 || i == 4
				if result.Chat != body["chats"].([]map[string]string)[i]["chat"] || result.OK != wantOK || (result.Error != "") == wantOK {
					t.Errorf("result %d = %+v", i, result)
				}
			}
			if !reflect.DeepEqual(calls, []string{"first@g.us", "rejected@g.us", "last@g.us"}) || countEvents(b, kindArchive) != 2 {
				t.Fatalf("calls = %v, events = %d", calls, countEvents(b, kindArchive))
			}
		})
	}
}

func TestArchiveBatchValidationAndScope(t *testing.T) {
	_, _, srv, _ := testBridge(t, nil)
	for _, body := range []string{`{`, `{}`, `{"chats":[]}`, `{"chats":[{"chat":"personal:a@g.us"}],"archived":"yes"}`} {
		status, raw := postJSON(t, srv, sendToken, "/v1/archive-batch", body)
		if status != http.StatusBadRequest {
			t.Errorf("invalid batch status = %d, want 400: %s", status, raw)
		}
	}
	status, _ := postJSON(t, srv, readToken, "/v1/archive-batch", `{"account":"personal","chats":[{"chat":"a@g.us"}],"archived":true}`)
	if status != http.StatusForbidden {
		t.Fatalf("read scope batch status = %d, want 403", status)
	}
}

package main

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestSlackDeleteRemovesOnlyYourOwnMessage(t *testing.T) {
	h, f := newFixtureHub(t)
	w := request(h, http.MethodPost, "delete", `{"chat":"slack:TTESTA:C1","msg":"1700000002.000002","client_id":"delete-own"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("own delete status %d: %s", w.Code, w.Body.String())
	}
	var res sendReply
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("own delete body %s", w.Body.String())
	}
	if res.Status != "deleted" || res.MsgID != "1700000002.000002" || res.ClientID != "delete-own" {
		t.Errorf("own delete reply = %+v", res)
	}
	if f.calls["chat.delete"] != 1 {
		t.Fatalf("chat.delete calls = %d", f.calls["chat.delete"])
	}
	form := f.forms["chat.delete"][0]
	if form.Get("channel") != "C1" || form.Get("ts") != "1700000002.000002" {
		t.Errorf("chat.delete form = %v", form)
	}

	w = request(h, http.MethodPost, "delete", `{"chat":"slack:TTESTA:C1","msg":"1700000001.000001","client_id":"delete-foreign"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("foreign delete status %d: %s", w.Code, w.Body.String())
	}
	if f.calls["chat.delete"] != 1 {
		t.Errorf("foreign message reached chat.delete %d times", f.calls["chat.delete"])
	}

	w = request(h, http.MethodPost, "delete", `{"chat":"slack:TTESTA:C1","msg":"1799999999.000001","client_id":"delete-missing"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("missing delete status %d: %s", w.Code, w.Body.String())
	}

	w = request(h, http.MethodPost, "delete", `{"chat":"slack:TTESTA:C1","msg":"1700000001.500001","client_id":"delete-reply"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("thread reply delete status %d: %s", w.Code, w.Body.String())
	}

	w = request(h, http.MethodPost, "delete", `{"chat":"slack:TTESTA:C1","msg":"1700000002.000002","client_id":"delete-own"}`)
	if w.Code != http.StatusOK || f.calls["chat.delete"] != 3 {
		t.Fatalf("retried delete status %d after %d chat.delete calls", w.Code, f.calls["chat.delete"])
	}
}

func TestSlackDeleteAnswersRefusalAndUpstreamFailure(t *testing.T) {
	h, f := newFixtureHub(t)
	f.deleteError = "cant_delete_message"
	w := request(h, http.MethodPost, "delete", `{"chat":"slack:TTESTA:C1","msg":"1700000002.000002","client_id":"delete-denied"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("refused delete status %d: %s", w.Code, w.Body.String())
	}
	w = request(h, http.MethodPost, "delete", `{"chat":"slack:TTESTA:C1","msg":"1700000002.000002","client_id":"delete-denied"}`)
	if w.Code != http.StatusForbidden || f.calls["chat.delete"] != 2 {
		t.Fatalf("refused delete was not retried: status %d after %d calls", w.Code, f.calls["chat.delete"])
	}

	f.deleteError = "internal_error"
	w = request(h, http.MethodPost, "delete", `{"chat":"slack:TTESTA:C1","msg":"1700000002.000002","client_id":"delete-broken"}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("upstream delete status %d: %s", w.Code, w.Body.String())
	}
}

func TestSlackDeleteNeedsAMessageAndClientID(t *testing.T) {
	h, _ := newFixtureHub(t)
	for _, body := range []string{
		`{"chat":"slack:TTESTA:C1","client_id":"no-msg"}`,
		`{"chat":"slack:TTESTA:C1","msg":"1700000002.000002"}`,
		`{"chat":"slack:TTESTA:C1","msg":"not-a-timestamp","client_id":"bad-ts"}`,
	} {
		w := request(h, http.MethodPost, "delete", body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("body %s: status %d", body, w.Code)
		}
	}
}

func TestSlackDeleteNeedsTheSlackChat(t *testing.T) {
	h, f := newFixtureHub(t)
	w := request(h, http.MethodPost, "delete", `{"chat":"whatsapp:fixture:chat","msg":"1700000002.000002","client_id":"delete-wa"}`)
	if w.Code == http.StatusOK || f.calls["chat.delete"] != 0 {
		t.Fatalf("whatsapp chat delete status %d with %d chat.delete calls", w.Code, f.calls["chat.delete"])
	}
}

func TestWhatsAppDeleteReachesTheBridge(t *testing.T) {
	h, f := newFixtureHub(t)
	type deleteBody struct {
		Account  string `json:"account"`
		Chat     string `json:"chat"`
		Msg      string `json:"msg"`
		ClientID string `json:"client_id"`
	}
	var path string
	var got deleteBody
	attachWA(t, h, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		json.NewDecoder(r.Body).Decode(&got)
		writeJSON(w, 200, map[string]any{"client_id": got.ClientID, "msg_id": got.Msg, "status": "deleted"})
	})
	w := request(h, http.MethodPost, "delete", `{"chat":"business:chatA@s.whatsapp.net","msg":"M1","client_id":"wa-delete"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if path != "/v1/delete" {
		t.Errorf("bridge path = %q", path)
	}
	if got.Account != "business" || got.Chat != "chatA@s.whatsapp.net" || got.Msg != "M1" || got.ClientID != "wa-delete" {
		t.Errorf("bridge body = %+v", got)
	}
	if f.calls["chat.delete"] != 0 {
		t.Errorf("whatsapp delete reached Slack %d times", f.calls["chat.delete"])
	}
}

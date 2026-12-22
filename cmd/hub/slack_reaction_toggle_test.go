package main

import "testing"

func TestSlackMessageRowsReactionFromMe(t *testing.T) {
	h, f := newFixtureHub(t)
	f.mu.Lock()
	f.historyBody = `{"ok":true,"messages":[{"ts":"1700000001.000001","user":"U1","text":"fixture parent","reactions":[{"name":"pray","users":["SELF","U1"],"count":2},{"name":"eyes","users":["U1"],"count":1}]}]}`
	f.mu.Unlock()
	rows := decodeRows(t, request(h, "GET", "messages?chat="+slackChat, ""))
	if len(rows) == 0 {
		t.Fatal("no rows")
	}
	reactions, ok := rows[0]["reactions"].([]any)
	if !ok || len(reactions) != 2 {
		t.Fatalf("reactions shape: %v", rows[0]["reactions"])
	}
	first, _ := reactions[0].(map[string]any)
	second, _ := reactions[1].(map[string]any)
	if first["from_me"] != true {
		t.Fatalf("first reaction from_me: %v", first["from_me"])
	}
	if second["from_me"] != false {
		t.Fatalf("second reaction from_me: %v", second["from_me"])
	}
}

func TestSlackReactExplicitRemove(t *testing.T) {
	h, f := newFixtureHub(t)
	payload := `{"chat":"` + slackChat + `","msg":"1700000001.000001","emoji":"🙏","remove":true,"client_id":"rem-1"}`
	if w := request(h, "POST", "react", payload); w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	f.mu.Lock()
	removes := f.calls["reactions.remove"]
	history := f.calls[historyMethod]
	if removes != 1 {
		f.mu.Unlock()
		t.Fatalf("reactions.remove calls: %d", removes)
	}
	if history != 0 {
		f.mu.Unlock()
		t.Fatalf("conversations.history calls: %d", history)
	}
	form := f.forms["reactions.remove"][0]
	f.mu.Unlock()
	if form.Get("channel") != "C1" || form.Get("timestamp") != "1700000001.000001" || form.Get("name") != "pray" {
		t.Fatalf("remove form: %v", form)
	}
}

func TestSlackReactAddAndLegacyRemoveStillWork(t *testing.T) {
	h, f := newFixtureHub(t)
	add := `{"chat":"` + slackChat + `","msg":"1700000001.000001","emoji":"🙏","client_id":"add-1"}`
	if w := request(h, "POST", "react", add); w.Code != 200 {
		t.Fatalf("add status %d: %s", w.Code, w.Body.String())
	}
	f.mu.Lock()
	adds := f.calls["reactions.add"]
	if adds != 1 {
		f.mu.Unlock()
		t.Fatalf("reactions.add calls: %d", adds)
	}
	addName := f.forms["reactions.add"][0].Get("name")
	f.mu.Unlock()
	if addName != "pray" {
		t.Fatalf("reactions.add name: %q", addName)
	}
	legacy := `{"chat":"` + slackChat + `","msg":"1700000001.000001","emoji":"","client_id":"legacy-1"}`
	if w := request(h, "POST", "react", legacy); w.Code != 200 {
		t.Fatalf("legacy status %d: %s", w.Code, w.Body.String())
	}
	f.mu.Lock()
	removes := f.calls["reactions.remove"]
	if removes != 1 {
		f.mu.Unlock()
		t.Fatalf("legacy remove calls: %d", removes)
	}
	legacyName := f.forms["reactions.remove"][0].Get("name")
	f.mu.Unlock()
	if legacyName != "eyes" {
		t.Fatalf("legacy remove name: %q", legacyName)
	}
}

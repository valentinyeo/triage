package slack

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestParseMessageReactions(t *testing.T) {
	raw := `{"ok":true,"messages":[
		{"type":"message","ts":"1000.0001","text":"ship it","reactions":[
			{"name":"white_check_mark","users":["U1","U2"],"count":2},
			{"name":"+1::skin-tone-4","users":["U3"],"count":1}
		]}
	]}`
	var r historyResp
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(r.Messages) != 1 {
		t.Fatalf("got %d messages, want 1", len(r.Messages))
	}
	rs := r.Messages[0].Reactions
	if len(rs) != 2 {
		t.Fatalf("got %d reactions, want 2", len(rs))
	}
	want := Reaction{Name: "white_check_mark", Users: []string{"U1", "U2"}, Count: 2}
	if !reflect.DeepEqual(rs[0], want) {
		t.Errorf("first reaction = %+v, want %+v", rs[0], want)
	}
	if rs[1].Name != "+1::skin-tone-4" {
		t.Errorf("skin-tone name parsed wrong: %+v", rs[1])
	}
}

func TestEmojiForShortcode(t *testing.T) {
	cases := map[string]string{
		"white_check_mark": "✅",
		"heavy_check_mark": "✔️",
		"+1":               "👍",
		"thumbsup":         "👍",
		"+1::skin-tone-4":  "👍",
		"-1":               "👎",
		"eyes":             "👀",
		"pray":             "🙏",
		"raised_hands":     "🙌",
		"tada":             "🎉",
		"heart":            "❤️",
		"joy":              "😂",
		"fire":             "🔥",
		"ok_hand":          "👌",
		"white_tick":       ":white_tick:",
		"businesscat":      ":businesscat:",
	}
	for name, want := range cases {
		if got := emojiForShortcode(name); got != want {
			t.Errorf("emojiForShortcode(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestResolveReactions(t *testing.T) {
	c := New(&Config{Workspaces: map[string]WorkspaceToken{
		"T1": {XOXC: "x", UserID: "U2"},
	}})
	c.userCache["T1:U1"] = "Matt"
	c.userCache["T1:U3"] = "Kamil"
	msgs := []Message{{TS: "1", Reactions: []Reaction{
		{Name: "white_check_mark", Users: []string{"U1", "U2"}, Count: 2},
		{Name: "bogus", Users: []string{"U3"}, Count: 1},
	}}}
	c.resolveReactions("T1", msgs)
	want := []Reaction{
		{Emoji: "✅", Name: "white_check_mark", Users: []string{"Matt", "me"}, Count: 2},
		{Emoji: ":bogus:", Name: "bogus", Users: []string{"Kamil"}, Count: 1},
	}
	if !reflect.DeepEqual(msgs[0].Reactions, want) {
		t.Errorf("resolved reactions = %+v, want %+v", msgs[0].Reactions, want)
	}
}

func TestReactionJSONShape(t *testing.T) {
	m := Message{TS: "1000.0001", Text: "ship it", Reactions: []Reaction{
		{Emoji: "✅", Name: "white_check_mark", Users: []string{"Matt"}, Count: 1},
	}}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `"reactions":[{"emoji":"✅","name":"white_check_mark","users":["Matt"],"count":1}]`
	if !strings.Contains(string(b), want) {
		t.Errorf("message JSON missing reaction shape %s\n got: %s", want, b)
	}
}

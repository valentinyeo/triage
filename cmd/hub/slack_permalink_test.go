package main

import (
	"net/url"
	"testing"

	"github.com/valentin-yeo/triage/internal/slack"
)

func TestSlackPermalink(t *testing.T) {
	base := "https://acme.slack.com"
	for _, tc := range []struct {
		name     string
		baseURL  string
		channel  string
		ts       string
		threadTS string
		want     string
	}{
		{"root message", base, "C01", "1796643098.907619", "", "https://acme.slack.com/archives/C01/p1796643098907619"},
		{"trailing slash", base + "/", "C01", "1796643098.907619", "", "https://acme.slack.com/archives/C01/p1796643098907619"},
		{"thread reply", base, "C01", "1796643200.000100", "1796643098.907619", "https://acme.slack.com/archives/C01/p1796643200000100?thread_ts=1796643098.907619&cid=C01"},
		{"root with own thread ts", base, "C01", "1796643098.907619", "1796643098.907619", "https://acme.slack.com/archives/C01/p1796643098907619"},
		{"empty base url", "", "C01", "1796643098.907619", "", ""},
		{"empty channel", base, "", "1796643098.907619", "", ""},
		{"malformed ts", base, "C01", "1796643098.90761", "", ""},
		{"non numeric ts", base, "C01", "1796643a98.907619", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := slackPermalink(tc.baseURL, tc.channel, tc.ts, tc.threadTS); got != tc.want {
				t.Fatalf("permalink %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSlackPermalinkParses(t *testing.T) {
	cfg := &slack.Config{Workspaces: map[string]slack.WorkspaceToken{"T01": {Team: "acme", URL: "https://acme.slack.com"}}}
	client := slack.New(cfg)
	link := slackPermalink("https://acme.slack.com/", "C01", "1796643200.000100", "1796643098.907619")
	teamID, channelID, ts, threadTS, err := client.ParsePermalink(link)
	if err != nil {
		t.Fatalf("parse permalink %q: %v", link, err)
	}
	if teamID != "T01" || channelID != "C01" || ts != "1796643200.000100" || threadTS != "1796643098.907619" {
		t.Fatalf("parsed %q %q %q %q", teamID, channelID, ts, threadTS)
	}
	root := slackPermalink("https://acme.slack.com", "C01", "1796643098.907619", "")
	_, _, rootTS, rootThreadTS, err := client.ParsePermalink(root)
	if err != nil || rootTS != "1796643098.907619" || rootThreadTS != "" {
		t.Fatalf("root parse %q %q %v", rootTS, rootThreadTS, err)
	}
}

func slackRowByJID(t *testing.T, rows []map[string]any, jid string) map[string]any {
	t.Helper()
	for _, row := range rows {
		if row["jid"] == jid {
			return row
		}
	}
	t.Fatalf("row %q missing from %d rows", jid, len(rows))
	return nil
}

func TestSlackChatsIncludesTeamURL(t *testing.T) {
	t.Run("configured", func(t *testing.T) {
		h, _ := newFixtureHub(t)
		h.teams["TTESTA"].workspace.URL = "https://fixture.slack.com/"
		row := slackRowByJID(t, decodeRows(t, request(h, "GET", "chats?archived=false&limit=50&provider=slack", "")), slackChat)
		if row["team_url"] != "https://fixture.slack.com" {
			t.Fatalf("team_url %#v", row["team_url"])
		}
		if row["team_name"] != "Fixture Workspace" {
			t.Fatalf("team_name %#v", row["team_name"])
		}
	})

	t.Run("empty", func(t *testing.T) {
		h, _ := newFixtureHub(t)
		row := slackRowByJID(t, decodeRows(t, request(h, "GET", "chats?archived=false&limit=50&provider=slack", "")), slackChat)
		if _, ok := row["team_url"]; ok {
			t.Fatalf("team_url present %#v", row["team_url"])
		}
	})
}

func TestSlackMessageRowsIncludesPermalink(t *testing.T) {
	t.Run("configured", func(t *testing.T) {
		h, f := newFixtureHub(t)
		h.teams["TTESTA"].workspace.URL = "https://fixture.slack.com/"
		f.historyBody = `{"ok":true,"messages":[{"ts":"1700000002.000002","user":"SELF","text":"fixture newest"},{"ts":"1700000001.000001","user":"U1","text":"fixture parent","reply_count":1,"reactions":[{"name":"eyes","users":["SELF"],"count":1}]},{"ts":"1700000001.500001","thread_ts":"1700000001.000001","user":"U1","text":"fixture reply"}]}`
		rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat)+"&limit=80", ""))
		byID := map[string]map[string]any{}
		for _, row := range rows {
			byID[row["MsgID"].(string)] = row
		}
		if got := byID["1700000002.000002"]["permalink"]; got != "https://fixture.slack.com/archives/C1/p1700000002000002" {
			t.Fatalf("root permalink %#v", got)
		}
		if got := byID["1700000001.000001"]["permalink"]; got != "https://fixture.slack.com/archives/C1/p1700000001000001" {
			t.Fatalf("parent permalink %#v", got)
		}
		if got := byID["1700000001.500001"]["permalink"]; got != "https://fixture.slack.com/archives/C1/p1700000001500001?thread_ts=1700000001.000001&cid=C1" {
			t.Fatalf("reply permalink %#v", got)
		}
		reactions := 0
		for _, row := range rows {
			if id, _ := row["MsgID"].(string); len(id) > 9 && id[:9] == "reaction:" {
				reactions++
				if _, ok := row["permalink"]; ok {
					t.Fatalf("reaction row carries permalink %#v", row["permalink"])
				}
			}
		}
		if reactions == 0 {
			t.Fatal("no synthetic reaction rows")
		}
	})

	t.Run("empty", func(t *testing.T) {
		h, _ := newFixtureHub(t)
		rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat)+"&limit=80", ""))
		for _, row := range rows {
			if _, ok := row["permalink"]; ok {
				t.Fatalf("permalink present without workspace url: %#v", row["permalink"])
			}
		}
	})
}

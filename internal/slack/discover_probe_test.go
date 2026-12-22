package slack

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestProbeDiscover(t *testing.T) {
	if os.Getenv("TRIAGE_SLACK_DISCOVER") != "1" {
		t.Skip("set TRIAGE_SLACK_DISCOVER=1 to run")
	}
	path := os.Getenv("TRIAGE_SLACK_WORKSPACES")
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".config", "triage", "slack-workspaces.json")
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	c := New(cfg)

	type chRow struct {
		Team      string `json:"team"`
		Workspace string `json:"workspace"`
		Channel   string `json:"channel"`
		Name      string `json:"name"`
	}

	byProject := map[string][]chRow{}

	for teamID, ws := range cfg.Workspaces {
		project := slug(ws.Team)
		host := trimHost(ws.URL)

		cursor := ""
		for {
			f := url.Values{}
			f.Set("types", "public_channel,private_channel,mpim,im")
			f.Set("limit", "200")
			f.Set("exclude_archived", "true")
			if cursor != "" {
				f.Set("cursor", cursor)
			}
			var resp struct {
				Channels []struct {
					ID        string `json:"id"`
					Name      string `json:"name"`
					IsIM      bool   `json:"is_im"`
					IsMPIM    bool   `json:"is_mpim"`
					IsMember  bool   `json:"is_member"`
					IsPrivate bool   `json:"is_private"`
					User      string `json:"user"`
				} `json:"channels"`
				Meta struct {
					NextCursor string `json:"next_cursor"`
				} `json:"response_metadata"`
			}
			if err := c.call(teamID, "conversations.list", f, &resp); err != nil {
				t.Logf("[%s] list err: %v", ws.Team, err)
				break
			}
			for _, ch := range resp.Channels {
				name := ch.Name
				if ch.IsIM {
					name = "dm:" + c.UserName(teamID, ch.User)
				}
				if !ch.IsMember && !ch.IsIM && !ch.IsMPIM {
					continue
				}
				byProject[project] = append(byProject[project], chRow{
					Team:      teamID,
					Workspace: host,
					Channel:   ch.ID,
					Name:      name,
				})
			}
			cursor = resp.Meta.NextCursor
			if cursor == "" {
				break
			}
		}
	}

	names := make([]string, 0, len(byProject))
	for n := range byProject {
		names = append(names, n)
	}
	sort.Strings(names)

	type projOut struct {
		Slack []chRow `json:"slack"`
	}
	out := map[string]any{"projects": map[string]projOut{}}
	projs := out["projects"].(map[string]projOut)
	for _, n := range names {
		rows := byProject[n]
		sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
		projs[n] = projOut{Slack: rows}
	}
	buf, _ := json.MarshalIndent(out, "", "  ")
	_ = os.WriteFile("/tmp/triage-channels.discovered.json", buf, 0644)
	t.Logf("wrote /tmp/triage-channels.discovered.json (%d bytes, %d projects)", len(buf), len(names))
	for _, n := range names {
		t.Logf("  %-30s %d channels", n, len(byProject[n]))
	}
}

func slug(s string) string {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, " & ", "-")
	s = strings.ReplaceAll(s, " ", "-")
	s = strings.ReplaceAll(s, "_", "-")
	return s
}

func trimHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return strings.TrimSuffix(u.Host, "/")
}

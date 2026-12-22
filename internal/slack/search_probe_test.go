package slack

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProbeSearch(t *testing.T) {
	if os.Getenv("TRIAGE_SLACK_PROBE") != "1" {
		t.Skip("set TRIAGE_SLACK_PROBE=1 to run")
	}
	path := os.Getenv("TRIAGE_SLACK_WORKSPACES")
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".config", "triage", "slack-workspaces.json")
	}
	team := os.Getenv("TRIAGE_SLACK_TEAM")
	if team == "" {
		t.Skip("set TRIAGE_SLACK_TEAM to run")
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	c := New(cfg)
	queries := []string{"test", "in:general"}
	if ch := os.Getenv("TRIAGE_SLACK_CHANNEL"); ch != "" {
		queries = append(queries, "in:"+ch)
	}
	for _, q := range queries {
		hits, err := c.SearchMessages(team, q, 3)
		if err != nil {
			t.Logf("[%q] err: %v", q, err)
			continue
		}
		t.Logf("[%q] matches=%d", q, len(hits))
		for _, h := range hits {
			t.Logf("  #%s  %s", h.Channel.Name, truncate(h.Text, 80))
		}
	}
}

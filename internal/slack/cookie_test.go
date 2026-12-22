package slack

import "testing"

func TestCookiePrefersWorkspaceOverride(t *testing.T) {
	c := &Config{XOXD: "shared"}
	if got := c.Cookie(WorkspaceToken{}); got != "shared" {
		t.Fatalf("no override: got %q, want shared", got)
	}
	if got := c.Cookie(WorkspaceToken{XOXD: "own"}); got != "own" {
		t.Fatalf("override: got %q, want own", got)
	}
}

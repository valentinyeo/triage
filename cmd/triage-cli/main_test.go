package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/valentin-yeo/triage/internal/slack"
	"github.com/valentin-yeo/triage/internal/whatsapp"
)

func hasGwsVar(env []string, prefix string) bool {
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}

func TestGwsEnvDefaultAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GOOGLE_WORKSPACE_CLI_CREDENTIALS_FILE", "/shell/work.json")
	for _, acc := range []string{"", "work", "WORK", "Work"} {
		env, err := gwsEnv(acc)
		if err != nil {
			t.Fatalf("gwsEnv(%q): %v", acc, err)
		}
		if !reflect.DeepEqual(env, os.Environ()) {
			t.Errorf("gwsEnv(%q): the default account must use the shell environment unchanged", acc)
		}
	}
}

func TestGwsEnvNamedIgnoresShellAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, e := range os.Environ() {
		if k, _, _ := strings.Cut(e, "="); strings.HasPrefix(k, "GOOGLE_WORKSPACE_CLI_") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	t.Setenv("GOOGLE_WORKSPACE_CLI_TOKEN", "shell-token")
	t.Setenv("GOOGLE_WORKSPACE_CLI_CREDENTIALS_FILE", "/shell/work.json")
	t.Setenv("GOOGLE_WORKSPACE_CLI_CONFIG_DIR", "/shell/gws")
	t.Setenv("GOOGLE_WORKSPACE_CLI_KEYRING_BACKEND", "keyring")
	t.Setenv("GOOGLE_WORKSPACE_CLI_LOG", "gws=debug")
	for _, acc := range []string{"personal", "client"} {
		dir := filepath.Join(home, ".config", "gws-"+acc)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		env, err := gwsEnv(acc)
		if err != nil {
			t.Fatalf("gwsEnv(%q): %v", acc, err)
		}
		var got []string
		for _, e := range env {
			if strings.HasPrefix(e, "GOOGLE_WORKSPACE_CLI_") {
				got = append(got, e)
			}
		}
		want := []string{
			"GOOGLE_WORKSPACE_CLI_LOG=gws=debug",
			"GOOGLE_WORKSPACE_CLI_CONFIG_DIR=" + dir,
			"GOOGLE_WORKSPACE_CLI_KEYRING_BACKEND=file",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("gwsEnv(%q) gws settings = %q, want %q", acc, got, want)
		}
	}
}

func TestGwsEnvPersonalAndNamed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, acc := range []string{"personal", "client"} {
		dir := filepath.Join(home, ".config", "gws-"+acc)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		env, err := gwsEnv(acc)
		if err != nil {
			t.Fatalf("gwsEnv(%q): %v", acc, err)
		}
		wantDir := "GOOGLE_WORKSPACE_CLI_CONFIG_DIR=" + dir
		if !hasGwsVar(env, wantDir) {
			t.Errorf("gwsEnv(%q): missing %s", acc, wantDir)
		}
		if !hasGwsVar(env, "GOOGLE_WORKSPACE_CLI_KEYRING_BACKEND=file") {
			t.Errorf("gwsEnv(%q): missing file keyring backend", acc)
		}
	}
}

func TestGwsEnvMissingDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "gws-nosuchaccount")
	_, err := gwsEnv("nosuchaccount")
	if err == nil {
		t.Fatal("gwsEnv: expected an error when the config dir is missing")
	}
	if !strings.Contains(err.Error(), dir) {
		t.Errorf("gwsEnv error should name the missing dir %s, got: %v", dir, err)
	}
}

func TestGwsEnvInvalidName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, bad := range []string{"Not Valid", "UPPER", "under_score", "a/b"} {
		if _, err := gwsEnv(bad); err == nil {
			t.Errorf("gwsEnv(%q): expected an error for an invalid account name", bad)
		} else {
			t.Logf("%q -> %v", bad, err)
		}
	}
}

func TestStatusExitCode(t *testing.T) {
	if got := statusExitCode(nil); got != 0 {
		t.Errorf("statusExitCode(nil) = %d, want 0", got)
	}
	allOK := []statusResult{
		{Source: "slack", OK: true, Status: "ok"},
		{Source: "gmail", OK: true, Status: "ok"},
	}
	if got := statusExitCode(allOK); got != 0 {
		t.Errorf("statusExitCode(all ok) = %d, want 0", got)
	}
	oneFailed := []statusResult{
		{Source: "slack", OK: true, Status: "ok"},
		{Source: "whatsapp", OK: false, Status: "logged_out"},
		{Source: "gmail", OK: true, Status: "ok"},
	}
	if got := statusExitCode(oneFailed); got != 1 {
		t.Errorf("statusExitCode(one failed) = %d, want 1", got)
	}
}

func TestStatusSourceCollectors(t *testing.T) {
	m := &slack.Mapping{Projects: map[string]slack.ProjectMapping{
		"alpha": {
			Slack: []slack.ChannelRef{
				{Team: "T2", Workspace: "two.slack.com", Channel: "C2", Name: "b"},
				{Team: "T1", Workspace: "one.slack.com", Channel: "C1", Name: "a"},
			},
			Gmail:    slack.GmailConfig{Account: "client"},
			WhatsApp: []slack.WhatsAppRef{{JID: "1@s.whatsapp.net", Name: "x"}, {JID: "2@g.us", Name: "y", Account: "business"}},
		},
		"beta": {
			Slack: []slack.ChannelRef{{Team: "T1", Workspace: "one.slack.com", Channel: "C1", Name: "a"}},
			Gmail: slack.GmailConfig{Account: "work"},
		},
	}}

	teams := slackTeamsToCheck(m)
	if len(teams) != 2 || teams[0].Team != "T1" || teams[1].Team != "T2" {
		t.Errorf("slackTeamsToCheck = %+v, want one sorted ref per distinct team", teams)
	}

	gmail := gmailAccountsToCheck(m)
	want := []string{"client", "personal", "work"}
	if !reflect.DeepEqual(gmail, want) {
		t.Errorf("gmailAccountsToCheck = %v, want %v", gmail, want)
	}

	wa := waAccountsToCheck(m)
	wantWA := []string{"business", "personal"}
	if !reflect.DeepEqual(wa, wantWA) {
		t.Errorf("waAccountsToCheck = %v, want %v", wa, wantWA)
	}
}

func TestRefsByAccount(t *testing.T) {
	refs := []slack.WhatsAppRef{
		{JID: "1@s.whatsapp.net", Name: "personal-only"},
		{JID: "2@g.us", Name: "biz", Account: "business"},
		{JID: "3@s.whatsapp.net", Name: "biz2", Account: "business"},
	}
	groups := refsByAccount(refs)
	if len(groups) != 2 || groups[0].Account != "business" || groups[1].Account != "personal" {
		t.Fatalf("refsByAccount = %+v, want [business, personal]", groups)
	}
	if len(groups[0].Refs) != 2 || len(groups[1].Refs) != 1 {
		t.Errorf("refsByAccount grouped refs wrong: %+v", groups)
	}
	if groups[1].Refs[0].Name != "personal-only" {
		t.Errorf("empty account should normalize to personal, got %+v", groups[1])
	}
}

func TestWAReactionSummary(t *testing.T) {
	cases := []struct {
		name string
		m    whatsapp.Message
		want string
	}{
		{
			name: "target in window",
			m:    whatsapp.Message{ReactionToID: "T1", ReactionEmoji: "✅", ReactionToText: "ship it"},
			want: `reacted ✅ to: "ship it"`,
		},
		{
			name: "target text quoted to 80 chars",
			m:    whatsapp.Message{ReactionToID: "T1", ReactionEmoji: "✅", ReactionToText: strings.Repeat("a", 100)},
			want: `reacted ✅ to: "` + strings.Repeat("a", 80) + `…"`,
		},
		{
			name: "multiline target collapsed",
			m:    whatsapp.Message{ReactionToID: "T1", ReactionEmoji: "👍", ReactionToText: "line one\nline two"},
			want: `reacted 👍 to: "line one line two"`,
		},
		{
			name: "target missing",
			m:    whatsapp.Message{ReactionToID: "T1", ReactionEmoji: "✅"},
			want: `reacted ✅ to: (message T1)`,
		},
		{
			name: "removed reaction with target",
			m:    whatsapp.Message{ReactionToID: "T1", ReactionToText: "ship it"},
			want: `removed reaction to: "ship it"`,
		},
		{
			name: "removed reaction without target",
			m:    whatsapp.Message{ReactionToID: "T1"},
			want: `removed reaction to: (message T1)`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := waReactionSummary(tc.m); got != tc.want {
				t.Errorf("waReactionSummary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWAReactionsLine(t *testing.T) {
	rs := []whatsapp.Reaction{
		{Emoji: "✅", Sender: "Sam"},
		{Emoji: "👍", Sender: "me", FromMe: true},
	}
	if got, want := waReactionsLine(rs), "✅ Sam, 👍 me"; got != want {
		t.Errorf("waReactionsLine = %q, want %q", got, want)
	}
}

func TestWhatsAppReactionJSONShape(t *testing.T) {
	ts := time.Date(2026, 10, 1, 9, 5, 0, 0, time.UTC)
	target := whatsapp.Message{
		ID: "T1", ChatJID: "1@s.whatsapp.net", Text: "ship it", Timestamp: ts,
		Reactions: []whatsapp.Reaction{{Emoji: "✅", Sender: "Sam", TS: ts}},
	}
	b, err := json.Marshal(target)
	if err != nil {
		t.Fatalf("marshal target: %v", err)
	}
	for _, want := range []string{
		`"MsgID":"T1"`,
		`"reactions":[{"emoji":"✅","sender":"Sam","from_me":false,"ts":"2026-10-01T09:05:00Z"}]`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("target JSON missing %s\n got: %s", want, b)
		}
	}

	reaction := whatsapp.Message{
		ID: "R1", ChatJID: "1@s.whatsapp.net", Timestamp: ts,
		ReactionToID: "T1", ReactionEmoji: "✅", ReactionToText: "ship it",
	}
	b, err = json.Marshal(reaction)
	if err != nil {
		t.Fatalf("marshal reaction: %v", err)
	}
	for _, want := range []string{
		`"MsgID":"R1"`,
		`"ReactionToID":"T1"`,
		`"ReactionEmoji":"✅"`,
		`"reaction_to_text":"ship it"`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("reaction JSON missing %s\n got: %s", want, b)
		}
	}
}

func TestSlackReactionsLine(t *testing.T) {
	rs := []slack.Reaction{
		{Emoji: "✅", Users: []string{"Sam"}},
		{Emoji: "👍", Users: []string{"me"}},
	}
	if got, want := slackReactionsLine(rs), "✅ Sam, 👍 me"; got != want {
		t.Errorf("slackReactionsLine = %q, want %q", got, want)
	}
	rs = []slack.Reaction{{Emoji: "👀", Users: []string{"Sam", "me"}}}
	if got, want := slackReactionsLine(rs), "👀 Sam, 👀 me"; got != want {
		t.Errorf("slackReactionsLine = %q, want %q", got, want)
	}
}

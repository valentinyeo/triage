package slack

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const fixtureMetadata = `{"workspaces":{"TONE":{"team":"one","url":"https://one.slack.com/","user":"One User","user_id":"UONE"},"TTWO":{"team":"two","url":"https://two.slack.com/","user":"Two User","user_id":"UTWO"}},"cookie_fields":{"TTWO":"XOXD_TTWO"}}`

func fixtureSecretHelper(t *testing.T, body string) (string, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(bin, "yeo-key")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "slack-workspaces.json")
	if err := os.WriteFile(path, []byte(fixtureMetadata), 0600); err != nil {
		t.Fatal(err)
	}
	return path, helper
}

func TestLoadConfigFromCachedHelper(t *testing.T) {
	path, helper := fixtureSecretHelper(t, `
[ "$#" -eq 5 ] || exit 1
[ "$1" = 'Slack Session Tokens Triage' ] || exit 1
[ "$2" = XOXD ] || exit 1
[ "$3" = XOXC_TONE ] || exit 1
[ "$4" = XOXC_TTWO ] || exit 1
[ "$5" = XOXD_TTWO ] || exit 1
printf 'XOXD=fixture-shared=\nXOXC_TONE=fixture-one\nXOXC_TTWO=fixture-two\nXOXD_TTWO=fixture-override=\n'
rm -- "$0"
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal("load fixture config failed")
	}
	want := &Config{XOXD: "fixture-shared=", Workspaces: map[string]WorkspaceToken{
		"TONE": {XOXC: "fixture-one", Team: "one", URL: "https://one.slack.com/", User: "One User", UserID: "UONE"},
		"TTWO": {XOXC: "fixture-two", Team: "two", URL: "https://two.slack.com/", User: "Two User", UserID: "UTWO", XOXD: "fixture-override="},
	}}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatal("in-memory config shape or metadata changed")
	}
	if _, err := os.Stat(helper); !os.IsNotExist(err) {
		t.Fatal("fixture helper was not called exactly once")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	client := New(cfg)
	for id, ws := range client.Config().Workspaces {
		if client.Config().Cookie(ws) != want.Cookie(want.Workspaces[id]) {
			t.Fatal("in-memory cookie selection changed")
		}
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("missing metadata must fail closed")
	}
}

func TestLoadConfigRejectsInvalidSecrets(t *testing.T) {
	for _, body := range []string{
		`printf 'fixture-private-stdout'; printf 'fixture-private-stderr' >&2; exit 1`,
		`printf 'fixture-private-malformed'`,
		`printf 'XOXD=fixture-shared\nXOXC_TONE=fixture-one\nXOXC_TTWO=fixture-two\n'`,
		`printf 'XOXD=\nXOXC_TONE=fixture-one\nXOXC_TTWO=fixture-two\nXOXD_TTWO=fixture-override\n'`,
		`printf 'XOXD=fixture-shared\nXOXC_TONE=fixture-one\nXOXC_TTWO=fixture-two\nXOXD_TTWO=fixture-override\nEXTRA=fixture-extra\n'`,
		`printf 'XOXD=fixture-shared\nXOXC_TONE=fixture-one\nXOXC_TONE=fixture-two\nXOXD_TTWO=fixture-override\n'`,
		`printf 'XOXD=fixture-shared\nXOXC_TONE=fixture-one\nXOXC_TTWO=fixture-two\nUNEXPECTED=fixture-override\n'`,
		`printf 'XOXD=fixture-shared\r\nXOXC_TONE=fixture-one\nXOXC_TTWO=fixture-two\nXOXD_TTWO=fixture-override\n'`,
	} {
		t.Run("invalid helper response", func(t *testing.T) {
			path, _ := fixtureSecretHelper(t, body)
			cfg, err := LoadConfig(path)
			if err == nil || cfg != nil {
				t.Fatal("invalid secrets must fail closed")
			}
			if strings.Contains(err.Error(), "fixture-") {
				t.Fatal("secret helper output escaped in error")
			}
		})
	}
}

func TestLoadConfigRejectsInvalidMetadataBeforeLookup(t *testing.T) {
	for _, metadata := range []string{
		`{`,
		fixtureMetadata + `{}`,
		`{"workspaces":{}}`,
		`{"xoxd":"fixture-private","workspaces":{"TONE":{}}}`,
		`{"workspaces":{"TONE":{"xoxc":"fixture-private"}}}`,
		`{"workspaces":{"TONE":{"xoxd":"fixture-private"}}}`,
		`{"workspaces":{"not-a-team":{}}}`,
		`{"workspaces":{"TONE":{}},"cookie_fields":{"TONE":"XOXD_OTHER"}}`,
		`{"workspaces":{"TONE":{}},"cookie_fields":{"TOTHER":"XOXD_TOTHER"}}`,
	} {
		t.Run("invalid metadata", func(t *testing.T) {
			path, helper := fixtureSecretHelper(t, "rm -- \"$0\"\nexit 1\n")
			if err := os.WriteFile(path, []byte(metadata), 0600); err != nil {
				t.Fatal(err)
			}
			if cfg, err := LoadConfig(path); err == nil || cfg != nil {
				t.Fatal("invalid metadata must fail closed")
			}
			if _, err := os.Stat(helper); err != nil {
				t.Fatal("invalid metadata reached secret lookup")
			}
		})
	}
}

func TestLoadConfigHelperUnavailable(t *testing.T) {
	path, helper := fixtureSecretHelper(t, "exit 1\n")
	if err := os.Remove(helper); err != nil {
		t.Fatal(err)
	}
	if cfg, err := LoadConfig(path); err == nil || cfg != nil {
		t.Fatal("missing helper must fail closed")
	}
}

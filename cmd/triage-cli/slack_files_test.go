package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/valentin-yeo/triage/internal/slack"
)

func TestSlackFileWorkspace(t *testing.T) {
	client := slack.New(&slack.Config{Workspaces: map[string]slack.WorkspaceToken{
		"T1": {URL: "https://example.slack.com"}, "T2": {URL: "https://other.slack.com"},
	}})
	mapping := &slack.Mapping{Projects: map[string]slack.ProjectMapping{
		"one":   {Slack: []slack.ChannelRef{{Team: "T1"}, {Team: "T1"}}},
		"many":  {Slack: []slack.ChannelRef{{Team: "T1"}, {Team: "T2"}}},
		"empty": {},
	}}
	link := "https://example.slack.com/files/U123/F123ABC/report.pdf"
	cases := []struct{ target, project, team, want string }{
		{"F123ABC", "one", "", "T1"}, {"F123ABC", "", "T2", "T2"},
		{link, "", "", "T1"}, {link, "many", "T1", "T1"},
		{"F123ABC", "many", "T2", "T2"},
		{"F123ABC", "", "", ""}, {"F123ABC", "many", "", ""},
		{"F123ABC", "empty", "", ""}, {"F123ABC", "missing", "", ""},
		{"F123ABC", "", "T3", ""}, {link, "", "T2", ""},
		{"F123ABC", "one", "T2", ""},
	}
	for _, tc := range cases {
		team, id, err := slackFileWorkspace(client, mapping, tc.target, tc.project, tc.team)
		if tc.want == "" {
			if err == nil {
				t.Error("ambiguous or mismatched workspace accepted")
			}
		} else if err != nil || team != tc.want || id != "F123ABC" {
			t.Error("workspace selection failed")
		}
	}
	flags, rest := splitFlagsPositional([]string{"F123ABC", "-o", "report.pdf", "--team", "T1"}, valueFlags)
	if strings.Join(flags, " ") != "-o report.pdf --team T1" || strings.Join(rest, " ") != "F123ABC" {
		t.Fatal("file command flags must work after the positional argument")
	}
}

type slackFilesTransport func(*http.Request) (*http.Response, error)

func (f slackFilesTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func slackFilesCommandFixture(t *testing.T) []string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	bin := filepath.Join(dir, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(bin, "yeo-key")
	body := "#!/bin/sh\n[ \"$#\" -eq 3 ] || exit 1\n[ \"$1\" = 'Slack Session Tokens Triage' ] || exit 1\n[ \"$2\" = XOXD ] || exit 1\n[ \"$3\" = XOXC_T1 ] || exit 1\nprintf 'XOXD=test-cookie\\nXOXC_T1=test-token\\n'\nrm -- \"$0\"\n"
	if err := os.WriteFile(helper, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(helper); !os.IsNotExist(err) {
			t.Error("CLI must load session tokens once at startup")
		}
	})
	config := filepath.Join(dir, "test-config.json")
	mapping := filepath.Join(dir, "test-mapping.json")
	if err := os.WriteFile(config, []byte(`{"workspaces":{"T1":{"url":"https://example.slack.com"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mapping, []byte(`{"projects":{"one":{"slack":[{"team":"T1","channel":"C1","name":"test"}]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	file := `{"id":"F123ABC","name":"report.pdf","filetype":"pdf","url_private_download":"https://files.slack.com/report.pdf","permalink":"https://example.slack.com/files/U123/F123ABC/report.pdf"}`
	http.DefaultTransport = slackFilesTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/api/conversations.history", "/api/conversations.replies":
			body = `{"ok":true,"messages":[{"ts":"1900000000.000000","text":"","files":[` + file + `]}]}`
		case "/api/search.messages":
			body = `{"ok":true,"messages":{"matches":[{"ts":"1900000000.000000","text":"","channel":{"id":"C1"},"files":[` + file + `]}]}}`
		case "/api/files.info":
			if err := r.ParseForm(); err != nil || r.Form.Get("file") != "F123ABC" || r.Form.Get("token") != "test-token" {
				t.Error("file command did not resolve file with workspace auth")
			}
			body = `{"ok":true,"file":` + file + `}`
		case "/report.pdf":
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer test-token" {
				t.Error("file command download auth missing")
			}
			body = "%PDF-1.7\nfixture bytes"
		case "/api/chat.getPermalink":
			body = `{"ok":true,"permalink":"https://example.slack.com/archives/C1/p1900000000000000"}`
		default:
			t.Errorf("unexpected request, blocked without network")
			return nil, fmt.Errorf("unexpected offline request")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return []string{"--tokens", config, "--channels", mapping}
}

func captureSlackFilesOutput(t *testing.T, run func()) string {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "stdout-*")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	previous := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = previous }()
	run()
	if _, err := out.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSlackFileLines(t *testing.T) {
	files := []slack.File{{Name: "name.pdf", Filetype: "pdf"}, {Title: "a\nphoto", Filetype: "png", Permalink: "https://example.slack.com/file"}}
	want := "  [file] name.pdf (pdf)\n  [file] a photo (png) https://example.slack.com/file\n"
	if got := slackFileLines(files); got != want {
		t.Fatalf("file lines = %q, want %q", got, want)
	}
	if got := slackFileLines(nil); got != "" {
		t.Fatal("empty files should render nothing")
	}
	if got := slackFileLines([]slack.File{{ID: "F1", URLPrivateDownload: "https://files.slack.com/file"}}); got != "  [file] F1 https://files.slack.com/file\n" {
		t.Fatal("missing name and permalink need fallbacks")
	}
	for _, sub := range []string{"inbox", "search", "thread"} {
		t.Run(sub, func(t *testing.T) {
			flags := slackFilesCommandFixture(t)
			args := append([]string{"one"}, flags...)
			if sub == "search" {
				args = append(args, "report")
			}
			if sub == "thread" {
				args = append([]string{"https://example.slack.com/archives/C1/p1900000000000000"}, flags...)
			}
			out := captureSlackFilesOutput(t, func() { cmdSlack(sub, args) })
			if strings.Count(out, "  [file] report.pdf (pdf) https://example.slack.com/files/U123/F123ABC/report.pdf\n") != 1 {
				t.Fatal("file-only message did not render one attachment line")
			}
		})
	}
}

func TestSlackFilesJSON(t *testing.T) {
	for _, sub := range []string{"inbox", "search", "thread"} {
		t.Run(sub, func(t *testing.T) {
			flags := append(slackFilesCommandFixture(t), "--json")
			args := append([]string{"one"}, flags...)
			if sub == "search" {
				args = append(args, "report")
			}
			if sub == "thread" {
				args = append([]string{"https://example.slack.com/archives/C1/p1900000000000000"}, flags...)
			}
			out := captureSlackFilesOutput(t, func() { cmdSlack(sub, args) })
			var data any
			if err := json.Unmarshal([]byte(out), &data); err != nil {
				t.Fatal(err)
			}
			var message map[string]any
			switch sub {
			case "inbox":
				message = data.([]any)[0].(map[string]any)["message"].(map[string]any)
			case "search":
				message = data.([]any)[0].(map[string]any)["matches"].([]any)[0].(map[string]any)
			case "thread":
				message = data.(map[string]any)["messages"].([]any)[0].(map[string]any)
			}
			files := message["files"].([]any)
			if len(files) != 1 || files[0].(map[string]any)["name"] != "report.pdf" {
				t.Fatal("CLI JSON lost files")
			}
		})
	}
}

func TestSlackFileWorkspaceCommand(t *testing.T) {
	for _, mode := range []string{"team", "project", "permalink"} {
		t.Run(mode, func(t *testing.T) {
			flags := slackFilesCommandFixture(t)
			t.Chdir(t.TempDir())
			args := []string{"F123ABC"}
			path := "report.pdf"
			switch mode {
			case "team":
				path = "saved.pdf"
				args = append(args, "--team", "T1", "-o", path)
			case "project":
				args = append(args, "--project", "one")
			case "permalink":
				args = []string{"https://example.slack.com/files/U123/F123ABC/report.pdf"}
			}
			args = append(args, flags...)
			out := captureSlackFilesOutput(t, func() { cmdSlack("file", args) })
			if out != "downloaded: "+path+"\n" {
				t.Fatal("file command did not report destination")
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != "%PDF-1.7\nfixture bytes" {
				t.Fatal("file command did not save download")
			}
		})
	}
}

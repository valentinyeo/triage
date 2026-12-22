package slack

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const fileFixture = `{"id":"F123ABC","name":"report.pdf","title":"Report","filetype":"pdf","url_private_download":"https://files.slack.com/report.pdf","permalink":"https://example.slack.com/files/U123/F123ABC/report.pdf"}`

func TestMessageFiles(t *testing.T) {
	var r historyResp
	if err := json.Unmarshal([]byte(`{"messages":[{"type":"message","text":"","files":[`+fileFixture+`]}]}`), &r); err != nil {
		t.Fatal(err)
	}
	want := File{ID: "F123ABC", Name: "report.pdf", Title: "Report", Filetype: "pdf", URLPrivateDownload: "https://files.slack.com/report.pdf", Permalink: "https://example.slack.com/files/U123/F123ABC/report.pdf"}
	if len(r.Messages) != 1 || !reflect.DeepEqual(r.Messages[0].Files, []File{want}) {
		t.Fatalf("decoded attachment differs from fixture")
	}
	b, err := json.Marshal(r.Messages[0])
	if err != nil || !strings.Contains(string(b), `"files":[`+fileFixture+`]`) {
		t.Fatalf("message JSON did not preserve files")
	}
	for _, files := range [][]File{nil, {}} {
		b, err := json.Marshal(Message{Files: files})
		if err != nil || strings.Contains(string(b), `"files"`) {
			t.Fatal("empty files must be omitted")
		}
	}
}

func TestSearchHitFiles(t *testing.T) {
	var r searchResp
	if err := json.Unmarshal([]byte(`{"messages":{"matches":[{"text":"","files":[`+fileFixture+`]}]}}`), &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Messages.Matches) != 1 || len(r.Messages.Matches[0].Files) != 1 || r.Messages.Matches[0].Files[0].ID != "F123ABC" {
		t.Fatal("search attachment lost")
	}
	b, err := json.Marshal(r.Messages.Matches[0])
	if err != nil || !strings.Contains(string(b), `"files":[`+fileFixture+`]`) {
		t.Fatal("search JSON did not preserve files")
	}
	b, err = json.Marshal(SearchHit{})
	if err != nil || strings.Contains(string(b), `"files"`) {
		t.Fatal("empty search files must be omitted")
	}
}

func TestParseFilePermalink(t *testing.T) {
	c := New(&Config{Workspaces: map[string]WorkspaceToken{"T1": {URL: "https://example.slack.com"}}})
	for _, link := range []string{
		"https://example.slack.com/files/U123/F123ABC/report.pdf",
		"https://example.slack.com/files/U123/F123ABC/report%20final.pdf?download=1",
		"https://example.slack.com/files/U123/F123ABC",
	} {
		team, id, err := c.ParseFilePermalink(link)
		if err != nil || team != "T1" || id != "F123ABC" {
			t.Errorf("valid file permalink failed")
		}
	}
	for _, link := range []string{
		"F123ABC", "http://example.slack.com/files/U123/F123ABC/report.pdf",
		"https://example.slack.com/archives/C123/p1234567890123456",
		"https://unknown.slack.com/files/U123/F123ABC/report.pdf",
		"https://example.slack.com/files/U123/not-a-file/report.pdf",
		"https://example.slack.com/files//F123ABC/report.pdf",
		"https://example.slack.com.evil.test/files/U123/F123ABC/report.pdf",
		"https://example.slack.com:443/files/U123/F123ABC/report.pdf",
		urlWithCreds("example.slack.com/files/U123/F123ABC/report.pdf"),
	} {
		if _, _, err := c.ParseFilePermalink(link); err == nil {
			t.Error("invalid file permalink accepted")
		}
	}
}

type fileTransport func(*http.Request) (*http.Response, error)

func (f fileTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFileInfo(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(fmt.Sprint(failure), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil {
					t.Fatal(err)
				}
				if r.Method != "POST" || r.URL.Path != "/api/files.info" || r.Form.Get("file") != "F123ABC" || r.Form.Get("token") != "test-token" {
					t.Error("files.info request was not correctly authenticated or addressed")
				}
				if cookie, err := r.Cookie("d"); err != nil || cookie.Value != "workspace-cookie" {
					t.Error("workspace cookie override missing")
				}
				if failure {
					fmt.Fprint(w, `<html>test-token</html>`)
				} else {
					fmt.Fprint(w, `{"ok":true,"file":`+fileFixture+`}`)
				}
			}))
			defer srv.Close()
			c := New(&Config{XOXD: "shared-cookie", Workspaces: map[string]WorkspaceToken{"T1": {XOXC: "test-token", XOXD: "workspace-cookie"}}})
			c.http.Transport = fileTransport(func(r *http.Request) (*http.Response, error) {
				r.URL.Scheme = "http"
				r.URL.Host = strings.TrimPrefix(srv.URL, "http://")
				return srv.Client().Transport.RoundTrip(r)
			})
			f, err := c.FileInfo("T1", "F123ABC")
			if failure {
				if err == nil || !strings.Contains(err.Error(), "files:read") || strings.Contains(err.Error(), "test-token") {
					t.Fatal("files.info error must be clear and redact response data")
				}
			} else if err != nil || f.ID != "F123ABC" || f.Name != "report.pdf" {
				t.Fatal("files.info did not decode fixture")
			}
		})
	}
}

func TestDownloadFile(t *testing.T) {
	cases := []struct {
		name, contentType, body string
		status                  int
		fail                    bool
	}{
		{"pdf", "application/pdf", "%PDF-1.7\nfile bytes", 200, false},
		{"html header", "text/html; charset=utf-8", "<html>login</html>", 200, true},
		{"html sniff", "application/octet-stream", " \n<!DOCTYPE html><html>login</html>", 200, true},
		{"html BOM", "application/octet-stream", "\xef\xbb\xbf<html>login</html>", 200, true},
		{"xhtml", "application/xhtml+xml", "<?xml version=\"1.0\"?><html/>", 200, true},
		{"forbidden", "text/plain", "denied", 403, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("Cookie") != "d=workspace-cookie" {
					t.Error("download auth missing")
				}
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			c := New(&Config{Workspaces: map[string]WorkspaceToken{"T1": {XOXC: "test-token", XOXD: "workspace-cookie"}}})
			c.http = srv.Client()
			dir := t.TempDir()
			path := filepath.Join(dir, "report.pdf")
			for _, existing := range []bool{false, true} {
				if existing {
					if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				err := c.DownloadFile("T1", File{Name: "report.pdf", URLPrivateDownload: srv.URL}, path)
				if (err != nil) != tc.fail {
					t.Fatalf("unexpected download result")
				}
				if tc.fail && tc.status == 200 && !strings.Contains(err.Error(), "HTML") {
					t.Fatal("HTML refusal must explain the failure")
				}
				if err != nil && (strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), "test-token")) {
					t.Fatal("download error exposed auth data")
				}
				b, readErr := os.ReadFile(path)
				if tc.fail {
					if existing && (readErr != nil || string(b) != "original") {
						t.Fatal("refused download replaced existing file")
					}
					if !existing && !os.IsNotExist(readErr) {
						t.Fatal("refused download created a file")
					}
				} else if readErr != nil || string(b) != tc.body {
					t.Fatal("downloaded bytes differ")
				}
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatal("download left temporary files")
			}
			if !tc.fail {
				t.Chdir(dir)
				if err := c.DownloadFile("T1", File{Name: "../report.pdf", URLPrivateDownload: srv.URL}, ""); err != nil {
					t.Fatal(err)
				}
				if b, err := os.ReadFile("report.pdf"); err != nil || string(b) != tc.body {
					t.Fatal("default download path must be name in current directory")
				}
			}
		})
	}
}

func urlWithCreds(rest string) string {
	return "https://" + "user" + ":" + "password@" + rest
}

func TestDownloadFileInvalidURL(t *testing.T) {
	c := New(&Config{Workspaces: map[string]WorkspaceToken{"T1": {XOXC: "test-token"}}})
	for _, raw := range []string{"", "http://example.test/file", urlWithCreds("example.test/file"), "://bad"} {
		if err := c.DownloadFile("T1", File{URLPrivateDownload: raw}, filepath.Join(t.TempDir(), "file")); err == nil || strings.Contains(err.Error(), "password") {
			t.Fatal("invalid download URL was accepted or exposed credentials")
		}
	}
}

func TestDownloadFileInterrupted(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Length", "700")
		io.WriteString(w, strings.Repeat("x", 600))
	}))
	defer srv.Close()
	c := New(&Config{Workspaces: map[string]WorkspaceToken{"T1": {XOXC: "test-token"}}})
	c.http = srv.Client()
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.DownloadFile("T1", File{URLPrivateDownload: srv.URL}, path); err == nil {
		t.Fatal("interrupted response accepted")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "original" {
		t.Fatal("partial response replaced original")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("temporary download not cleaned up")
	}
}

func TestDownloadFileRedirect(t *testing.T) {
	destination := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("redirect leaked credentials to another host")
		}
		w.Header().Set("Content-Type", "application/pdf")
		io.WriteString(w, "%PDF-file")
	}))
	defer destination.Close()
	for _, target := range []string{destination.URL, "http://example.invalid/file", urlWithCreds("example.invalid/file")} {
		t.Run(fmt.Sprint(target == destination.URL), func(t *testing.T) {
			source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target, http.StatusFound)
			}))
			defer source.Close()
			c := New(&Config{Workspaces: map[string]WorkspaceToken{"T1": {XOXC: "test-token", XOXD: "test-cookie"}}})
			c.http = source.Client()
			err := c.DownloadFile("T1", File{URLPrivateDownload: source.URL}, filepath.Join(t.TempDir(), "file"))
			if (err == nil) != (target == destination.URL) {
				t.Fatal("unexpected redirect result")
			}
			if err != nil && (strings.Contains(err.Error(), "password") || strings.Contains(err.Error(), "test-token")) {
				t.Fatal("redirect failure exposed credentials")
			}
		})
	}
}

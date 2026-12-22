package main

import (
	"net/http"
	"net/url"
	"reflect"
	"testing"
)

func TestParseSlackMediaTarget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		segment   string
		queryFile string
		wantTS    string
		wantIndex int
		wantOK    bool
	}{
		{"plain", "1700000002.000002", "", "1700000002.000002", 0, true},
		{"suffix-zero", "1700000002.000002:file:0", "", "1700000002.000002", 0, true},
		{"suffix-two", "1700000002.000002:file:2", "", "1700000002.000002", 2, true},
		{"query-one", "1700000002.000002", "1", "1700000002.000002", 1, true},
		{"query-zero", "1700000002.000002", "0", "1700000002.000002", 0, true},
		{"negative-suffix", "1700000002.000002:file:-1", "", "", 0, false},
		{"negative-query", "1700000002.000002", "-1", "", 0, false},
		{"non-numeric-suffix", "1700000002.000002:file:x", "", "", 0, false},
		{"non-numeric-query", "1700000002.000002", "x", "", 0, false},
		{"empty-suffix", "1700000002.000002:file:", "", "", 0, false},
		{"malformed-ts-suffix", "not-a-ts:file:1", "", "", 0, false},
		{"malformed-ts-query", "not-a-ts", "1", "", 0, false},
		{"malformed-ts-plain", "not-a-ts", "", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, index, ok := parseSlackMediaTarget(tc.segment, tc.queryFile)
			if ok != tc.wantOK || (ok && (ts != tc.wantTS || index != tc.wantIndex)) {
				t.Fatalf("parseSlackMediaTarget(%q, %q) = %q, %d, %v", tc.segment, tc.queryFile, ts, index, ok)
			}
		})
	}
}

func TestSlackMultiFileMessageRowsAndDownloads(t *testing.T) {
	h, f := newWorkspaceIconHub(t)
	f.historyBody = `{"ok":true,"messages":[{"ts":"1700000002.000002","files":[{"name":"first.png","mimetype":"image/png","size":13,"url_private_download":"https://files.slack.com/first.png"},{"name":"second.png","mimetype":"image/png","size":17,"url_private_download":"https://files.slack.com/second.png"}]}]}`
	f.imageBody = "fixture-image"
	f.imageType = "image/png"
	f.imageAuth = "Bearer fixture-token-a"
	f.imageCookie = "d=fixture-cookie-override"
	rows := decodeRows(t, request(h, http.MethodGet, "messages?chat="+url.QueryEscape(slackChat), ""))
	if len(rows) != 1 {
		t.Fatal("multi-file message missing")
	}
	row := rows[0]
	if row["MediaType"] != "image" || row["MimeType"] != "image/png" || row["Filename"] != "first.png" || row["MediaSize"] != float64(13) {
		t.Fatal("first-file metadata missing")
	}
	files, ok := row["files"].([]any)
	if !ok || len(files) != 2 {
		t.Fatalf("files list mismatch: %#v", row["files"])
	}
	first, ok := files[0].(map[string]any)
	if !ok || first["index"] != float64(0) || first["media_type"] != "image" || first["mime_type"] != "image/png" || first["filename"] != "first.png" || first["size"] != float64(13) {
		t.Fatalf("first file entry mismatch: %#v", files[0])
	}
	second, ok := files[1].(map[string]any)
	if !ok || second["index"] != float64(1) || second["media_type"] != "image" || second["mime_type"] != "image/png" || second["filename"] != "second.png" || second["size"] != float64(17) {
		t.Fatalf("second file entry mismatch: %#v", files[1])
	}
	f.mu.Lock()
	historyCalls := f.calls[historyMethod]
	f.mu.Unlock()
	mediaPath := "media/" + url.PathEscape(slackChat) + "/1700000002.000002"
	w := request(h, http.MethodGet, mediaPath, "")
	if w.Code != http.StatusOK || w.Body.String() != "fixture-image" || w.Header().Get("Content-Disposition") != `attachment; filename=first.png` {
		t.Fatalf("first file download mismatch: status %d filename %q", w.Code, w.Header().Get("Content-Disposition"))
	}
	w = request(h, http.MethodGet, mediaPath+"%3Afile%3A1", "")
	if w.Code != http.StatusOK || w.Body.String() != "fixture-image" || w.Header().Get("Content-Disposition") != `attachment; filename=second.png` {
		t.Fatalf("second file download mismatch: status %d filename %q", w.Code, w.Header().Get("Content-Disposition"))
	}
	w = request(h, http.MethodGet, mediaPath+"?file=1", "")
	if w.Code != http.StatusOK || w.Body.String() != "fixture-image" || w.Header().Get("Content-Disposition") != `attachment; filename=second.png` {
		t.Fatalf("query second file download mismatch: status %d filename %q", w.Code, w.Header().Get("Content-Disposition"))
	}
	if w := request(h, http.MethodGet, mediaPath+"%3Afile%3A2", ""); w.Code != http.StatusNotFound {
		t.Fatalf("out-of-range file index accepted: status %d", w.Code)
	}
	f.mu.Lock()
	after, paths := f.calls[historyMethod], append([]string(nil), f.imagePaths...)
	f.mu.Unlock()
	if after != historyCalls {
		t.Fatalf("media downloads triggered extra history calls: %d -> %d", historyCalls, after)
	}
	if !reflect.DeepEqual(paths, []string{"/first.png", "/second.png", "/second.png"}) {
		t.Fatalf("unexpected downloads: %#v", paths)
	}
	other, single := newWorkspaceIconHub(t)
	single.historyBody = `{"ok":true,"messages":[{"ts":"1700000002.000002","files":[{"name":"only.png","mimetype":"image/png","size":5,"url_private_download":"https://files.slack.com/only.png"}]}]}`
	singleRows := decodeRows(t, request(other, http.MethodGet, "messages?chat="+url.QueryEscape(slackChat), ""))
	if len(singleRows) != 1 || singleRows[0]["files"] != nil {
		t.Fatal("single-file message emitted a files list")
	}
}

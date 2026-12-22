package main

import (
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"
	"testing"
)

func TestBuildVersion(t *testing.T) {
	commit := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name   string
		info   *debug.BuildInfo
		commit string
		dirty  bool
	}{
		{"missing", nil, "", true},
		{"unstamped", &debug.BuildInfo{}, "", true},
		{"clean", &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: commit}, {Key: "vcs.modified", Value: "false"}}}, commit, false},
		{"dirty", &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: commit}, {Key: "vcs.modified", Value: "true"}}}, commit, true},
		{"missing dirty stamp", &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: commit}}}, commit, true},
		{"invalid revision", &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "main"}}}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, dirty := buildVersion(tc.info)
			if got != tc.commit || dirty != tc.dirty {
				t.Fatalf("buildVersion = %q, %v; want %q, %v", got, dirty, tc.commit, tc.dirty)
			}
		})
	}
}

func TestVersionRoute(t *testing.T) {
	h := newHub(testKey)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/version", nil))
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodGet || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("version method response = %d, %v", w.Code, w.Header())
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/version", nil))
	if w.Code != http.StatusOK && w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unauthenticated version = %d", w.Code)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("version must not be cached")
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/wazig/chats", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("private route = %d", w.Code)
	}
}

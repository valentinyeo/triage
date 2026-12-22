package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func signalStatus(h *hub, method string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, "/signal-status", nil))
	return w
}

func TestSignalStatusRoute(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(*signalFixture)
		status int
		body   string
	}{
		{"linked", func(*signalFixture) {}, 200, "{\"signal\":\"linked\"}\n"},
		{"unlinked", func(f *signalFixture) {
			f.mu.Lock()
			f.linked = false
			f.mu.Unlock()
		}, 200, "{\"signal\":\"unlinked\"}\n"},
		{"down", func(f *signalFixture) {
			f.mu.Lock()
			f.down = true
			f.mu.Unlock()
		}, 503, "{\"signal\":\"unreachable\"}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f := newSignalFixtureHub(t)
			tc.setup(f)
			w := signalStatus(h, http.MethodGet)
			if w.Code != tc.status || w.Body.String() != tc.body || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("signal status = %d %q", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), signalFixtureAccount) || f.count("startLink") != 0 {
				t.Fatal("signal status leaked the account or started a link")
			}
		})
	}
}

func TestSignalStatusDisabledAndMethod(t *testing.T) {
	h := newHub(testKey)
	if w := signalStatus(h, http.MethodGet); w.Code != 200 || w.Body.String() != "{\"signal\":\"disabled\"}\n" {
		t.Fatalf("disabled signal status = %d %q", w.Code, w.Body.String())
	}
	if w := signalStatus(h, http.MethodPost); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("signal status method = %d", w.Code)
	}
}

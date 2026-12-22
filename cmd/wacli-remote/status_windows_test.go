package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type statusTransport func(*http.Request) (*http.Response, error)

func (f statusTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func statusRead(t *testing.T, args []string, body string, httpStatus int, limit string) (int, bool, string, int, string) {
	t.Helper()
	oldDir, oldMirror, oldClient, oldStdout := wacliDir, mirror, client, os.Stdout
	t.Cleanup(func() {
		wacliDir, mirror, client, os.Stdout = oldDir, oldMirror, oldClient, oldStdout
	})
	wacliDir = t.TempDir()
	mirror = filepath.Join(wacliDir, "remote-media")
	if err := os.WriteFile(filepath.Join(wacliDir, "bridge-read.key"), []byte(" test-read-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cached := filepath.Join(mirror, "by-id", "status_broadcast", "M1.jpg")
	if err := os.MkdirAll(filepath.Dir(cached), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, []byte("cached"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	client = &http.Client{Transport: statusTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		params := url.Values{"account": {account}}
		if limit != "" {
			params.Set("limit", limit)
		}
		wantURL := bridge + "/v1/statuses?" + params.Encode()
		if r.Method != http.MethodGet || r.URL.String() != wantURL {
			t.Errorf("request = %s %s, want GET %s", r.Method, r.URL, wantURL)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-read-key" {
			t.Errorf("authorization = %q", got)
		}
		return &http.Response{StatusCode: httpStatus, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	out, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { out.Close() })
	os.Stdout = out
	code, ok := fastRead(args)
	os.Stdout = oldStdout
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(out)
	if err != nil {
		t.Fatal(err)
	}
	return code, ok, string(output), calls, cached
}

func TestStatusList(t *testing.T) {
	for _, tc := range []struct {
		name  string
		args  []string
		limit string
	}{
		{"default", []string{"--json", "--read-only", "status", "list"}, ""},
		{"custom", []string{"--json", "--read-only", "status", "list", "--limit", "17"}, "17"},
		{"flags_after_command", []string{"status", "list", "--limit", "9", "--json", "--read-only"}, "9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `[{"msg_id":"personal:M1","text":"photo","timestamp":9007199254740993,"local_path":"/vm/private.jpg"},{"msg_id":"M2","text":"uncached","local_path":"/vm/other.jpg"}]`
			code, ok, output, calls, cached := statusRead(t, tc.args, body, http.StatusOK, tc.limit)
			if code != 0 || !ok || calls != 1 {
				t.Fatalf("fastRead = (%d, %v), calls = %d; want (0, true), 1", code, ok, calls)
			}
			var got map[string]any
			dec := json.NewDecoder(strings.NewReader(output))
			dec.UseNumber()
			if err := dec.Decode(&got); err != nil {
				t.Fatalf("decode output %q: %v", output, err)
			}
			want := map[string]any{
				"success": true,
				"error":   nil,
				"data": map[string]any{"statuses": []any{
					map[string]any{"msg_id": "M1", "text": "photo", "timestamp": json.Number("9007199254740993"), "local_path": cached},
					map[string]any{"msg_id": "M2", "text": "uncached", "local_path": ""},
				}},
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("envelope = %#v, want %#v", got, want)
			}
			if !strings.HasSuffix(output, "\n") {
				t.Errorf("output is missing trailing newline: %q", output)
			}
		})
	}
}

func TestStatusParsing(t *testing.T) {
	for _, args := range [][]string{
		{"--json", "--read-only", "status"},
		{"--json", "--read-only", "status", "get"},
		{"--json", "--read-only", "status", "list", "--unknown"},
		{"--json", "--read-only", "status", "list", "--limit", "17", "extra"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			_, accepted, _, calls, _ := statusRead(t, []string{"--json", "--read-only", "status", "list"}, `[]`, http.StatusOK, "")
			if !accepted || calls != 1 {
				t.Fatal("valid status list rejected by parser")
			}
			code, ok, output, calls, _ := statusRead(t, args, `[]`, http.StatusOK, "")
			if code != 0 || ok || output != "" || calls != 0 {
				t.Fatalf("fastRead = (%d, %v), output = %q, calls = %d; want fallback without request", code, ok, output, calls)
			}
		})
	}
}

func TestStatusEmptyList(t *testing.T) {
	code, ok, output, calls, _ := statusRead(t, []string{"--json", "--read-only", "status", "list"}, `[]`, http.StatusOK, "")
	if code != 0 || !ok || calls != 1 {
		t.Fatalf("fastRead = (%d, %v), calls = %d", code, ok, calls)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(output), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"success": true, "error": nil, "data": map[string]any{"statuses": []any{}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("envelope = %#v, want %#v", got, want)
	}
}

func TestStatusFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		code int
	}{
		{"http_error", `[]`, http.StatusBadGateway},
		{"invalid_json", `[`, http.StatusOK},
		{"wrong_shape", `{"statuses":[]}`, http.StatusOK},
		{"null_array", `null`, http.StatusOK},
		{"null_row", `[null]`, http.StatusOK},
		{"missing_id", `[{}]`, http.StatusOK},
		{"invalid_id", `[{"msg_id":1}]`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, ok, output, calls, _ := statusRead(t, []string{"--json", "--read-only", "status", "list"}, tc.body, tc.code, "")
			if code != 0 || ok || output != "" || calls != 1 {
				t.Fatalf("fastRead = (%d, %v), output = %q, calls = %d; want fallback", code, ok, output, calls)
			}
		})
	}
}

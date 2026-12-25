package main

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"testing"
)

const testCohereKey = "test-cohere-key-00000000000000000000000000000000"

type cohereCall struct {
	auth        string
	contentType string
	accept      string
	model       string
	language    string
	mode        string
	filename    string
	fileType    string
	audio       []byte
}

func newTranscribeHub(t *testing.T, upstream http.HandlerFunc) *hub {
	t.Helper()
	h := newHub(testKey)
	if upstream != nil {
		srv := httptest.NewServer(upstream)
		t.Cleanup(srv.Close)
		h.cohereURL = srv.URL
		h.cohereClient = srv.Client()
		h.cohereKey = testCohereKey
	}
	return h
}

func transcribeMultipart(t *testing.T, fields map[string]string, filename, contentType string, audio []byte) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for name, value := range fields {
		if mw.WriteField(name, value) != nil {
			t.Fatal("form field")
		}
	}
	if audio != nil {
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", `form-data; name="file"; filename="`+filename+`"`)
		header.Set("Content-Type", contentType)
		part, err := mw.CreatePart(header)
		if err != nil {
			t.Fatal("form part")
		}
		if _, err := part.Write(audio); err != nil {
			t.Fatal("form write")
		}
	}
	if mw.Close() != nil {
		t.Fatal("form close")
	}
	return &body, mw.FormDataContentType()
}

func transcribePost(h *hub, contentType string, body io.Reader) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/v1/wazig/transcribe", body)
	r.Header.Set("Authorization", "Bearer "+testKey)
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func transcribeStatusGet(h *hub, authed bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/v1/wazig/transcribe/status", nil)
	if authed {
		r.Header.Set("Authorization", "Bearer "+testKey)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func parseCohereCall(r *http.Request) (cohereCall, error) {
	call := cohereCall{auth: r.Header.Get("Authorization"), contentType: r.Header.Get("Content-Type"), accept: r.Header.Get("Accept")}
	mediaType, params, err := mime.ParseMediaType(call.contentType)
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return call, errors.New("bad content type")
	}
	reader := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, partErr := reader.NextPart()
		if partErr == io.EOF {
			break
		}
		if partErr != nil {
			return call, partErr
		}
		value, readErr := io.ReadAll(part)
		if readErr != nil {
			part.Close()
			return call, readErr
		}
		switch part.FormName() {
		case "model":
			call.model = string(value)
		case "language":
			call.language = string(value)
		case "transcript_mode":
			call.mode = string(value)
		case "file":
			call.filename = part.FileName()
			call.fileType = part.Header.Get("Content-Type")
			call.audio = value
		}
		part.Close()
	}
	return call, nil
}

func cohereUpstream(t *testing.T, calls chan<- cohereCall, status int, responseBody string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		call, err := parseCohereCall(r)
		if err != nil {
			t.Error("cohere request parse")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		calls <- call
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		io.WriteString(w, responseBody)
	}
}

func TestTranscribeStatus(t *testing.T) {
	unauthed := newHub(testKey)
	if w := transcribeStatusGet(unauthed, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("status unauthed = %d", w.Code)
	}
	disabled := newTranscribeHub(t, nil)
	w := transcribeStatusGet(disabled, true)
	if w.Code != http.StatusOK || w.Body.String() != "{\"enabled\":false,\"provider\":\"cohere\",\"model\":\"cohere-transcribe-2.0\"}\n" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status disabled = %d %q", w.Code, w.Body.String())
	}
	enabled := newTranscribeHub(t, func(http.ResponseWriter, *http.Request) {})
	w = transcribeStatusGet(enabled, true)
	if w.Code != http.StatusOK || w.Body.String() != "{\"enabled\":true,\"provider\":\"cohere\",\"model\":\"cohere-transcribe-2.0\"}\n" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status enabled = %d %q", w.Code, w.Body.String())
	}
}

func TestTranscribeAuthAndUnconfigured(t *testing.T) {
	body, contentType := transcribeMultipart(t, nil, "voice.wav", "audio/wav", []byte("audio"))
	h := newTranscribeHub(t, func(http.ResponseWriter, *http.Request) {})
	r := httptest.NewRequest(http.MethodPost, "/v1/wazig/transcribe", bytes.NewReader(body.Bytes()))
	r.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("transcribe unauthed = %d", w.Code)
	}
	disabled := newTranscribeHub(t, nil)
	body, contentType = transcribeMultipart(t, nil, "voice.wav", "audio/wav", []byte("audio"))
	w = transcribePost(disabled, contentType, body)
	if w.Code != http.StatusServiceUnavailable || w.Body.String() != "{\"error\":\"transcription unavailable\"}\n" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("transcribe unconfigured = %d %q", w.Code, w.Body.String())
	}
}

func TestTranscribeForwardDefault(t *testing.T) {
	calls := make(chan cohereCall, 1)
	h := newTranscribeHub(t, cohereUpstream(t, calls, http.StatusOK, `{"text":"hello world"}`))
	audio := []byte("RIFF-fake-wave-bytes")
	body, contentType := transcribeMultipart(t, nil, "voice.wav", "audio/wav", audio)
	w := transcribePost(h, contentType, body)
	if w.Code != http.StatusOK || w.Body.String() != `{"text":"hello world"}` || w.Header().Get("Content-Type") != "application/json; charset=utf-8" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("transcribe default = %d %q %q", w.Code, w.Body.String(), w.Header().Get("Content-Type"))
	}
	call := <-calls
	if call.auth != "Bearer "+testCohereKey {
		t.Fatal("cohere credential mismatch")
	}
	if call.accept != "application/json" || call.model != defaultCohereTranscribeModel || call.language != "auto" || call.mode != "clean" {
		t.Fatalf("cohere defaults = auth:%q accept:%q model:%q language:%q mode:%q", call.auth, call.accept, call.model, call.language, call.mode)
	}
	if call.filename != "voice.wav" || call.fileType != "audio/wav" || !bytes.Equal(call.audio, audio) {
		t.Fatalf("cohere file = filename:%q type:%q bytes:%d", call.filename, call.fileType, len(call.audio))
	}
}

func TestTranscribeForwardCustomParameters(t *testing.T) {
	calls := make(chan cohereCall, 1)
	h := newTranscribeHub(t, cohereUpstream(t, calls, http.StatusOK, `{"text":"hallo"}`))
	fields := map[string]string{"language": "de", "model": "cohere-transcribe-2.0-nano", "transcript_mode": "raw"}
	body, contentType := transcribeMultipart(t, fields, "note.ogg", "audio/ogg", []byte("ogg-bytes"))
	w := transcribePost(h, contentType, body)
	if w.Code != http.StatusOK || w.Body.String() != `{"text":"hallo"}` {
		t.Fatalf("transcribe custom = %d %q", w.Code, w.Body.String())
	}
	call := <-calls
	if call.model != "cohere-transcribe-2.0-nano" || call.language != "de" || call.mode != "raw" {
		t.Fatalf("cohere custom = model:%q language:%q mode:%q", call.model, call.language, call.mode)
	}
	if call.filename != "note.ogg" || call.fileType != "audio/ogg" || string(call.audio) != "ogg-bytes" {
		t.Fatalf("cohere custom file = filename:%q type:%q bytes:%q", call.filename, call.fileType, string(call.audio))
	}
}

func TestTranscribeValidation(t *testing.T) {
	cases := []struct {
		name     string
		fields   map[string]string
		filename string
		audio    []byte
		code     string
	}{
		{"missing file", nil, "", nil, "missing file"},
		{"invalid model", map[string]string{"model": "cohere-transcribe-3.0"}, "voice.wav", []byte("audio"), "invalid model"},
		{"invalid language", map[string]string{"language": "fr"}, "voice.wav", []byte("audio"), "invalid language"},
		{"invalid transcript mode", map[string]string{"transcript_mode": "verbatim"}, "voice.wav", []byte("audio"), "invalid transcript_mode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := make(chan cohereCall, 1)
			h := newTranscribeHub(t, cohereUpstream(t, calls, http.StatusOK, `{"text":"unused"}`))
			body, contentType := transcribeMultipart(t, tc.fields, tc.filename, "audio/wav", tc.audio)
			w := transcribePost(h, contentType, body)
			if w.Code != http.StatusBadRequest || w.Body.String() != "{\"error\":\""+tc.code+"\"}\n" || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("transcribe validation = %d %q", w.Code, w.Body.String())
			}
			if len(calls) != 0 {
				t.Fatal("validation reached cohere")
			}
		})
	}
}

func TestTranscribeRejectsNonMultipart(t *testing.T) {
	calls := make(chan cohereCall, 1)
	h := newTranscribeHub(t, cohereUpstream(t, calls, http.StatusOK, `{"text":"unused"}`))
	w := transcribePost(h, "application/json", bytes.NewReader([]byte(`{"audio":"x"}`)))
	if w.Code != http.StatusBadRequest || w.Body.String() != "{\"error\":\"invalid multipart form\"}\n" {
		t.Fatalf("transcribe non multipart = %d %q", w.Code, w.Body.String())
	}
	if len(calls) != 0 {
		t.Fatal("non multipart reached cohere")
	}
}

func TestTranscribeRejectsOversizedUpload(t *testing.T) {
	calls := make(chan cohereCall, 1)
	h := newTranscribeHub(t, cohereUpstream(t, calls, http.StatusOK, `{"text":"unused"}`))
	body := bytes.NewReader(bytes.Repeat([]byte("a"), maxTranscribeBodyBytes+1))
	w := transcribePost(h, "multipart/form-data; boundary=oversized", body)
	if w.Code != http.StatusRequestEntityTooLarge || w.Body.String() != "{\"error\":\"upload exceeds 25 MB\"}\n" {
		t.Fatalf("transcribe oversized = %d %q", w.Code, w.Body.String())
	}
	if len(calls) != 0 {
		t.Fatal("oversized upload reached cohere")
	}
}

func TestTranscribeRelaysUpstreamError(t *testing.T) {
	calls := make(chan cohereCall, 1)
	h := newTranscribeHub(t, cohereUpstream(t, calls, http.StatusTooManyRequests, `{"message":"rate limited"}`))
	body, contentType := transcribeMultipart(t, nil, "voice.wav", "audio/wav", []byte("audio"))
	w := transcribePost(h, contentType, body)
	if w.Code != http.StatusTooManyRequests || w.Body.String() != `{"message":"rate limited"}` || w.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("transcribe upstream error = %d %q", w.Code, w.Body.String())
	}
	if len(calls) != 1 {
		t.Fatal("upstream error test missed cohere call")
	}
}

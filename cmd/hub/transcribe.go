package main

import (
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"
)

const (
	defaultCohereTranscribeURL   = "https://api.cohere.com/v2/audio/transcriptions"
	defaultCohereTranscribeModel = "cohere-transcribe-2.0"
	maxTranscribeBodyBytes       = 25 << 20
	maxTranscribeResponseBytes   = 4 << 20
	maxTranscribeFieldBytes      = 256
)

var (
	transcribeModels    = map[string]bool{"cohere-transcribe-2.0": true, "cohere-transcribe-2.0-nano": true}
	transcribeLanguages = map[string]bool{"auto": true, "en": true, "de": true}
	transcribeModes     = map[string]bool{"clean": true, "raw": true}
)

type transcribeStatus struct {
	Enabled  bool   `json:"enabled"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

func (h *hub) cohereEndpoint() string {
	if h.cohereURL != "" {
		return h.cohereURL
	}
	return defaultCohereTranscribeURL
}

func (h *hub) cohereHTTPClient() *http.Client {
	if h.cohereClient != nil {
		return h.cohereClient
	}
	return &http.Client{Timeout: 120 * time.Second}
}

func (h *hub) serveTranscribeStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, transcribeStatus{Enabled: h.cohereKey != "", Provider: "cohere", Model: defaultCohereTranscribeModel})
}

func escapeTranscribeFilename(name string) string {
	cleaned := strings.NewReplacer("\r", "", "\n", "", "\\", "\\\\", `"`, `\"`).Replace(name)
	if cleaned == "" {
		return "audio.wav"
	}
	return cleaned
}

func readTranscribeField(r io.Reader) string {
	b, err := io.ReadAll(io.LimitReader(r, maxTranscribeFieldBytes+1))
	if err != nil || len(b) > maxTranscribeFieldBytes {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (h *hub) serveTranscribe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.cohereKey == "" {
		fail(w, http.StatusServiceUnavailable, "transcription unavailable")
		return
	}
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		fail(w, http.StatusBadRequest, "invalid multipart form")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxTranscribeBodyBytes+1))
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid multipart form")
		return
	}
	if len(raw) > maxTranscribeBodyBytes {
		fail(w, http.StatusRequestEntityTooLarge, "upload exceeds 25 MB")
		return
	}
	reader := multipart.NewReader(bytes.NewReader(raw), params["boundary"])
	var fileBytes []byte
	filename := ""
	fileType := ""
	language := ""
	model := ""
	transcriptMode := ""
	for {
		part, partErr := reader.NextPart()
		if partErr == io.EOF {
			break
		}
		if partErr != nil {
			fail(w, http.StatusBadRequest, "invalid multipart form")
			return
		}
		switch part.FormName() {
		case "file":
			data, readErr := io.ReadAll(part)
			if readErr != nil {
				part.Close()
				fail(w, http.StatusBadRequest, "invalid multipart form")
				return
			}
			fileBytes = data
			filename = part.FileName()
			fileType = part.Header.Get("Content-Type")
		case "language":
			language = readTranscribeField(part)
		case "model":
			model = readTranscribeField(part)
		case "transcript_mode":
			transcriptMode = readTranscribeField(part)
		}
		part.Close()
	}
	if len(fileBytes) == 0 {
		fail(w, http.StatusBadRequest, "missing file")
		return
	}
	if filename == "" {
		filename = "audio.wav"
	}
	if fileType == "" {
		fileType = "application/octet-stream"
	}
	if language == "" {
		language = "auto"
	}
	if !transcribeLanguages[language] {
		fail(w, http.StatusBadRequest, "invalid language")
		return
	}
	if model == "" {
		model = defaultCohereTranscribeModel
	}
	if !transcribeModels[model] {
		fail(w, http.StatusBadRequest, "invalid model")
		return
	}
	if transcriptMode == "" {
		transcriptMode = "clean"
	}
	if !transcribeModes[transcriptMode] {
		fail(w, http.StatusBadRequest, "invalid transcript_mode")
		return
	}
	var outgoing bytes.Buffer
	mw := multipart.NewWriter(&outgoing)
	for _, field := range [][2]string{{"model", model}, {"language", language}, {"transcript_mode", transcriptMode}} {
		if writeErr := mw.WriteField(field[0], field[1]); writeErr != nil {
			fail(w, http.StatusBadGateway, "cohere unavailable")
			return
		}
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="file"; filename="`+escapeTranscribeFilename(filename)+`"`)
	header.Set("Content-Type", fileType)
	part, err := mw.CreatePart(header)
	if err != nil {
		fail(w, http.StatusBadGateway, "cohere unavailable")
		return
	}
	if _, err := part.Write(fileBytes); err != nil {
		fail(w, http.StatusBadGateway, "cohere unavailable")
		return
	}
	if err := mw.Close(); err != nil {
		fail(w, http.StatusBadGateway, "cohere unavailable")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, h.cohereEndpoint(), &outgoing)
	if err != nil {
		fail(w, http.StatusBadGateway, "cohere unavailable")
		return
	}
	req.Header.Set("Authorization", "Bearer "+h.cohereKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	resp, err := h.cohereHTTPClient().Do(req)
	if err != nil {
		fail(w, http.StatusBadGateway, "cohere unavailable")
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTranscribeResponseBytes))
	if err != nil {
		fail(w, http.StatusBadGateway, "cohere unavailable")
		return
	}
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(resp.StatusCode)
	w.Write(body)
}

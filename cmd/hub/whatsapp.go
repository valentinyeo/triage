package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httputil"
	"strings"
)

func sanitizeWAHeaders(headers http.Header) {
	for _, name := range []string{"Accept-Encoding", "CF-Connecting-IP", "CF-Ray", "CF-IPCountry", "CF-Visitor", "CDN-Loop", "X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Host", "X-Real-IP", "True-Client-IP"} {
		headers.Del(name)
	}
	headers.Set("User-Agent", "triage-hub")
}

func (h *hub) waRequest(ctx context.Context, method, path, query string, body io.Reader, headers http.Header) (*http.Response, error) {
	u := *h.waURL
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/" + path
	u.RawPath = ""
	u.RawQuery = query
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if headers != nil {
		req.Header = headers.Clone()
	}
	sanitizeWAHeaders(req.Header)
	req.Header.Set("Authorization", "Bearer "+h.waKey)
	return h.waClient.Do(req)
}

func (h *hub) proxyWA(w http.ResponseWriter, r *http.Request, path, chat string) {
	if h.waURL == nil {
		fail(w, http.StatusNotFound, "WhatsApp disabled")
		return
	}
	account := ""
	if (r.Method == http.MethodPost && path != "archive-batch") || (r.Method == http.MethodGet && path == "messages") {
		var ok bool
		account, chat, ok = strings.Cut(chat, ":")
		if !ok || account == "" || chat == "" {
			fail(w, http.StatusBadRequest, "account-prefixed chat required")
			return
		}
		if r.Method == http.MethodPost {
			var body bytes.Buffer
			if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
				_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
				if err != nil {
					fail(w, http.StatusBadRequest, "invalid multipart form")
					return
				}
				reader := multipart.NewReader(r.Body, params["boundary"])
				writer := multipart.NewWriter(&body)
				hasAccount := false
				for {
					part, err := reader.NextRawPart()
					if err == io.EOF {
						break
					}
					if err != nil {
						fail(w, http.StatusBadRequest, "invalid multipart form")
						return
					}
					out, err := writer.CreatePart(part.Header)
					if err == nil {
						switch part.FormName() {
						case "account":
							hasAccount = true
							_, err = io.WriteString(out, account)
						case "chat":
							_, err = io.WriteString(out, chat)
						default:
							_, err = io.Copy(out, part)
						}
					}
					if closeErr := part.Close(); err != nil || closeErr != nil {
						fail(w, http.StatusBadRequest, "invalid multipart form")
						return
					}
				}
				if !hasAccount {
					if writer.WriteField("account", account) != nil {
						fail(w, http.StatusBadRequest, "invalid multipart form")
						return
					}
				}
				if writer.Close() != nil {
					fail(w, http.StatusBadRequest, "invalid multipart form")
					return
				}
				r.Header.Set("Content-Type", writer.FormDataContentType())
			} else {
				var fields map[string]json.RawMessage
				if json.NewDecoder(r.Body).Decode(&fields) != nil || fields == nil {
					fail(w, http.StatusBadRequest, "invalid json")
					return
				}
				fields["account"], _ = json.Marshal(account)
				fields["chat"], _ = json.Marshal(chat)
				if json.NewEncoder(&body).Encode(fields) != nil {
					fail(w, http.StatusBadRequest, "invalid json")
					return
				}
			}
			r.Body = io.NopCloser(&body)
			r.ContentLength = int64(body.Len())
			r.Header.Del("Content-Length")
		} else {
			q := r.URL.Query()
			q.Set("account", account)
			q.Set("chat", chat)
			r.URL.RawQuery = q.Encode()
		}
	}
	if strings.HasPrefix(path, "media/") || strings.HasPrefix(path, "avatar/") {
		parts := strings.Split(path, "/")
		if (parts[0] == "media" && len(parts) == 3) || (parts[0] == "avatar" && len(parts) == 2) {
			account, chat, ok := strings.Cut(parts[1], ":")
			if !ok || account == "" || chat == "" {
				fail(w, http.StatusBadRequest, "account-prefixed chat required")
				return
			}
			parts = append(parts[:1], append([]string{account, chat}, parts[2:]...)...)
		}
		if parts[0] == "media" && len(parts) == 4 {
			if strings.HasSuffix(parts[2], "@newsletter") {
				fail(w, http.StatusGone, "WhatsApp Channel media unavailable")
				return
			}
			parts[3] = strings.TrimPrefix(parts[3], parts[1]+":")
		}
		path = strings.Join(parts, "/")
	}
	proxy := &httputil.ReverseProxy{
		Transport: h.waClient.Transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(h.waURL)
			p.Out.URL.Path = strings.TrimRight(h.waURL.Path, "/") + "/v1/" + path
			p.Out.URL.RawPath = ""
			sanitizeWAHeaders(p.Out.Header)
			p.Out.Header.Set("Authorization", "Bearer "+h.waKey)
			p.Out.Header.Del("Cookie")
		},
		ModifyResponse: func(resp *http.Response) error {
			if r.Method != http.MethodGet || path != "messages" || resp.StatusCode != http.StatusOK {
				return nil
			}
			defer resp.Body.Close()
			var rows []map[string]json.RawMessage
			if json.NewDecoder(resp.Body).Decode(&rows) != nil {
				return errors.New("WhatsApp messages unavailable")
			}
			for _, row := range rows {
				for _, field := range []string{"ChatJID", "MsgID", "ReactionToID"} {
					var id string
					if json.Unmarshal(row[field], &id) == nil && id != "" && !strings.Contains(id, ":") {
						row[field], _ = json.Marshal(account + ":" + id)
					}
				}
			}
			body, err := json.Marshal(rows)
			if err != nil {
				return errors.New("WhatsApp messages unavailable")
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			resp.Header.Del("Content-Length")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			fail(w, http.StatusBadGateway, "WhatsApp unavailable")
		},
	}
	proxy.ServeHTTP(w, r)
}

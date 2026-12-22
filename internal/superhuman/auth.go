package superhuman

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	DefaultURL           = "https://mcp.mail.superhuman.com/mcp"
	DefaultIssuer        = "https://mcp.auth.mail.superhuman.com"
	DefaultTokenEndpoint = "https://mcp.auth.mail.superhuman.com/oauth2/token"
	refreshSkew          = 60 * time.Second
	millisCutoff         = 1e12
)

var ErrNoLogin = errors.New("superhuman: no Superhuman login in the Claude credentials file; sign in to Superhuman from any Claude Code session")

type TokenSource interface {
	Token(ctx context.Context) (string, error)
	Refresh(ctx context.Context, stale string) (string, error)
}

type StaticToken string

func (s StaticToken) Token(context.Context) (string, error) { return string(s), nil }

func (s StaticToken) Refresh(context.Context, string) (string, error) {
	return "", errors.New("superhuman: SUPERHUMAN_ACCESS_TOKEN was rejected and cannot be refreshed")
}

type FileAuth struct {
	Path string
	HTTP *http.Client
	Now  func() time.Time

	mu      sync.Mutex
	secrets []string
}

type entry struct {
	AccessToken    string          `json:"accessToken"`
	RefreshToken   string          `json:"refreshToken"`
	ExpiresAt      float64         `json:"expiresAt"`
	ClientID       string          `json:"clientId"`
	ServerName     string          `json:"serverName"`
	ServerURL      string          `json:"serverUrl"`
	Issuer         string          `json:"issuer"`
	DiscoveryState json.RawMessage `json:"discoveryState"`
}

type credFile struct {
	top   map[string]json.RawMessage
	oauth map[string]json.RawMessage
	key   string
	raw   map[string]json.RawMessage
	entry entry
}

func DefaultCredentialsPath() string {
	if p := os.Getenv("SUPERHUMAN_CREDENTIALS_PATH"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", ".credentials.json")
}

func (a *FileAuth) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *FileAuth) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (a *FileAuth) remember(tokens ...string) {
	for _, t := range tokens {
		if t != "" {
			a.secrets = append(a.secrets, t)
		}
	}
}

func (a *FileAuth) Secrets() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.secrets...)
}

func (a *FileAuth) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cf, err := readCreds(a.Path)
	if err != nil {
		return "", err
	}
	a.remember(cf.entry.AccessToken, cf.entry.RefreshToken)
	if !a.expiring(cf.entry) {
		return cf.entry.AccessToken, nil
	}
	return a.refreshLocked(ctx, cf.entry.AccessToken)
}

func (a *FileAuth) Refresh(ctx context.Context, stale string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.refreshLocked(ctx, stale)
}

func (a *FileAuth) expiring(e entry) bool {
	if e.AccessToken == "" {
		return true
	}
	if e.ExpiresAt == 0 {
		return false
	}
	return expiryTime(e.ExpiresAt).Before(a.now().Add(refreshSkew))
}

func expiryTime(v float64) time.Time {
	if v > millisCutoff {
		return time.UnixMilli(int64(v))
	}
	return time.Unix(int64(v), 0)
}

func (a *FileAuth) refreshLocked(ctx context.Context, stale string) (string, error) {
	cf, err := readCreds(a.Path)
	if err != nil {
		return "", err
	}
	a.remember(cf.entry.AccessToken, cf.entry.RefreshToken)
	if cf.entry.AccessToken != "" && cf.entry.AccessToken != stale && !a.expiring(cf.entry) {
		return cf.entry.AccessToken, nil
	}
	if cf.entry.RefreshToken == "" || cf.entry.ClientID == "" {
		return "", errors.New("superhuman: login expired and has no refresh token; sign in to Superhuman again from Claude Code")
	}
	tok, err := a.exchange(ctx, cf.entry)
	if err != nil {
		again, rerr := readCreds(a.Path)
		if rerr == nil && again.entry.AccessToken != stale && again.entry.AccessToken != "" && !a.expiring(again.entry) {
			a.remember(again.entry.AccessToken, again.entry.RefreshToken)
			return again.entry.AccessToken, nil
		}
		return "", err
	}
	a.remember(tok.AccessToken, tok.RefreshToken)
	if err := a.writeBack(cf.key, tok); err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

type tokenResponse struct {
	AccessToken  string  `json:"access_token"`
	RefreshToken string  `json:"refresh_token"`
	ExpiresIn    float64 `json:"expires_in"`
	Error        string  `json:"error"`
}

func (a *FileAuth) exchange(ctx context.Context, e entry) (tokenResponse, error) {
	endpoint := a.tokenEndpoint(ctx, e)
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {e.RefreshToken},
		"client_id":     {e.ClientID},
	}
	if e.ServerURL != "" {
		form.Set("resource", e.ServerURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, errors.New("superhuman: build token refresh request failed")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := a.client().Do(req)
	if err != nil {
		return tokenResponse{}, fmt.Errorf("superhuman: token refresh request failed: %s", transportReason(err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var tok tokenResponse
	_ = json.Unmarshal(body, &tok)
	if resp.StatusCode != http.StatusOK {
		reason := safeWord(tok.Error)
		if reason == "" {
			reason = "no error code"
		}
		return tokenResponse{}, fmt.Errorf("superhuman: token refresh failed: HTTP %d (%s); sign in to Superhuman again from Claude Code if this repeats", resp.StatusCode, reason)
	}
	if tok.AccessToken == "" {
		return tokenResponse{}, errors.New("superhuman: token refresh returned no access token")
	}
	return tok, nil
}

func safeWord(s string) string {
	if len(s) > 40 {
		return ""
	}
	for _, r := range s {
		if !(r == '_' || r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return ""
		}
	}
	return s
}

func transportReason(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Timeout() {
			return "timeout"
		}
		return "network error"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return "network error"
}

func (a *FileAuth) tokenEndpoint(ctx context.Context, e entry) string {
	var ds map[string]any
	_ = json.Unmarshal(e.DiscoveryState, &ds)
	if ep := findString(ds, "token_endpoint"); ep != "" {
		return ep
	}
	var candidates []string
	if u := findString(ds, "authServerMetadataUrl"); u != "" {
		candidates = append(candidates, u)
	}
	for _, base := range []string{findString(ds, "authorizationServerUrl"), e.Issuer} {
		if base != "" {
			candidates = append(candidates, strings.TrimRight(base, "/")+"/.well-known/oauth-authorization-server")
		}
	}
	for _, u := range candidates {
		if ep := a.discover(ctx, u); ep != "" {
			return ep
		}
	}
	return DefaultTokenEndpoint
}

func findString(v any, key string) string {
	switch t := v.(type) {
	case map[string]any:
		if s, ok := t[key].(string); ok && s != "" {
			return s
		}
		for _, child := range t {
			if s := findString(child, key); s != "" {
				return s
			}
		}
	case []any:
		for _, child := range t {
			if s := findString(child, key); s != "" {
				return s
			}
		}
	}
	return ""
}

func (a *FileAuth) discover(ctx context.Context, metadataURL string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.client().Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var meta struct {
		TokenEndpoint string `json:"token_endpoint"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&meta) != nil {
		return ""
	}
	return meta.TokenEndpoint
}

func readCreds(path string) (*credFile, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoLogin
	}
	if err != nil {
		return nil, fmt.Errorf("superhuman: read credentials file: %w", err)
	}
	cf := &credFile{}
	if err := json.Unmarshal(data, &cf.top); err != nil {
		return nil, errors.New("superhuman: credentials file is not valid JSON")
	}
	if raw, ok := cf.top["mcpOAuth"]; ok {
		if err := json.Unmarshal(raw, &cf.oauth); err != nil {
			return nil, errors.New("superhuman: credentials mcpOAuth is not a JSON object")
		}
	}
	for k, raw := range cf.oauth {
		var e entry
		if json.Unmarshal(raw, &e) != nil {
			continue
		}
		if !strings.HasPrefix(k, "superhuman|") && e.ServerName != "superhuman" {
			continue
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			continue
		}
		if cf.key == "" || k < cf.key {
			cf.key, cf.raw, cf.entry = k, fields, e
		}
	}
	if cf.key == "" {
		return nil, ErrNoLogin
	}
	return cf, nil
}

func (a *FileAuth) writeBack(key string, tok tokenResponse) error {
	path, err := filepath.EvalSymlinks(a.Path)
	if err != nil {
		return errors.New("superhuman: resolve credentials path failed; new token not saved")
	}
	cf, err := readCreds(path)
	if err != nil {
		return errors.New("superhuman: credentials file changed and could not be re-read; new token not saved")
	}
	fields := cf.raw
	if cf.key != key {
		raw, ok := cf.oauth[key]
		if !ok || json.Unmarshal(raw, &fields) != nil {
			return errors.New("superhuman: Superhuman entry vanished from credentials file; new token not saved")
		}
	}
	expiresIn := tok.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	expiry := a.now().Add(time.Duration(expiresIn * float64(time.Second)))
	var oldExpiry float64
	_ = json.Unmarshal(fields["expiresAt"], &oldExpiry)
	var expiresAt any = expiry.UnixMilli()
	if oldExpiry != 0 && oldExpiry <= millisCutoff {
		expiresAt = expiry.Unix()
	}
	set := func(name string, v any) error {
		b, err := marshalNoEscape(v)
		if err != nil {
			return err
		}
		fields[name] = b
		return nil
	}
	if err := set("accessToken", tok.AccessToken); err != nil {
		return errors.New("superhuman: encode credentials failed")
	}
	if tok.RefreshToken != "" {
		if err := set("refreshToken", tok.RefreshToken); err != nil {
			return errors.New("superhuman: encode credentials failed")
		}
	}
	if err := set("expiresAt", expiresAt); err != nil {
		return errors.New("superhuman: encode credentials failed")
	}
	entryRaw, err := marshalNoEscape(fields)
	if err != nil {
		return errors.New("superhuman: encode credentials failed")
	}
	cf.oauth[key] = entryRaw
	oauthRaw, err := marshalNoEscape(cf.oauth)
	if err != nil {
		return errors.New("superhuman: encode credentials failed")
	}
	cf.top["mcpOAuth"] = oauthRaw
	out, err := marshalNoEscape(cf.top)
	if err != nil {
		return errors.New("superhuman: encode credentials failed")
	}
	return atomicWrite(path, out)
}

func marshalNoEscape(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func atomicWrite(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".credentials-*.tmp")
	if err != nil {
		return errors.New("superhuman: create temp credentials file failed; new token not saved")
	}
	name := tmp.Name()
	fail := func() error {
		tmp.Close()
		os.Remove(name)
		return errors.New("superhuman: write credentials file failed; new token not saved")
	}
	if err := tmp.Chmod(0o600); err != nil {
		return fail()
	}
	if _, err := tmp.Write(data); err != nil {
		return fail()
	}
	if err := tmp.Sync(); err != nil {
		return fail()
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return errors.New("superhuman: write credentials file failed; new token not saved")
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return errors.New("superhuman: replace credentials file failed; new token not saved")
	}
	return nil
}

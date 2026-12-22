package superhuman

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const ProtocolVersion = "2025-06-18"

type Client struct {
	URL        string
	HTTP       *http.Client
	Auth       TokenSource
	ClientName string
	Sleep      func(time.Duration)
	Attempts   int

	session     string
	nextID      int
	initialized bool
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

type Error struct {
	Op     string
	Status int
	Msg    string
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("superhuman %s: HTTP %d%s", e.Op, e.Status, suffix(e.Msg))
	}
	return fmt.Sprintf("superhuman %s: %s", e.Op, e.Msg)
}

func suffix(s string) string {
	if s == "" {
		return ""
	}
	return ": " + s
}

func FromEnv() *Client {
	var auth TokenSource
	if tok := os.Getenv("SUPERHUMAN_ACCESS_TOKEN"); tok != "" {
		auth = StaticToken(tok)
	} else {
		auth = &FileAuth{Path: DefaultCredentialsPath()}
	}
	return New(os.Getenv("SUPERHUMAN_MCP_URL"), auth)
}

func New(url string, auth TokenSource) *Client {
	if url == "" {
		url = DefaultURL
	}
	return &Client{URL: url, Auth: auth, ClientName: "triage-cli"}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 120 * time.Second}
}

func (c *Client) sleep(d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (c *Client) attempts() int {
	if c.Attempts > 0 {
		return c.Attempts
	}
	return 3
}

type secretHolder interface {
	Secrets() []string
}

func (s StaticToken) Secrets() []string { return []string{string(s)} }

func (c *Client) scrub(err error) error {
	if err == nil {
		return nil
	}
	holder, ok := c.Auth.(secretHolder)
	if !ok {
		return err
	}
	text := err.Error()
	clean := text
	for _, secret := range holder.Secrets() {
		if len(secret) >= 4 {
			clean = strings.ReplaceAll(clean, secret, "[redacted]")
		}
	}
	if clean == text {
		return err
	}
	return errors.New(clean)
}

func (c *Client) Initialize(ctx context.Context) error {
	return c.scrub(c.initialize(ctx))
}

func (c *Client) initialize(ctx context.Context) error {
	c.session = ""
	c.initialized = false
	_, err := c.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": c.ClientName, "version": "1"},
	}, true)
	if err != nil {
		return err
	}
	if _, err := c.post(ctx, "notifications/initialized", map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}, 0, true); err != nil {
		return err
	}
	c.initialized = true
	return nil
}

func (c *Client) ensureInit(ctx context.Context) error {
	if c.initialized {
		return nil
	}
	return c.initialize(ctx)
}

func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	tools, err := c.listTools(ctx)
	return tools, c.scrub(err)
}

func (c *Client) listTools(ctx context.Context) ([]Tool, error) {
	if err := c.ensureInit(ctx); err != nil {
		return nil, err
	}
	var tools []Tool
	cursor := ""
	for page := 0; page < 20; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.rpc(ctx, "tools/list", params, true)
		if err != nil {
			return nil, err
		}
		var res struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, &Error{Op: "tools/list", Msg: "unreadable result"}
		}
		tools = append(tools, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return tools, nil
}

func (c *Client) CallTool(ctx context.Context, name string, args map[string]any, idempotent bool) (json.RawMessage, error) {
	out, err := c.callTool(ctx, name, args, idempotent)
	return out, c.scrub(err)
}

func (c *Client) callTool(ctx context.Context, name string, args map[string]any, idempotent bool) (json.RawMessage, error) {
	if err := c.ensureInit(ctx); err != nil {
		return nil, err
	}
	if args == nil {
		args = map[string]any{}
	}
	raw, err := c.rpc(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, idempotent)
	if err != nil {
		return nil, err
	}
	return ToolResult(name, raw)
}

func ToolResult(name string, raw json.RawMessage) (json.RawMessage, error) {
	var res struct {
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		Content           []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, &Error{Op: name, Msg: "unreadable tool result"}
	}
	var text strings.Builder
	for _, part := range res.Content {
		if part.Type == "text" {
			text.WriteString(part.Text)
		}
	}
	if res.IsError {
		return nil, &Error{Op: name, Msg: "tool error" + suffix(clip(oneLine(text.String()), 300))}
	}
	if s := bytes.TrimSpace(res.StructuredContent); len(s) > 0 && !bytes.Equal(s, []byte("null")) {
		return s, nil
	}
	t := strings.TrimSpace(text.String())
	if json.Valid([]byte(t)) && t != "" {
		return json.RawMessage(t), nil
	}
	b, _ := json.Marshal(map[string]string{"text": text.String()})
	return b, nil
}

func (c *Client) rpc(ctx context.Context, method string, params any, idempotent bool) (json.RawMessage, error) {
	c.nextID++
	id := c.nextID
	body := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	msg, err := c.post(ctx, method, body, id, idempotent)
	if err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, &Error{Op: method, Msg: "no reply"}
	}
	if msg.Error != nil {
		return nil, &Error{Op: method, Msg: clip(oneLine(msg.Error.Message), 300)}
	}
	return msg.Result, nil
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type attemptError struct {
	status    int
	retryable bool
	err       error
}

func (c *Client) post(ctx context.Context, op string, body map[string]any, id int, idempotent bool) (*rpcMessage, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, &Error{Op: op, Msg: "encode request failed"}
	}
	token, err := c.Auth.Token(ctx)
	if err != nil {
		return nil, err
	}
	refreshed, reinit := false, false
	for attempt := 1; ; attempt++ {
		msg, aerr := c.once(ctx, op, payload, token, id)
		if aerr == nil {
			return msg, nil
		}
		switch {
		case aerr.status == http.StatusUnauthorized && !refreshed:
			refreshed = true
			token, err = c.Auth.Refresh(ctx, token)
			if err != nil {
				return nil, err
			}
			attempt--
			continue
		case aerr.status == http.StatusNotFound && c.session != "" && op != "initialize" && !reinit:
			reinit = true
			if err := c.initialize(ctx); err != nil {
				return nil, err
			}
			attempt--
			continue
		}
		retry := aerr.status == http.StatusTooManyRequests || (idempotent && aerr.retryable)
		if !retry || attempt >= c.attempts() || ctx.Err() != nil {
			return nil, aerr.err
		}
		c.sleep(time.Duration(attempt) * time.Second)
	}
}

func (c *Client) once(ctx context.Context, op string, payload []byte, token string, id int) (*rpcMessage, *attemptError) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(payload))
	if err != nil {
		return nil, &attemptError{err: &Error{Op: op, Msg: "build request failed"}}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", ProtocolVersion)
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, &attemptError{retryable: ctx.Err() == nil, err: &Error{Op: op, Msg: transportReason(err)}}
	}
	defer resp.Body.Close()
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
		c.session = s
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, &attemptError{
			status:    resp.StatusCode,
			retryable: resp.StatusCode >= 500,
			err:       &Error{Op: op, Status: resp.StatusCode, Msg: statusHint(resp.StatusCode)},
		}
	}
	if id == 0 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, nil
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	var msg *rpcMessage
	if mediaType == "text/event-stream" {
		msg, err = readSSE(resp.Body, id)
	} else {
		msg, err = readJSON(resp.Body, id)
	}
	if err != nil {
		return nil, &attemptError{retryable: true, err: &Error{Op: op, Msg: err.Error()}}
	}
	return msg, nil
}

func statusHint(code int) string {
	switch code {
	case http.StatusUnauthorized:
		return "login rejected; sign in to Superhuman again from Claude Code"
	case http.StatusTooManyRequests:
		return "rate limited"
	}
	return ""
}

func readJSON(r io.Reader, id int) (*rpcMessage, error) {
	data, err := io.ReadAll(io.LimitReader(r, 64<<20))
	if err != nil {
		return nil, errors.New("read response failed")
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, nil
	}
	if data[0] == '[' {
		var batch []rpcMessage
		if err := json.Unmarshal(data, &batch); err != nil {
			return nil, errors.New("unreadable JSON response")
		}
		for i := range batch {
			if idMatches(batch[i].ID, id) {
				return &batch[i], nil
			}
		}
		return nil, nil
	}
	var msg rpcMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return nil, errors.New("unreadable JSON response")
	}
	return &msg, nil
}

func readSSE(r io.Reader, id int) (*rpcMessage, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var data strings.Builder
	var found *rpcMessage
	flush := func() {
		if data.Len() == 0 {
			return
		}
		var msg rpcMessage
		if json.Unmarshal([]byte(data.String()), &msg) == nil && idMatches(msg.ID, id) {
			found = &msg
		}
		data.Reset()
	}
	for {
		line, err := br.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" && line != "" {
			flush()
		} else if strings.HasPrefix(trimmed, "data:") {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(trimmed, "data:"), " "))
		}
		if found != nil {
			return found, nil
		}
		if err == io.EOF {
			flush()
			return found, nil
		}
		if err != nil {
			return nil, errors.New("read event stream failed")
		}
	}
}

func idMatches(raw json.RawMessage, id int) bool {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	return s == strconv.Itoa(id)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

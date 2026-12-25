package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const apiBase = "https://slack.com/api/"

type Config struct {
	XOXD       string                    `json:"xoxd"`
	Workspaces map[string]WorkspaceToken `json:"workspaces"`
}

type WorkspaceToken struct {
	XOXC   string `json:"xoxc"`
	Team   string `json:"team"`
	URL    string `json:"url"`
	User   string `json:"user"`
	UserID string `json:"user_id"`
	XOXD   string `json:"xoxd,omitempty"`
}

func (c *Config) Cookie(ws WorkspaceToken) string {
	if ws.XOXD != "" {
		return ws.XOXD
	}
	return c.XOXD
}

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("Slack workspace metadata unavailable")
	}
	var metadata struct {
		Workspaces   map[string]WorkspaceToken `json:"workspaces"`
		CookieFields map[string]string         `json:"cookie_fields"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(b)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&metadata) != nil || decoder.Decode(&struct{}{}) != io.EOF || len(metadata.Workspaces) == 0 {
		return nil, fmt.Errorf("invalid Slack workspace metadata")
	}
	labels := []string{"XOXD"}
	ids := make([]string, 0, len(metadata.Workspaces))
	for id, ws := range metadata.Workspaces {
		if !validTeamID(id) || ws.XOXC != "" || ws.XOXD != "" {
			return nil, fmt.Errorf("invalid Slack workspace metadata")
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		labels = append(labels, "XOXC_"+id)
	}
	for _, id := range ids {
		if field, ok := metadata.CookieFields[id]; ok {
			if field != "XOXD_"+id {
				return nil, fmt.Errorf("invalid Slack cookie field")
			}
			labels = append(labels, field)
		}
	}
	for id := range metadata.CookieFields {
		if _, ok := metadata.Workspaces[id]; !ok {
			return nil, fmt.Errorf("unknown Slack cookie workspace")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("Slack secret helper unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	args := append([]string{"Slack Session Tokens Triage"}, labels...)
	out, err := exec.CommandContext(ctx, filepath.Join(home, ".local", "bin", "yeo-key"), args...).Output()
	if err != nil {
		return nil, fmt.Errorf("Slack session tokens unavailable from 1Password")
	}
	fields := make(map[string]string, len(labels))
	for _, line := range strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") {
		label, value, ok := strings.Cut(line, "=")
		if !ok || value == "" || strings.ContainsAny(value, "\r\n\x00") || fields[label] != "" {
			return nil, fmt.Errorf("invalid Slack secret helper response")
		}
		fields[label] = value
	}
	if len(fields) != len(labels) {
		return nil, fmt.Errorf("invalid Slack secret helper response")
	}
	for _, label := range labels {
		if fields[label] == "" {
			return nil, fmt.Errorf("missing Slack session token")
		}
	}
	cfg := &Config{XOXD: fields["XOXD"], Workspaces: metadata.Workspaces}
	for id, ws := range cfg.Workspaces {
		ws.XOXC = fields["XOXC_"+id]
		ws.XOXD = fields[metadata.CookieFields[id]]
		cfg.Workspaces[id] = ws
	}
	return cfg, nil
}

func validTeamID(id string) bool {
	if len(id) < 2 || id[0] != 'T' {
		return false
	}
	for _, c := range id[1:] {
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func (c *Config) FindTeamByHost(host string) (string, bool) {
	host = strings.ToLower(strings.TrimSuffix(host, "/"))
	for id, ws := range c.Workspaces {
		u := strings.ToLower(strings.TrimSuffix(ws.URL, "/"))
		if strings.Contains(u, host) {
			return id, true
		}
		if strings.EqualFold(ws.Team, host) {
			return id, true
		}
	}
	return "", false
}

type Client struct {
	cfg       *Config
	http      *http.Client
	userMu    sync.Mutex
	userCache map[string]string
}

func New(cfg *Config) *Client {
	return &Client{
		cfg:       cfg,
		http:      &http.Client{Timeout: 15 * time.Second},
		userCache: map[string]string{},
	}
}

func (c *Client) Config() *Config { return c.cfg }

func (c *Client) call(teamID, method string, form url.Values, out any) error {
	ws, ok := c.cfg.Workspaces[teamID]
	if !ok {
		return fmt.Errorf("unknown workspace %q (known: %s)", teamID, c.teamList())
	}
	if form == nil {
		form = url.Values{}
	}
	form.Set("token", ws.XOXC)

	req, err := http.NewRequest("POST", apiBase+method, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("Cookie", "d="+c.cfg.Cookie(ws))

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	var base struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &base); err != nil {
		return fmt.Errorf("%s: decode: %w (body: %s)", method, err, truncate(string(body), 200))
	}
	if !base.OK {
		return fmt.Errorf("%s: slack error %q", method, base.Error)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

func (c *Client) teamList() string {
	ids := make([]string, 0, len(c.cfg.Workspaces))
	for id, ws := range c.cfg.Workspaces {
		ids = append(ids, fmt.Sprintf("%s=%s", id, ws.Team))
	}
	return strings.Join(ids, ", ")
}

type Reaction struct {
	Emoji string   `json:"emoji,omitempty"`
	Name  string   `json:"name"`
	Users []string `json:"users"`
	Count int      `json:"count"`
}

type Attachment struct {
	ServiceName   string            `json:"service_name"`
	ImageURL      string            `json:"image_url"`
	ImageMimetype string            `json:"image_mimetype"`
	Title         string            `json:"title,omitempty"`
	TitleLink     string            `json:"title_link,omitempty"`
	Pretext       string            `json:"pretext,omitempty"`
	Text          string            `json:"text,omitempty"`
	Footer        string            `json:"footer,omitempty"`
	Fallback      string            `json:"fallback,omitempty"`
	FromURL       string            `json:"from_url,omitempty"`
	OriginalURL   string            `json:"original_url,omitempty"`
	Fields        []AttachmentField `json:"fields,omitempty"`
	Blocks        []Block           `json:"blocks,omitempty"`
}

type Message struct {
	Type        string       `json:"type"`
	Subtype     string       `json:"subtype"`
	TS          string       `json:"ts"`
	ThreadTS    string       `json:"thread_ts"`
	User        string       `json:"user"`
	Username    string       `json:"username"`
	BotID       string       `json:"bot_id"`
	Text        string       `json:"text"`
	ReplyCount  int          `json:"reply_count"`
	LatestReply string       `json:"latest_reply,omitempty"`
	Reactions   []Reaction   `json:"reactions,omitempty"`
	Files       []File       `json:"files,omitempty"`
	Attachments []Attachment `json:"attachments,omitempty"`
	Blocks      []Block      `json:"blocks,omitempty"`
}

type historyResp struct {
	Messages []Message `json:"messages"`
	HasMore  bool      `json:"has_more"`
}

type permalinkResp struct {
	Permalink string `json:"permalink"`
	Channel   string `json:"channel"`
}

type postResp struct {
	Channel string  `json:"channel"`
	TS      string  `json:"ts"`
	Message Message `json:"message"`
}

type userInfoResp struct {
	User struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		RealName string `json:"real_name"`
		Profile  struct {
			DisplayName string `json:"display_name"`
			RealName    string `json:"real_name"`
		} `json:"profile"`
	} `json:"user"`
}

type searchResp struct {
	Messages struct {
		Total   int         `json:"total"`
		Matches []SearchHit `json:"matches"`
	} `json:"messages"`
}

type SearchHit struct {
	Type    string `json:"type"`
	Channel struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"channel"`
	Username  string `json:"username"`
	User      string `json:"user"`
	BotID     string `json:"bot_id"`
	TS        string `json:"ts"`
	Text      string `json:"text"`
	Permalink string `json:"permalink"`
	Files     []File `json:"files,omitempty"`
}

var shortcodeEmoji = map[string]string{
	"white_check_mark": "✅",
	"heavy_check_mark": "✔️",
	"+1":               "👍",
	"thumbsup":         "👍",
	"-1":               "👎",
	"eyes":             "👀",
	"pray":             "🙏",
	"raised_hands":     "🙌",
	"tada":             "🎉",
	"heart":            "❤️",
	"joy":              "😂",
	"fire":             "🔥",
	"ok_hand":          "👌",
}

func emojiForShortcode(name string) string {
	base := name
	if i := strings.Index(base, "::"); i >= 0 {
		base = base[:i]
	}
	if e, ok := shortcodeEmoji[base]; ok {
		return e
	}
	return ":" + name + ":"
}

func (c *Client) resolveReactions(teamID string, msgs []Message) {
	for i := range msgs {
		for j := range msgs[i].Reactions {
			r := &msgs[i].Reactions[j]
			r.Emoji = emojiForShortcode(r.Name)
			for k, uid := range r.Users {
				if ws, ok := c.cfg.Workspaces[teamID]; ok && uid == ws.UserID {
					r.Users[k] = "me"
					continue
				}
				r.Users[k] = c.UserName(teamID, uid)
			}
		}
	}
}

func (c *Client) AuthTest(teamID string) (string, error) {
	var r struct {
		User string `json:"user_id"`
		Team string `json:"team"`
	}
	if err := c.call(teamID, "auth.test", nil, &r); err != nil {
		return "", err
	}
	return r.User, nil
}

func (c *Client) ConversationsHistory(teamID, channelID string, limit int, oldest string) ([]Message, error) {
	f := url.Values{}
	f.Set("channel", channelID)
	if limit <= 0 {
		limit = 20
	}
	f.Set("limit", strconv.Itoa(limit))
	if oldest != "" {
		f.Set("oldest", oldest)
	}
	var r historyResp
	if err := c.call(teamID, "conversations.history", f, &r); err != nil {
		return nil, err
	}
	c.resolveReactions(teamID, r.Messages)
	return r.Messages, nil
}

func (c *Client) ConversationsReplies(teamID, channelID, threadTS string) ([]Message, error) {
	f := url.Values{}
	f.Set("channel", channelID)
	f.Set("ts", threadTS)
	f.Set("limit", "200")
	var r historyResp
	if err := c.call(teamID, "conversations.replies", f, &r); err != nil {
		return nil, err
	}
	c.resolveReactions(teamID, r.Messages)
	return r.Messages, nil
}

func (c *Client) GetPermalink(teamID, channelID, ts string) (string, error) {
	f := url.Values{}
	f.Set("channel", channelID)
	f.Set("message_ts", ts)
	var r permalinkResp
	if err := c.call(teamID, "chat.getPermalink", f, &r); err != nil {
		return "", err
	}
	return r.Permalink, nil
}

func (c *Client) PostMessage(teamID, channelID, text, threadTS string) (string, error) {
	f := url.Values{}
	f.Set("channel", channelID)
	f.Set("text", text)
	f.Set("as_user", "true")
	if threadTS != "" {
		f.Set("thread_ts", threadTS)
	}
	var r postResp
	if err := c.call(teamID, "chat.postMessage", f, &r); err != nil {
		return "", err
	}
	return r.TS, nil
}

func (c *Client) SearchMessages(teamID, query string, count int) ([]SearchHit, error) {
	if count <= 0 {
		count = 20
	}
	if count > 100 {
		count = 100
	}
	f := url.Values{}
	f.Set("query", query)
	f.Set("count", strconv.Itoa(count))
	f.Set("sort", "timestamp")
	f.Set("sort_dir", "desc")
	var r searchResp
	if err := c.call(teamID, "search.messages", f, &r); err != nil {
		return nil, err
	}
	return r.Messages.Matches, nil
}

func (c *Client) UserName(teamID, userID string) string {
	if userID == "" {
		return ""
	}
	key := teamID + ":" + userID
	c.userMu.Lock()
	if v, ok := c.userCache[key]; ok {
		c.userMu.Unlock()
		return v
	}
	c.userMu.Unlock()

	f := url.Values{}
	f.Set("user", userID)
	var r userInfoResp
	if err := c.call(teamID, "users.info", f, &r); err != nil {
		return userID
	}
	name := r.User.Profile.DisplayName
	if name == "" {
		name = r.User.Profile.RealName
	}
	if name == "" {
		name = r.User.RealName
	}
	if name == "" {
		name = r.User.Name
	}
	if name == "" {
		name = userID
	}

	c.userMu.Lock()
	c.userCache[key] = name
	c.userMu.Unlock()
	return name
}

func (c *Client) ResolveMentions(teamID, text string) string {
	for {
		i := strings.Index(text, "<@")
		if i < 0 {
			break
		}
		j := strings.Index(text[i:], ">")
		if j < 0 {
			break
		}
		j += i
		uid := text[i+2 : j]
		if pipe := strings.Index(uid, "|"); pipe >= 0 {
			uid = uid[:pipe]
		}
		text = text[:i] + "@" + c.UserName(teamID, uid) + text[j+1:]
	}
	return text
}

func (c *Client) ParsePermalink(link string) (teamID, channelID, ts, threadTS string, err error) {
	u, perr := url.Parse(link)
	if perr != nil {
		return "", "", "", "", perr
	}
	id, ok := c.cfg.FindTeamByHost(u.Host)
	if !ok {
		return "", "", "", "", fmt.Errorf("no workspace for host %q", u.Host)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "archives" {
		return "", "", "", "", fmt.Errorf("not a message permalink: %s", link)
	}
	channelID = parts[1]
	raw := parts[2]
	if !strings.HasPrefix(raw, "p") || len(raw) < 17 {
		return "", "", "", "", fmt.Errorf("bad ts segment %q", raw)
	}
	digits := raw[1:]
	ts = digits[:len(digits)-6] + "." + digits[len(digits)-6:]
	threadTS = u.Query().Get("thread_ts")
	return id, channelID, ts, threadTS, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

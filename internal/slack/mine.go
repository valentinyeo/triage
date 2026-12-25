package slack

import (
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Conversation struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	IsIM     bool   `json:"is_im"`
	IsMPIM   bool   `json:"is_mpim"`
	User     string `json:"user"`
	Archived bool   `json:"is_archived"`
	Updated  int64  `json:"updated"`
}

func (c *Client) UsersConversations(teamID string) ([]Conversation, error) {
	var all []Conversation
	cursor := ""
	for {
		f := url.Values{}
		f.Set("types", "public_channel,private_channel,mpim,im")
		f.Set("exclude_archived", "true")
		f.Set("limit", "200")
		if cursor != "" {
			f.Set("cursor", cursor)
		}
		var r struct {
			Channels []Conversation `json:"channels"`
			Meta     struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := c.call(teamID, "users.conversations", f, &r); err != nil {
			return nil, err
		}
		all = append(all, r.Channels...)
		if r.Meta.NextCursor == "" {
			return all, nil
		}
		cursor = r.Meta.NextCursor
	}
}

func (c *Client) HistorySince(teamID, channelID string, since time.Time, limit int) ([]Message, error) {
	oldest := strconv.FormatInt(since.Unix(), 10)
	for attempt := 0; ; attempt++ {
		msgs, err := c.ConversationsHistory(teamID, channelID, limit, oldest)
		if err == nil || attempt == 3 || !isRateLimited(err) {
			return msgs, err
		}
		time.Sleep(time.Duration(attempt+1) * 3 * time.Second)
	}
}

func (c *Client) Reactions(teamID, channelID, ts string) ([]Reaction, error) {
	f := url.Values{}
	f.Set("channel", channelID)
	f.Set("timestamp", ts)
	var r struct {
		Message Message `json:"message"`
	}
	for attempt := 0; ; attempt++ {
		err := c.call(teamID, "reactions.get", f, &r)
		if err == nil || attempt == 3 || !isRateLimited(err) {
			return r.Message.Reactions, err
		}
		time.Sleep(time.Duration(attempt+1) * 3 * time.Second)
	}
}

func isRateLimited(err error) bool {
	return strings.Contains(err.Error(), "ratelimited") || strings.Contains(err.Error(), "429")
}

func (c *Client) SearchPage(teamID, query string, page int) ([]SearchHit, int, error) {
	f := url.Values{}
	f.Set("query", query)
	f.Set("count", "100")
	f.Set("page", strconv.Itoa(page))
	f.Set("sort", "timestamp")
	f.Set("sort_dir", "desc")
	var r struct {
		Messages struct {
			Matches []SearchHit `json:"matches"`
			Paging  struct {
				Pages int `json:"pages"`
			} `json:"paging"`
		} `json:"messages"`
	}
	if err := c.call(teamID, "search.messages", f, &r); err != nil {
		return nil, 0, err
	}
	return r.Messages.Matches, r.Messages.Paging.Pages, nil
}

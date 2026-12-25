package main

import (
	"flag"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/valentin-yeo/triage/internal/slack"
)

func cmdSlackMine(args []string) {
	fs := flag.NewFlagSet("slack mine", flag.ExitOnError)
	hours := fs.Int("hours", 72, "only include messages from the last N hours")
	pages := fs.Int("pages", 10, "search pages of 100 messages")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 1 {
		fatal("slack mine: need <project>")
	}
	client := c.loadClient()
	p, ok := c.loadMapping().Project(rest[0])
	if !ok {
		fatal("project %q not in %s", rest[0], c.channelsPath)
	}
	cutoff := time.Now().Add(-time.Duration(*hours) * time.Hour)
	type hit struct {
		Channel   slack.ChannelRef `json:"channel"`
		Kind      string           `json:"kind"`
		Message   slack.Message    `json:"message"`
		Sender    string           `json:"sender"`
		Text      string           `json:"text"`
		Permalink string           `json:"permalink"`
		TimeUTC   string           `json:"time_utc"`
	}
	var hits []hit
	seen := map[string]bool{}
	for _, ref := range p.Slack {
		if seen[ref.Team] {
			continue
		}
		seen[ref.Team] = true
		convs, err := client.UsersConversations(ref.Team)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warn: conversations %s: %v\n", ref.Workspace, err)
			continue
		}
		member := map[string]slack.Conversation{}
		for _, conv := range convs {
			member[conv.ID] = conv
		}
		query := "after:" + cutoff.Add(-24*time.Hour).Format("2006-01-02")
		for page := 1; page <= *pages; page++ {
			matches, total, err := client.SearchPage(ref.Team, query, page)
			if err != nil {
				fmt.Fprintf(os.Stderr, "warn: search %s page %d: %v\n", ref.Workspace, page, err)
				break
			}
			old := false
			for _, m := range matches {
				t := tsToTime(m.TS)
				if t.Before(cutoff) {
					old = true
					continue
				}
				conv, ok := member[m.Channel.ID]
				if !ok {
					continue
				}
				kind, name := "channel", conv.Name
				if conv.IsIM {
					kind, name = "dm", "dm:"+client.UserName(ref.Team, conv.User)
				} else if conv.IsMPIM {
					kind = "group"
				}
				sender := client.UserName(ref.Team, m.User)
				if sender == "" {
					sender = firstNonEmpty(m.Username, "unknown")
				}
				hits = append(hits, hit{
					Channel:   slack.ChannelRef{Team: ref.Team, Workspace: ref.Workspace, Channel: m.Channel.ID, Name: name},
					Kind:      kind,
					Message:   slack.Message{TS: m.TS, User: m.User, Username: m.Username, BotID: m.BotID},
					Sender:    sender,
					Text:      client.ResolveMentions(ref.Team, m.Text),
					Permalink: m.Permalink,
					TimeUTC:   t.UTC().Format(time.RFC3339),
				})
			}
			if old || page >= total {
				break
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].TimeUTC > hits[j].TimeUTC })
	newest := map[string]bool{}
	for i := range hits {
		if newest[hits[i].Channel.Channel] {
			continue
		}
		newest[hits[i].Channel.Channel] = true
		reactions, err := client.Reactions(hits[i].Channel.Team, hits[i].Channel.Channel, hits[i].Message.TS)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warn: reactions %s: %v\n", hits[i].Channel.Name, err)
			continue
		}
		hits[i].Message.Reactions = reactions
	}
	emitJSON(hits)
}

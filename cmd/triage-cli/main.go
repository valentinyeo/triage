package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/valentin-yeo/triage/internal/slack"
	"github.com/valentin-yeo/triage/internal/whatsapp"
)

func splitFlagsPositional(args []string, valueFlags map[string]bool) (flags, positional []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			positional = append(positional, a)
			continue
		}
		name := strings.TrimLeft(a, "-")
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			name = name[:eq]
			flags = append(flags, a)
			continue
		}
		flags = append(flags, a)
		if valueFlags[name] && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			flags = append(flags, args[i+1])
			i++
		}
	}
	return flags, positional
}

var valueFlags = map[string]bool{
	"tokens":    true,
	"channels":  true,
	"project":   true,
	"limit":     true,
	"hours":     true,
	"pages":     true,
	"count":     true,
	"thread":    true,
	"max":       true,
	"query":     true,
	"account":   true,
	"direction": true,
	"id":        true,
	"team":      true,
	"o":         true,
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "projects":
		cmdProjects()
	case "slack":
		if len(args) == 0 {
			fatal("slack: missing subcommand (channels|inbox|search|thread|file|post)")
		}
		cmdSlack(args[0], args[1:])
	case "gmail":
		if len(args) == 0 {
			fatal("gmail: missing subcommand (inbox|search|read)")
		}
		cmdGmail(args[0], args[1:])
	case "whatsapp", "wa":
		if len(args) == 0 {
			fatal("whatsapp: missing subcommand (chats|inbox|search|send|discover|voices)")
		}
		cmdWhatsApp(args[0], args[1:])
	case "superhuman", "sh":
		cmdSuperhuman(args)
	case "status":
		cmdStatus(args)
	case "-h", "--help", "help":
		usage()
	default:
		fatal("unknown command: %s", cmd)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `triage-cli — read/write context across Slack, Gmail, WhatsApp and Superhuman.

Commands:
  projects                               list configured projects
  slack channels [--project P]           list reachable channels for a project (or all)
  slack inbox <project> [--limit N]      recent messages across project channels
  slack search <project> <query...>      slack search.messages scoped to project channels
  slack thread <permalink>               full thread for a message permalink
  slack file <id|permalink> [-o path] [--project P | --team ID]  download file (files:read)
  slack post <target> <text...>          post message; target = permalink OR team/channel
                                         (--thread <ts> to reply in thread)
  gmail inbox <project> [--unread]       unread Gmail for a project
  gmail search <project> <query...>      Gmail search (adds project base query if any)
  gmail read <id> [--project P]          full message body (use --html for raw HTML)
  gmail archive <id> [--project P]       remove INBOX label (--account work|personal|<name> too)
  gmail draft <id> --body <text>         save reply as draft (--body-file PATH | --html | --project P)
  whatsapp chats <project>               list mapped chats, grouped by account (or --all)
  whatsapp inbox <project> [--hours N]   recent messages from mapped chats
  whatsapp search <project> <query...>   FTS5 search, filtered to mapped chats
  whatsapp send <project> <jid-or-name> <text...>
                                         post text to a mapped chat (match by JID or name)
  whatsapp discover [--account NAME]    dump every chat in that account's store (for setup)
  whatsapp voices <chat> [--account NAME] [--direction sent|received|both] [--limit N]
  superhuman (sh) accounts|inbox|search|ask|read|message|drafts|calendar|tools
                                         read Superhuman mail and calendar over its MCP
                                         (--account EMAIL|<alias>, --project P, --json)
  superhuman draft [--thread ID] (--body TEXT | --body-file PATH | --instructions TEXT)
                                         save a draft in Superhuman; never sends
  superhuman discard-draft <id> | archive <thread-id> --last-message <id>
  superhuman call <tool> [--args JSON]   any other Superhuman tool; send and destructive tools refused
  status [--json]                        health-check every source in triage-channels.json
                                         (slack workspaces, gmail + whatsapp accounts, superhuman)

Flags:
  --json                                 emit raw JSON instead of text
  --tokens <path>                        override Slack workspace metadata path
  --channels <path>                      override triage-channels.json path

Environment:
  TRIAGE_HOME  fallback directory for slack-workspaces.json + triage-channels.json
               when not present in ~/.config/triage/
`)
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "triage-cli: "+format+"\n", a...)
	os.Exit(1)
}

func triageHome() string {
	if h := os.Getenv("TRIAGE_HOME"); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return filepath.Join(home, "projects", "triage")
}

func defaultConfigFile(name string) string {
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".config", "triage", name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return filepath.Join(triageHome(), name)
}

type common struct {
	tokensPath   string
	channelsPath string
	jsonOut      bool
}

func (c *common) attach(fs *flag.FlagSet) {
	fs.StringVar(&c.tokensPath, "tokens", defaultConfigFile("slack-workspaces.json"), "path to slack-workspaces.json")
	fs.StringVar(&c.channelsPath, "channels", defaultConfigFile("triage-channels.json"), "path to triage-channels.json")
	fs.BoolVar(&c.jsonOut, "json", false, "emit JSON")
}

func (c *common) loadClient() *slack.Client {
	cfg, err := slack.LoadConfig(c.tokensPath)
	if err != nil {
		fatal("load tokens: %v", err)
	}
	return slack.New(cfg)
}

func (c *common) loadMapping() *slack.Mapping {
	m, err := slack.LoadMapping(c.channelsPath)
	if err != nil {
		fatal("load channels: %v", err)
	}
	return m
}

func cmdProjects() {
	fs := flag.NewFlagSet("projects", flag.ExitOnError)
	var c common
	c.attach(fs)
	flags, _ := splitFlagsPositional(os.Args[2:], valueFlags)
	_ = fs.Parse(flags)

	m := c.loadMapping()
	names := m.ProjectNames()
	if c.jsonOut {
		emitJSON(m.Projects)
		return
	}
	if len(names) == 0 {
		fmt.Println("(no projects configured; edit triage-channels.json)")
		return
	}
	for _, n := range names {
		p, _ := m.Project(n)
		fmt.Printf("%s\n", n)
		for _, ch := range p.Slack {
			fmt.Printf("  slack  %s/#%s  (%s %s)\n", ch.Workspace, ch.Name, ch.Team, ch.Channel)
		}
	}
}

func cmdSlack(sub string, args []string) {
	switch sub {
	case "channels":
		cmdSlackChannels(args)
	case "inbox":
		cmdSlackInbox(args)
	case "mine":
		cmdSlackMine(args)
	case "search":
		cmdSlackSearch(args)
	case "thread":
		cmdSlackThread(args)
	case "file":
		cmdSlackFile(args)
	case "post":
		cmdSlackPost(args)
	default:
		fatal("slack: unknown subcommand %q", sub)
	}
}

func cmdSlackChannels(args []string) {
	fs := flag.NewFlagSet("slack channels", flag.ExitOnError)
	project := fs.String("project", "", "filter to a specific project")
	var c common
	c.attach(fs)
	flags, _ := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)

	m := c.loadMapping()
	if *project != "" {
		p, ok := m.Project(*project)
		if !ok {
			fatal("project %q not in %s", *project, c.channelsPath)
		}
		emitChannels(*project, p.Slack, c.jsonOut)
		return
	}
	if c.jsonOut {
		emitJSON(m.Projects)
		return
	}
	for _, n := range m.ProjectNames() {
		p, _ := m.Project(n)
		emitChannels(n, p.Slack, false)
	}
}

func emitChannels(project string, refs []slack.ChannelRef, asJSON bool) {
	if asJSON {
		emitJSON(map[string]any{"project": project, "slack": refs})
		return
	}
	fmt.Printf("%s:\n", project)
	for _, r := range refs {
		fmt.Printf("  %s/#%s  %s/%s\n", r.Workspace, r.Name, r.Team, r.Channel)
	}
}

func cmdSlackInbox(args []string) {
	fs := flag.NewFlagSet("slack inbox", flag.ExitOnError)
	limit := fs.Int("limit", 20, "messages per channel")
	hours := fs.Int("hours", 72, "only include messages from the last N hours")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 1 {
		fatal("slack inbox: need <project>")
	}
	project := rest[0]

	client := c.loadClient()
	m := c.loadMapping()
	p, ok := m.Project(project)
	if !ok {
		fatal("project %q not in %s", project, c.channelsPath)
	}
	cutoff := time.Now().Add(-time.Duration(*hours) * time.Hour)

	type hit struct {
		Channel   slack.ChannelRef `json:"channel"`
		Message   slack.Message    `json:"message"`
		Sender    string           `json:"sender"`
		Text      string           `json:"text"`
		Permalink string           `json:"permalink"`
		TimeUTC   string           `json:"time_utc"`
	}
	var hits []hit
	for _, ref := range p.Slack {
		msgs, err := client.ConversationsHistory(ref.Team, ref.Channel, *limit, "")
		if err != nil {
			fmt.Fprintf(os.Stderr, "warn: history %s: %v\n", ref.Name, err)
			continue
		}
		for _, msg := range msgs {
			t := tsToTime(msg.TS)
			if t.Before(cutoff) {
				continue
			}
			sender := client.UserName(ref.Team, msg.User)
			if sender == "" {
				sender = firstNonEmpty(msg.Username, msg.BotID, "unknown")
			}
			perma, _ := client.GetPermalink(ref.Team, ref.Channel, msg.TS)
			hits = append(hits, hit{
				Channel:   ref,
				Message:   msg,
				Sender:    sender,
				Text:      client.ResolveMentions(ref.Team, msg.Text),
				Permalink: perma,
				TimeUTC:   t.UTC().Format(time.RFC3339),
			})
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].TimeUTC > hits[j].TimeUTC })

	if c.jsonOut {
		emitJSON(hits)
		return
	}
	if len(hits) == 0 {
		fmt.Printf("(no messages in last %dh for %s)\n", *hours, project)
		return
	}
	for _, h := range hits {
		fmt.Printf("— %s  %s/#%s  %s\n", h.TimeUTC, h.Channel.Workspace, h.Channel.Name, h.Sender)
		fmt.Printf("  %s\n", oneLine(h.Text))
		fmt.Print(slackFileLines(h.Message.Files))
		if len(h.Message.Reactions) > 0 {
			fmt.Printf("  reactions: %s\n", slackReactionsLine(h.Message.Reactions))
		}
		if h.Permalink != "" {
			fmt.Printf("  %s\n", h.Permalink)
		}
		fmt.Println()
	}
}

func cmdSlackSearch(args []string) {
	fs := flag.NewFlagSet("slack search", flag.ExitOnError)
	count := fs.Int("count", 30, "max results")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 2 {
		fatal("slack search: need <project> <query...>")
	}
	project := rest[0]
	query := strings.Join(rest[1:], " ")

	client := c.loadClient()
	m := c.loadMapping()
	p, ok := m.Project(project)
	if !ok {
		fatal("project %q not in %s", project, c.channelsPath)
	}
	if len(p.Slack) == 0 {
		fatal("project %q has no Slack channels", project)
	}
	byTeam := map[string]map[string]slack.ChannelRef{}
	for _, r := range p.Slack {
		if byTeam[r.Team] == nil {
			byTeam[r.Team] = map[string]slack.ChannelRef{}
		}
		byTeam[r.Team][r.Channel] = r
	}

	type result struct {
		Team    string            `json:"team"`
		Query   string            `json:"query"`
		Matches []slack.SearchHit `json:"matches"`
	}
	var results []result
	for team, channels := range byTeam {
		hits, err := client.SearchMessages(team, query, *count)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warn: search %s: %v\n", team, err)
			continue
		}
		filtered := make([]slack.SearchHit, 0, len(hits))
		for _, h := range hits {
			if _, ok := channels[h.Channel.ID]; ok {
				filtered = append(filtered, h)
			}
		}
		results = append(results, result{Team: team, Query: query, Matches: filtered})
	}
	if c.jsonOut {
		emitJSON(results)
		return
	}
	total := 0
	for _, r := range results {
		for _, m := range r.Matches {
			t := tsToTime(m.TS)
			sender := firstNonEmpty(m.Username, client.UserName(r.Team, m.User), "unknown")
			fmt.Printf("— %s  #%s  %s\n", t.UTC().Format(time.RFC3339), m.Channel.Name, sender)
			fmt.Printf("  %s\n", oneLine(client.ResolveMentions(r.Team, m.Text)))
			fmt.Print(slackFileLines(m.Files))
			if m.Permalink != "" {
				fmt.Printf("  %s\n", m.Permalink)
			}
			fmt.Println()
			total++
		}
	}
	if total == 0 {
		fmt.Printf("(no matches for %q in %s)\n", query, project)
	}
}

func cmdSlackThread(args []string) {
	fs := flag.NewFlagSet("slack thread", flag.ExitOnError)
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 1 {
		fatal("slack thread: need <permalink>")
	}
	link := rest[0]

	client := c.loadClient()
	team, ch, ts, threadTS, err := client.ParsePermalink(link)
	if err != nil {
		fatal("%v", err)
	}
	parent := threadTS
	if parent == "" {
		parent = ts
	}
	msgs, err := client.ConversationsReplies(team, ch, parent)
	if err != nil {
		fatal("replies: %v", err)
	}
	if c.jsonOut {
		emitJSON(map[string]any{"team": team, "channel": ch, "thread_ts": parent, "messages": msgs})
		return
	}
	for _, m := range msgs {
		t := tsToTime(m.TS)
		sender := client.UserName(team, m.User)
		if sender == "" {
			sender = firstNonEmpty(m.Username, "unknown")
		}
		fmt.Printf("— %s  %s\n", t.UTC().Format(time.RFC3339), sender)
		fmt.Printf("  %s\n", client.ResolveMentions(team, m.Text))
		fmt.Print(slackFileLines(m.Files))
		if len(m.Reactions) > 0 {
			fmt.Printf("  reactions: %s\n", slackReactionsLine(m.Reactions))
		}
		fmt.Println()
	}
}

func cmdSlackPost(args []string) {
	fs := flag.NewFlagSet("slack post", flag.ExitOnError)
	threadTS := fs.String("thread", "", "post as reply to this thread ts (or leave blank)")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 2 {
		fatal("slack post: need <target> <text...>  (target = permalink or TEAM/CHANNEL)")
	}
	target := rest[0]
	text := strings.Join(rest[1:], " ")

	client := c.loadClient()
	var team, channel string
	if strings.HasPrefix(target, "http") {
		t, ch, ts, tTS, err := client.ParsePermalink(target)
		if err != nil {
			fatal("%v", err)
		}
		team, channel = t, ch
		if *threadTS == "" {
			if tTS != "" {
				*threadTS = tTS
			} else {
				*threadTS = ts
			}
		}
	} else {
		parts := strings.SplitN(target, "/", 2)
		if len(parts) != 2 {
			fatal("target must be permalink or TEAM/CHANNEL, got %q", target)
		}
		team, channel = parts[0], parts[1]
	}

	ts, err := client.PostMessage(team, channel, text, *threadTS)
	if err != nil {
		fatal("post: %v", err)
	}
	perma, _ := client.GetPermalink(team, channel, ts)
	if c.jsonOut {
		emitJSON(map[string]any{"ok": true, "ts": ts, "permalink": perma})
		return
	}
	if perma != "" {
		fmt.Printf("posted: %s\n", perma)
	} else {
		fmt.Printf("posted: ts=%s\n", ts)
	}
}

func gwsEnv(account string) ([]string, error) {
	switch {
	case account == "" || strings.EqualFold(account, "work"):
		return os.Environ(), nil
	case strings.EqualFold(account, "personal"):
	case !validGwsAccount(account):
		return nil, fmt.Errorf("gmail account %q is invalid: account names must match ^[a-z0-9-]+$", account)
	}
	dir := os.ExpandEnv("$HOME/.config/gws-" + strings.ToLower(account))
	if _, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("gmail account %q: gws config dir %s does not exist", account, dir)
	}
	env := []string{}
	for _, e := range os.Environ() {
		if !gwsAccountVar(e) {
			env = append(env, e)
		}
	}
	return append(env,
		"GOOGLE_WORKSPACE_CLI_CONFIG_DIR="+dir,
		"GOOGLE_WORKSPACE_CLI_KEYRING_BACKEND=file",
	), nil
}

var gwsAccountVars = []string{"TOKEN", "CREDENTIALS_FILE", "CLIENT_ID", "CLIENT_SECRET", "CONFIG_DIR", "KEYRING_BACKEND"}

func gwsAccountVar(e string) bool {
	for _, v := range gwsAccountVars {
		if strings.HasPrefix(e, "GOOGLE_WORKSPACE_CLI_"+v+"=") {
			return true
		}
	}
	return false
}

var gwsAccountRe = regexp.MustCompile(`^[a-z0-9-]+$`)

func validGwsAccount(name string) bool { return gwsAccountRe.MatchString(name) }

func runGws(ctx context.Context, account string, args ...string) ([]byte, error) {
	env, err := gwsEnv(account)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "gws", append([]string{"gmail"}, args...)...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("gws gmail %s: timed out: %w", whatsapp.SubPath(args), err)
		}
		return nil, fmt.Errorf("gws gmail %s: %w (stderr: %s)", whatsapp.SubPath(args), err, whatsapp.RedactStderr(stderr.String(), args))
	}
	return stdout.Bytes(), nil
}

func projectGmailConfig(mapping *slack.Mapping, project string) (slack.GmailConfig, error) {
	p, ok := mapping.Project(project)
	if !ok {
		return slack.GmailConfig{}, fmt.Errorf("project %q not in triage-channels.json", project)
	}
	acc := p.Gmail.Account
	if acc == "" {
		acc = "personal"
	}
	return slack.GmailConfig{Account: acc, Query: p.Gmail.Query}, nil
}

func cmdGmail(sub string, args []string) {
	switch sub {
	case "inbox":
		cmdGmailInbox(args)
	case "search":
		cmdGmailSearch(args)
	case "read":
		cmdGmailRead(args)
	case "archive":
		cmdGmailArchive(args)
	case "draft":
		cmdGmailDraft(args)
	default:
		fatal("gmail: unknown subcommand %q (inbox|search|read|archive|draft)", sub)
	}
}

func cmdGmailInbox(args []string) {
	fs := flag.NewFlagSet("gmail inbox", flag.ExitOnError)
	max := fs.Int("max", 20, "max messages")
	unread := fs.Bool("unread", true, "restrict to is:unread (default true)")
	query := fs.String("query", "", "additional Gmail search query (ANDed)")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 1 {
		fatal("gmail inbox: need <project>")
	}
	project := rest[0]

	cfg, err := projectGmailConfig(c.loadMapping(), project)
	if err != nil {
		fatal("%v", err)
	}
	parts := []string{}
	if *unread {
		parts = append(parts, "is:unread")
	}
	if cfg.Query != "" {
		parts = append(parts, cfg.Query)
	}
	if *query != "" {
		parts = append(parts, *query)
	}
	fullQuery := strings.Join(parts, " ")
	out, err := runGws(context.Background(), cfg.Account, "+triage", "--max", fmt.Sprintf("%d", *max), "--query", fullQuery, "--format", "json")
	if err != nil {
		fatal("%v", err)
	}
	if c.jsonOut {
		os.Stdout.Write(out)
		return
	}
	renderGmailList(out, cfg.Account)
}

func cmdGmailSearch(args []string) {
	fs := flag.NewFlagSet("gmail search", flag.ExitOnError)
	max := fs.Int("max", 20, "max messages")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 2 {
		fatal("gmail search: need <project> <query...>")
	}
	project := rest[0]
	query := strings.Join(rest[1:], " ")

	cfg, err := projectGmailConfig(c.loadMapping(), project)
	if err != nil {
		fatal("%v", err)
	}
	if cfg.Query != "" {
		query = cfg.Query + " " + query
	}
	out, err := runGws(context.Background(), cfg.Account, "+triage", "--max", fmt.Sprintf("%d", *max), "--query", query, "--format", "json")
	if err != nil {
		fatal("%v", err)
	}
	if c.jsonOut {
		os.Stdout.Write(out)
		return
	}
	renderGmailList(out, cfg.Account)
}

func cmdGmailRead(args []string) {
	fs := flag.NewFlagSet("gmail read", flag.ExitOnError)
	project := fs.String("project", "", "project whose account this id belongs to (routes to work/personal)")
	account := fs.String("account", "", "override account: work|personal|<name>")
	headers := fs.Bool("headers", true, "include headers")
	html := fs.Bool("html", false, "return HTML body")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 1 {
		fatal("gmail read: need <id>")
	}
	id := rest[0]

	acc := *account
	if acc == "" {
		if *project == "" {
			fatal("gmail read: need --project or --account to route to the right Gmail account")
		}
		cfg, err := projectGmailConfig(c.loadMapping(), *project)
		if err != nil {
			fatal("%v", err)
		}
		acc = cfg.Account
	}
	gArgs := []string{"+read", "--id", id}
	if *headers {
		gArgs = append(gArgs, "--headers")
	}
	if *html {
		gArgs = append(gArgs, "--html")
	}
	if c.jsonOut {
		gArgs = append(gArgs, "--format", "json")
	}
	out, err := runGws(context.Background(), acc, gArgs...)
	if err != nil {
		fatal("%v", err)
	}
	os.Stdout.Write(out)
}

func resolveGmailAccount(c common, project, account string) string {
	if account != "" {
		return account
	}
	if project == "" {
		fatal("need --project or --account to route to the right Gmail account")
	}
	cfg, err := projectGmailConfig(c.loadMapping(), project)
	if err != nil {
		fatal("%v", err)
	}
	return cfg.Account
}

func cmdGmailArchive(args []string) {
	fs := flag.NewFlagSet("gmail archive", flag.ExitOnError)
	project := fs.String("project", "", "project for account routing")
	account := fs.String("account", "", "override account: work|personal|<name>")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 1 {
		fatal("gmail archive: need <id>")
	}
	id := rest[0]
	acc := resolveGmailAccount(c, *project, *account)
	params := fmt.Sprintf(`{"userId":"me","id":%q}`, id)
	out, err := runGws(context.Background(), acc, "users", "messages", "modify", "--params", params, "--json", `{"removeLabelIds":["INBOX"]}`)
	if err != nil {
		fatal("%v", err)
	}
	if c.jsonOut {
		os.Stdout.Write(out)
		return
	}
	fmt.Printf("archived %s (account: %s)\n", id, acc)
}

func cmdGmailDraft(args []string) {
	fs := flag.NewFlagSet("gmail draft", flag.ExitOnError)
	project := fs.String("project", "", "project for account routing")
	account := fs.String("account", "", "override account: work|personal|<name>")
	body := fs.String("body", "", "reply body text")
	bodyFile := fs.String("body-file", "", "read body from file (- for stdin)")
	html := fs.Bool("html", false, "treat body as HTML")
	cc := fs.String("cc", "", "CC addresses (comma-separated)")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 1 {
		fatal("gmail draft: need <id>")
	}
	id := rest[0]
	if *body == "" && *bodyFile == "" {
		fatal("gmail draft: need --body or --body-file")
	}
	if *bodyFile != "" {
		var data []byte
		var err error
		if *bodyFile == "-" {
			data, err = io.ReadAll(os.Stdin)
		} else {
			data, err = os.ReadFile(*bodyFile)
		}
		if err != nil {
			fatal("read body: %v", err)
		}
		*body = string(data)
	}
	acc := resolveGmailAccount(c, *project, *account)
	gArgs := []string{"+reply", "--message-id", id, "--body", *body, "--draft"}
	if *html {
		gArgs = append(gArgs, "--html")
	}
	if *cc != "" {
		gArgs = append(gArgs, "--cc", *cc)
	}
	out, err := runGws(context.Background(), acc, gArgs...)
	if err != nil {
		fatal("%v", err)
	}
	if c.jsonOut {
		os.Stdout.Write(out)
		return
	}
	fmt.Printf("draft saved for %s (account: %s)\n", id, acc)
}

func renderGmailList(raw []byte, account string) {
	type row struct {
		ID      string `json:"id"`
		Subject string `json:"subject"`
		From    string `json:"from"`
		Date    string `json:"date"`
		Snippet string `json:"snippet"`
	}
	var rows []row
	if err := json.Unmarshal(raw, &rows); err != nil {
		var wrap struct {
			Messages []row `json:"messages"`
		}
		if werr := json.Unmarshal(raw, &wrap); werr != nil {
			os.Stdout.Write(raw)
			return
		}
		rows = wrap.Messages
	}
	if len(rows) == 0 {
		fmt.Printf("(no messages — account: %s)\n", account)
		return
	}
	for _, r := range rows {
		fmt.Printf("— %s  %s\n", r.Date, r.From)
		fmt.Printf("  %s\n", oneLine(r.Subject))
		if r.Snippet != "" {
			fmt.Printf("  %s\n", oneLine(r.Snippet))
		}
		fmt.Printf("  id: %s  (triage-cli gmail read %s --account %s)\n\n", r.ID, r.ID, account)
	}
}

func tsToTime(ts string) time.Time {
	if ts == "" {
		return time.Time{}
	}
	dot := strings.IndexByte(ts, '.')
	secStr := ts
	if dot > 0 {
		secStr = ts[:dot]
	}
	sec, err := parseInt64(secStr)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

func parseInt64(s string) (int64, error) {
	var n int64
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("bad int %q", s)
		}
		n = n*10 + int64(c-'0')
	}
	return n, nil
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	for strings.Contains(s, "  ") {
		s = strings.ReplaceAll(s, "  ", " ")
	}
	return strings.TrimSpace(s)
}

func slackReactionsLine(rs []slack.Reaction) string {
	var parts []string
	for _, r := range rs {
		for _, u := range r.Users {
			parts = append(parts, r.Emoji+" "+u)
		}
	}
	return strings.Join(parts, ", ")
}

func emitJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func cmdWhatsApp(sub string, args []string) {
	switch sub {
	case "chats":
		cmdWAChats(args)
	case "inbox":
		cmdWAInbox(args)
	case "search":
		cmdWASearch(args)
	case "send":
		cmdWASend(args)
	case "discover":
		cmdWADiscover(args)
	case "voices":
		cmdWAVoices(args)
	default:
		fatal("whatsapp: unknown subcommand %q (chats|inbox|search|send|discover|voices)", sub)
	}
}

func mappedRefs(m *slack.Mapping, project string) []slack.WhatsAppRef {
	p, ok := m.Project(project)
	if !ok {
		fatal("project %q not in triage-channels.json", project)
	}
	return p.WhatsApp
}

func waAccountOf(a string) string {
	if a == "" {
		return "personal"
	}
	return a
}

type accountRefs struct {
	Account string
	Refs    []slack.WhatsAppRef
}

func refsByAccount(refs []slack.WhatsAppRef) []accountRefs {
	groups := map[string][]slack.WhatsAppRef{}
	for _, r := range refs {
		acc := waAccountOf(r.Account)
		groups[acc] = append(groups[acc], r)
	}
	out := make([]accountRefs, 0, len(groups))
	for acc, rs := range groups {
		out = append(out, accountRefs{Account: acc, Refs: rs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Account < out[j].Account })
	return out
}

func cmdWAChats(args []string) {
	fs := flag.NewFlagSet("whatsapp chats", flag.ExitOnError)
	all := fs.Bool("all", false, "list every chat in one account's local wacli store (ignores project mapping)")
	account := fs.String("account", "personal", "account whose store to dump (with --all)")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)

	if *all || len(rest) == 0 {
		wa := whatsapp.New(*account)
		chats, err := wa.Chats(0, "")
		if err != nil {
			fatal("%v", err)
		}
		if c.jsonOut {
			emitJSON(chats)
			return
		}
		for _, ch := range chats {
			fmt.Printf("%s  %s\n", ch.JID, ch.Name)
		}
		return
	}

	project := rest[0]
	refs := mappedRefs(c.loadMapping(), project)
	if c.jsonOut {
		emitJSON(refs)
		return
	}
	if len(refs) == 0 {
		fmt.Printf("(project %q has no whatsapp chats mapped — add to triage-channels.json)\n", project)
		return
	}
	for _, g := range refsByAccount(refs) {
		fmt.Printf("%s:\n", g.Account)
		for _, r := range g.Refs {
			fmt.Printf("  %s  %s\n", r.JID, r.Name)
		}
	}
}

func waReactionSummary(m whatsapp.Message) string {
	what := "removed reaction"
	if m.ReactionEmoji != "" {
		what = "reacted " + m.ReactionEmoji
	}
	target := m.ReactionToText
	if target == "" {
		target = "(message " + m.ReactionToID + ")"
	} else {
		target = `"` + firstNChars(oneLine(target), 80) + `"`
	}
	return what + " to: " + target
}

func waReactionsLine(rs []whatsapp.Reaction) string {
	parts := make([]string, 0, len(rs))
	for _, r := range rs {
		parts = append(parts, r.Emoji+" "+r.Sender)
	}
	return strings.Join(parts, ", ")
}

func firstNChars(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func cmdWAInbox(args []string) {
	fs := flag.NewFlagSet("whatsapp inbox", flag.ExitOnError)
	hours := fs.Int("hours", 72, "only include messages from the last N hours")
	limit := fs.Int("limit", 50, "max messages per chat")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 1 {
		fatal("whatsapp inbox: need <project>")
	}
	project := rest[0]

	refs := mappedRefs(c.loadMapping(), project)
	if len(refs) == 0 {
		fatal("project %q has no WhatsApp chats mapped", project)
	}
	after := time.Now().Add(-time.Duration(*hours) * time.Hour).UTC().Format(time.RFC3339)

	type hit struct {
		Chat    slack.WhatsAppRef `json:"chat"`
		Message whatsapp.Message  `json:"message"`
	}
	var hits []hit
	for _, g := range refsByAccount(refs) {
		wa := whatsapp.New(g.Account)
		for _, ref := range g.Refs {
			msgs, err := wa.Messages(ref.JID, *limit, after)
			if err != nil {
				fmt.Fprintf(os.Stderr, "warn: messages %s: %v\n", ref.Name, err)
				continue
			}
			msgs = wa.AttachReactions(msgs, nil)
			for _, m := range msgs {
				hits = append(hits, hit{Chat: ref, Message: m})
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Message.Timestamp.After(hits[j].Message.Timestamp) })

	if c.jsonOut {
		emitJSON(hits)
		return
	}
	if len(hits) == 0 {
		fmt.Printf("(no WhatsApp messages in last %dh for %s)\n", *hours, project)
		return
	}
	for _, h := range hits {
		ts := h.Message.Timestamp.UTC().Format(time.RFC3339)
		if h.Message.IsReaction() {
			fmt.Printf("— %s  %s  %s  %s\n", ts, h.Chat.Name, h.Message.SenderDisplay(), waReactionSummary(h.Message))
			fmt.Println()
			continue
		}
		who := h.Message.SenderJID
		if h.Message.FromMe {
			who = "me"
		}
		fmt.Printf("— %s  %s  %s\n", ts, h.Chat.Name, who)
		fmt.Printf("  %s\n", oneLine(h.Message.Text))
		if len(h.Message.Reactions) > 0 {
			fmt.Printf("  reactions: %s\n", waReactionsLine(h.Message.Reactions))
		}
		fmt.Println()
	}
}

func cmdWASearch(args []string) {
	fs := flag.NewFlagSet("whatsapp search", flag.ExitOnError)
	limit := fs.Int("limit", 50, "max results")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 2 {
		fatal("whatsapp search: need <project> <query...>")
	}
	project := rest[0]
	query := strings.Join(rest[1:], " ")

	refs := mappedRefs(c.loadMapping(), project)
	names := make(map[string]slack.WhatsAppRef, len(refs))
	for _, r := range refs {
		names[r.JID] = r
	}
	var filtered []whatsapp.Message
	for _, g := range refsByAccount(refs) {
		set := make(map[string]bool, len(g.Refs))
		for _, r := range g.Refs {
			set[r.JID] = true
		}
		wa := whatsapp.New(g.Account)
		msgs, err := wa.Search(query, *limit, "")
		if err != nil {
			fatal("%v", err)
		}
		var groupHits []whatsapp.Message
		chats := map[string]bool{}
		for _, m := range msgs {
			if set[m.ChatJID] {
				groupHits = append(groupHits, m)
				chats[m.ChatJID] = true
			}
		}
		var recent []whatsapp.Message
		for chat := range chats {
			rows, err := wa.Messages(chat, 200, "")
			if err != nil {
				fmt.Fprintf(os.Stderr, "warn: messages %s: %v\n", chat, err)
				continue
			}
			recent = append(recent, rows...)
		}
		filtered = append(filtered, wa.AttachReactions(groupHits, recent)...)
	}

	if c.jsonOut {
		emitJSON(filtered)
		return
	}
	if len(filtered) == 0 {
		fmt.Printf("(no matches for %q in %s)\n", query, project)
		return
	}
	for _, m := range filtered {
		ts := m.Timestamp.UTC().Format(time.RFC3339)
		ref := names[m.ChatJID]
		if m.IsReaction() {
			fmt.Printf("— %s  %s  %s  %s\n", ts, ref.Name, m.SenderDisplay(), waReactionSummary(m))
			fmt.Println()
			continue
		}
		who := m.SenderJID
		if m.FromMe {
			who = "me"
		}
		fmt.Printf("— %s  %s  %s\n", ts, ref.Name, who)
		fmt.Printf("  %s\n", oneLine(m.Text))
		if len(m.Reactions) > 0 {
			fmt.Printf("  reactions: %s\n", waReactionsLine(m.Reactions))
		}
		fmt.Println()
	}
}

func cmdWASend(args []string) {
	fs := flag.NewFlagSet("whatsapp send", flag.ExitOnError)
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) < 3 {
		fatal("whatsapp send: need <project> <jid-or-name> <text...>")
	}
	project := rest[0]
	target := rest[1]
	text := strings.Join(rest[2:], " ")

	refs := mappedRefs(c.loadMapping(), project)
	resolved, account := "", ""
	for _, r := range refs {
		if r.JID == target {
			resolved, account = r.JID, waAccountOf(r.Account)
			break
		}
	}
	if resolved == "" {
		lc := strings.ToLower(target)
		matches := 0
		for _, r := range refs {
			if strings.Contains(strings.ToLower(r.Name), lc) {
				resolved, account = r.JID, waAccountOf(r.Account)
				matches++
			}
		}
		if matches == 0 {
			fatal("no mapped chat for %q in project %q (use a JID or a name substring)", target, project)
		}
		if matches > 1 {
			fatal("ambiguous target %q in project %q (%d matches)", target, project, matches)
		}
	}

	wa := whatsapp.New(account)
	id, err := wa.SendText(resolved, text, "")
	if err != nil {
		fatal("send: %v", err)
	}
	if c.jsonOut {
		emitJSON(map[string]any{"ok": true, "id": id, "to": resolved, "account": account})
		return
	}
	fmt.Printf("sent to %s  (id=%s, account: %s)\n", resolved, id, account)
}

func cmdWADiscover(args []string) {
	fs := flag.NewFlagSet("whatsapp discover", flag.ExitOnError)
	account := fs.String("account", "personal", "WhatsApp account whose store to dump")
	var c common
	c.attach(fs)
	flags, _ := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)

	wa := whatsapp.New(*account)
	chats, err := wa.Chats(0, "")
	if err != nil {
		fatal("%v", err)
	}
	if c.jsonOut {
		emitJSON(chats)
		return
	}
	for _, ch := range chats {
		kind := "dm"
		if ch.IsGroup() {
			kind = "group"
		}
		fmt.Printf("%-6s  %s  %s\n", kind, ch.JID, ch.Name)
	}
}

const statusTimeout = 25 * time.Second

type statusResult struct {
	Source  string `json:"source"`
	Account string `json:"account"`
	OK      bool   `json:"ok"`
	Status  string `json:"status"`
	Newest  string `json:"newest"`
	Detail  string `json:"detail"`
}

type statusCheck struct {
	Source  string
	Account string
	Run     func() statusResult
}

func cmdStatus(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	var c common
	c.attach(fs)
	flags, _ := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)

	m := c.loadMapping()
	var client *slack.Client
	var slackErr error
	if cfg, err := slack.LoadConfig(c.tokensPath); err != nil {
		slackErr = err
	} else {
		client = slack.New(cfg)
	}

	results := runStatusChecks(statusChecks(m, client, slackErr))
	if c.jsonOut {
		emitJSON(results)
	} else {
		printStatusRows(results)
	}
	os.Exit(statusExitCode(results))
}

func statusExitCode(results []statusResult) int {
	for _, r := range results {
		if !r.OK {
			return 1
		}
	}
	return 0
}

func statusChecks(m *slack.Mapping, client *slack.Client, slackErr error) []statusCheck {
	var checks []statusCheck
	for _, r := range slackTeamsToCheck(m) {
		team := r.Team
		checks = append(checks, statusCheck{
			Source:  "slack",
			Account: firstNonEmpty(r.Workspace, r.Team),
			Run:     func() statusResult { return slackStatusResult(client, slackErr, team) },
		})
	}
	for _, acc := range gmailAccountsToCheck(m) {
		checks = append(checks, statusCheck{
			Source:  "gmail",
			Account: acc,
			Run:     func() statusResult { return gmailStatusResult(acc) },
		})
	}
	for _, acc := range waAccountsToCheck(m) {
		checks = append(checks, statusCheck{
			Source:  "whatsapp",
			Account: acc,
			Run:     func() statusResult { return whatsappStatusResult(acc) },
		})
	}
	checks = append(checks, statusCheck{Source: "superhuman", Account: "mcp", Run: superhumanStatusResult})
	return checks
}

func runStatusChecks(checks []statusCheck) []statusResult {
	results := make([]statusResult, len(checks))
	var wg sync.WaitGroup
	for i, chk := range checks {
		wg.Add(1)
		go func(i int, chk statusCheck) {
			defer wg.Done()
			res := chk.Run()
			res.Source, res.Account = chk.Source, chk.Account
			results[i] = res
		}(i, chk)
	}
	wg.Wait()
	return results
}

func slackTeamsToCheck(m *slack.Mapping) []slack.ChannelRef {
	byTeam := map[string]slack.ChannelRef{}
	for _, name := range m.ProjectNames() {
		p, _ := m.Project(name)
		for _, r := range p.Slack {
			byTeam[r.Team] = r
		}
	}
	refs := make([]slack.ChannelRef, 0, len(byTeam))
	for _, r := range byTeam {
		refs = append(refs, r)
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Team < refs[j].Team })
	return refs
}

func gmailAccountsToCheck(m *slack.Mapping) []string {
	seen := map[string]bool{"work": true, "personal": true}
	for _, name := range m.ProjectNames() {
		p, _ := m.Project(name)
		acc := p.Gmail.Account
		if acc == "" {
			acc = "personal"
		}
		seen[acc] = true
	}
	return sortedAccountNames(seen)
}

func waAccountsToCheck(m *slack.Mapping) []string {
	seen := map[string]bool{"personal": true}
	for _, name := range m.ProjectNames() {
		p, _ := m.Project(name)
		for _, r := range p.WhatsApp {
			seen[waAccountOf(r.Account)] = true
		}
	}
	return sortedAccountNames(seen)
}

func sortedAccountNames(set map[string]bool) []string {
	names := make([]string, 0, len(set))
	for n, ok := range set {
		if ok {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

func slackStatusResult(client *slack.Client, cfgErr error, team string) statusResult {
	res := statusResult{Status: "error"}
	if client == nil {
		res.Detail = oneLine("load tokens: " + cfgErr.Error())
		return res
	}
	user, err := client.AuthTest(team)
	if err != nil {
		res.Detail = oneLine(err.Error())
		return res
	}
	res.OK, res.Status = true, "ok"
	res.Detail = "user " + user
	return res
}

func gmailStatusResult(account string) statusResult {
	res := statusResult{Status: "error"}
	ctx, cancel := context.WithTimeout(context.Background(), statusTimeout)
	defer cancel()
	out, err := runGws(ctx, account, "users", "messages", "list", "--params", `{"userId":"me","maxResults":1}`, "--format", "json")
	if err != nil {
		res.Detail = oneLine(err.Error())
		return res
	}
	var list struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		res.Detail = oneLine(fmt.Sprintf("parse list: %v", err))
		return res
	}
	if len(list.Messages) == 0 {
		res.OK, res.Status, res.Detail = true, "ok", "no messages"
		return res
	}
	id := list.Messages[0].ID
	out, err = runGws(ctx, account, "users", "messages", "get", "--params", fmt.Sprintf(`{"userId":"me","id":%q}`, id), "--format", "json")
	if err != nil {
		res.Detail = oneLine(err.Error())
		return res
	}
	var msg struct {
		InternalDate string `json:"internalDate"`
	}
	if err := json.Unmarshal(out, &msg); err != nil {
		res.Detail = oneLine(fmt.Sprintf("parse message %s: %v", id, err))
		return res
	}
	res.OK, res.Status = true, "ok"
	res.Newest = gwsDate(msg.InternalDate)
	res.Detail = "id " + id
	return res
}

func gwsDate(ms string) string {
	n, err := strconv.ParseInt(ms, 10, 64)
	if err != nil || n == 0 {
		return ""
	}
	return time.UnixMilli(n).UTC().Format(time.RFC3339)
}

func whatsappStatusResult(account string) statusResult {
	res := statusResult{Status: "error"}
	wa := whatsapp.New(account)
	wa.Timeout = statusTimeout
	auth, err := wa.AuthStatus()
	if err != nil {
		res.Detail = oneLine(err.Error())
		return res
	}
	if auth.Authenticated {
		res.OK, res.Status = true, "linked"
		res.Detail = firstNonEmpty(auth.LinkedJID, auth.Phone)
	} else {
		res.Status = "logged_out"
	}
	if chats, err := wa.Chats(1, ""); err == nil && len(chats) > 0 {
		res.Newest = chats[0].LastMessageAt.UTC().Format(time.RFC3339)
	}
	return res
}

func printStatusRows(results []statusResult) {
	dash := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	srcW, accW, stW, newW := len("SOURCE"), len("ACCOUNT"), len("STATUS"), len("NEWEST")
	for _, r := range results {
		srcW = max(srcW, len(r.Source))
		accW = max(accW, len(r.Account))
		stW = max(stW, len(r.Status))
		newW = max(newW, len(r.Newest))
	}
	fmt.Printf("%-*s  %-*s  %-*s  %-*s  %s\n", srcW, "SOURCE", accW, "ACCOUNT", stW, "STATUS", newW, "NEWEST", "DETAIL")
	for _, r := range results {
		fmt.Printf("%-*s  %-*s  %-*s  %-*s  %s\n", srcW, r.Source, accW, r.Account, stW, r.Status, newW, dash(r.Newest), dash(r.Detail))
	}
}

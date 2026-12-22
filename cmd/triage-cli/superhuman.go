package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/valentin-yeo/triage/internal/slack"
	"github.com/valentin-yeo/triage/internal/superhuman"
)

const shSubcommands = "accounts|inbox|search|ask|read|message|drafts|draft|discard-draft|archive|calendar|tools|call"

var shDeniedTools = map[string]bool{
	"send_draft":                    true,
	"undo_send":                     true,
	"trash_thread":                  true,
	"mark_spam":                     true,
	"unsubscribe":                   true,
	"add_account":                   true,
	"remove_account":                true,
	"set_default_account":           true,
	"share_thread":                  true,
	"unshare_thread":                true,
	"invite_teammate":               true,
	"create_shared_thread_comment":  true,
	"delete_shared_thread_comment":  true,
	"react_shared_thread_comment":   true,
	"unreact_shared_thread_comment": true,
	"create_or_update_event":        true,
	"delete_event":                  true,
	"set_rsvp_event":                true,
	"update_settings":               true,
	"update_personalization":        true,
}

var shReadPrefixes = []string{"list_", "get_", "query_", "preview_"}

type shCaller interface {
	CallTool(ctx context.Context, name string, args map[string]any, idempotent bool) (json.RawMessage, error)
	ListTools(ctx context.Context) ([]superhuman.Tool, error)
}

var shNewClient = func() shCaller { return superhuman.FromEnv() }

type shRequest struct {
	Tool      string
	Args      map[string]any
	Write     bool
	ListTools bool
	JSON      bool
	Render    func(w io.Writer, raw json.RawMessage) error
}

type shEnv struct {
	Stdin io.Reader
	Now   time.Time
}

func cmdSuperhuman(args []string) {
	if len(args) == 0 {
		fatal("superhuman: missing subcommand (%s)", shSubcommands)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	err := superhumanMain(ctx, args[0], args[1:], shEnv{Stdin: os.Stdin, Now: time.Now()}, os.Stdout, shNewClient)
	if errors.Is(err, flag.ErrHelp) {
		usage()
		return
	}
	if err != nil {
		fatal("superhuman %s: %v", args[0], err)
	}
}

func superhumanMain(ctx context.Context, sub string, args []string, env shEnv, out io.Writer, newClient func() shCaller) error {
	req, err := parseSuperhuman(sub, args, env)
	if err != nil {
		return err
	}
	return runSuperhuman(ctx, newClient(), req, out)
}

func runSuperhuman(ctx context.Context, c shCaller, req shRequest, out io.Writer) error {
	var raw json.RawMessage
	if req.ListTools {
		tools, err := c.ListTools(ctx)
		if err != nil {
			return err
		}
		raw, err = json.Marshal(map[string]any{"tools": tools})
		if err != nil {
			return err
		}
	} else {
		var err error
		raw, err = c.CallTool(ctx, req.Tool, req.Args, !req.Write)
		if err != nil {
			return err
		}
		if req.Tool == "list_accounts" {
			raw = shDropRetiredAccounts(raw)
		}
	}
	if req.JSON || req.Render == nil {
		return shWriteJSON(out, raw)
	}
	return req.Render(out, raw)
}

func shWriteJSON(out io.Writer, raw json.RawMessage) error {
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		_, err = out.Write(append(raw, '\n'))
		return err
	}
	buf.WriteByte('\n')
	_, err := out.Write(buf.Bytes())
	return err
}

type shStrings []string

func (s *shStrings) String() string { return strings.Join(*s, ",") }

func (s *shStrings) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			*s = append(*s, p)
		}
	}
	return nil
}

type shFlags struct {
	fs       *flag.FlagSet
	account  string
	project  string
	channels string
	json     bool
}

func newSHFlags(name string, withAccount bool) *shFlags {
	f := &shFlags{fs: flag.NewFlagSet("superhuman "+name, flag.ContinueOnError)}
	f.fs.SetOutput(io.Discard)
	f.fs.BoolVar(&f.json, "json", false, "emit raw JSON")
	if withAccount {
		f.fs.StringVar(&f.account, "account", "", "account email or configured alias")
		f.fs.StringVar(&f.project, "project", "", "project whose Gmail account to act as")
		f.fs.StringVar(&f.channels, "channels", defaultConfigFile("triage-channels.json"), "path to triage-channels.json")
	}
	return f
}

func (f *shFlags) parse(args []string) ([]string, error) {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			positional = append(positional, a)
			continue
		}
		flags = append(flags, a)
		name := strings.TrimLeft(a, "-")
		if strings.Contains(name, "=") {
			continue
		}
		fl := f.fs.Lookup(name)
		if fl == nil {
			continue
		}
		if b, ok := fl.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			flags = append(flags, args[i+1])
			i++
		}
	}
	if err := f.fs.Parse(flags); err != nil {
		return nil, err
	}
	return positional, nil
}

func (f *shFlags) actingEmail() (string, error) {
	acc := strings.TrimSpace(f.account)
	if acc == "" && f.project != "" {
		m, err := slack.LoadMapping(f.channels)
		if err != nil {
			return "", fmt.Errorf("load channels: %w", err)
		}
		cfg, err := projectGmailConfig(m, f.project)
		if err != nil {
			return "", err
		}
		acc = cfg.Account
	}
	return shResolveAccount(acc)
}

type shAccountsConfig struct {
	Aliases map[string]string `json:"aliases"`
	Retired []string          `json:"retired"`
}

func shAccountsConfigPath() string {
	if p := os.Getenv("TRIAGE_SUPERHUMAN_ACCOUNTS"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "triage", "superhuman-accounts.json")
}

func shLoadAccounts() (map[string]string, map[string]bool) {
	aliases := map[string]string{}
	retired := map[string]bool{}
	path := shAccountsConfigPath()
	if path == "" {
		return aliases, retired
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return aliases, retired
	}
	var cfg shAccountsConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return aliases, retired
	}
	for k, v := range cfg.Aliases {
		if key := strings.ToLower(strings.TrimSpace(k)); key != "" {
			aliases[key] = strings.TrimSpace(v)
		}
	}
	for _, r := range cfg.Retired {
		if email := strings.ToLower(strings.TrimSpace(r)); email != "" {
			retired[email] = true
		}
	}
	return aliases, retired
}

func shIsRetiredAccount(email string) bool {
	_, retired := shLoadAccounts()
	return retired[strings.ToLower(strings.TrimSpace(email))]
}

func shResolveAccount(acc string) (string, error) {
	acc = strings.TrimSpace(acc)
	aliases, retired := shLoadAccounts()
	if email, ok := aliases[strings.ToLower(acc)]; ok {
		acc = email
	} else if acc != "" && !strings.Contains(acc, "@") {
		return "", fmt.Errorf("unknown account %q: use an email address or a configured alias", acc)
	}
	if retired[strings.ToLower(strings.TrimSpace(acc))] {
		return "", fmt.Errorf("account %s is retired in triage-cli", acc)
	}
	return acc, nil
}

func (f *shFlags) baseArgs() (map[string]any, error) {
	acting, err := f.actingEmail()
	if err != nil {
		return nil, err
	}
	args := map[string]any{}
	if acting != "" {
		args["acting_email"] = acting
	}
	return args, nil
}

func shLimit(n, hi int) (int, error) {
	if n < 1 || n > hi {
		return 0, fmt.Errorf("--limit must be between 1 and %d", hi)
	}
	return n, nil
}

func parseSuperhuman(sub string, args []string, env shEnv) (shRequest, error) {
	switch sub {
	case "accounts":
		return shParseAccounts(args)
	case "inbox":
		return shParseInbox(args)
	case "search":
		return shParseSearch(args)
	case "ask":
		return shParseAsk(args)
	case "read":
		return shParseRead(args)
	case "message":
		return shParseMessage(args)
	case "drafts":
		return shParseDrafts(args)
	case "draft":
		return shParseDraft(args, env)
	case "discard-draft":
		return shParseDiscard(args)
	case "archive":
		return shParseArchive(args)
	case "calendar":
		return shParseCalendar(args, env)
	case "tools":
		return shParseTools(args)
	case "call":
		return shParseCall(args, env)
	case "-h", "--help", "help":
		return shRequest{}, flag.ErrHelp
	}
	return shRequest{}, fmt.Errorf("unknown subcommand %q (%s)", sub, shSubcommands)
}

func shParseAccounts(args []string) (shRequest, error) {
	f := newSHFlags("accounts", false)
	if _, err := f.parse(args); err != nil {
		return shRequest{}, err
	}
	return shRequest{Tool: "list_accounts", Args: map[string]any{}, JSON: f.json, Render: shRenderAccounts}, nil
}

func shParseInbox(args []string) (shRequest, error) {
	f := newSHFlags("inbox", true)
	unread := f.fs.Bool("unread", false, "only unread threads")
	split := f.fs.String("split", "", "Superhuman split name")
	limit := f.fs.Int("limit", 25, "max threads (1-50)")
	cursor := f.fs.String("cursor", "", "next_cursor from a previous page")
	if _, err := f.parse(args); err != nil {
		return shRequest{}, err
	}
	a, err := f.baseArgs()
	if err != nil {
		return shRequest{}, err
	}
	if a["limit"], err = shLimit(*limit, 50); err != nil {
		return shRequest{}, err
	}
	if *split != "" {
		a["split"] = *split
	} else {
		a["labels"] = []string{"INBOX"}
	}
	if *unread {
		a["is_unread"] = true
	}
	if *cursor != "" {
		a["cursor"] = *cursor
	}
	return shRequest{Tool: "list_threads", Args: a, JSON: f.json, Render: shRenderThreads}, nil
}

func shParseSearch(args []string) (shRequest, error) {
	f := newSHFlags("search", true)
	var from, to, labels shStrings
	f.fs.Var(&from, "from", "sender address substring (repeatable, comma-separated)")
	f.fs.Var(&to, "to", "recipient address substring (repeatable, comma-separated)")
	f.fs.Var(&labels, "label", "label (repeatable)")
	subject := f.fs.String("subject", "", "subject substring")
	body := f.fs.String("body", "", "body substring")
	unread := f.fs.Bool("unread", false, "only unread threads")
	start := f.fs.String("start", "", "on or after this date (ISO 8601)")
	end := f.fs.String("end", "", "on or before this date (ISO 8601)")
	limit := f.fs.Int("limit", 25, "max threads (1-50)")
	cursor := f.fs.String("cursor", "", "next_cursor from a previous page")
	rest, err := f.parse(args)
	if err != nil {
		return shRequest{}, err
	}
	a, err := f.baseArgs()
	if err != nil {
		return shRequest{}, err
	}
	if a["limit"], err = shLimit(*limit, 50); err != nil {
		return shRequest{}, err
	}
	query := strings.TrimSpace(strings.Join(rest, " "))
	if query != "" && *body != "" {
		return shRequest{}, errors.New("give the body text either as --body or as the query, not both")
	}
	if query != "" {
		*body = query
	}
	set := func(key, v string) {
		if v != "" {
			a[key] = v
		}
	}
	set("subject_contains", *subject)
	set("body_contains", *body)
	set("start_date", *start)
	set("end_date", *end)
	set("cursor", *cursor)
	if len(from) > 0 {
		a["from"] = []string(from)
	}
	if len(to) > 0 {
		a["to"] = []string(to)
	}
	if len(labels) > 0 {
		a["labels"] = []string(labels)
	}
	if *unread {
		a["is_unread"] = true
	}
	return shRequest{Tool: "list_threads", Args: a, JSON: f.json, Render: shRenderThreads}, nil
}

func shParseAsk(args []string) (shRequest, error) {
	f := newSHFlags("ask", true)
	rest, err := f.parse(args)
	if err != nil {
		return shRequest{}, err
	}
	question := strings.TrimSpace(strings.Join(rest, " "))
	if question == "" {
		return shRequest{}, errors.New("need a question")
	}
	a, err := f.baseArgs()
	if err != nil {
		return shRequest{}, err
	}
	a["question"] = question
	return shRequest{Tool: "query_email_and_calendar", Args: a, JSON: f.json, Render: shRenderAnswer}, nil
}

func shOneID(rest []string, what string) (string, error) {
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return "", fmt.Errorf("need exactly one <%s>", what)
	}
	return strings.TrimSpace(rest[0]), nil
}

func shParseRead(args []string) (shRequest, error) {
	f := newSHFlags("read", true)
	limit := f.fs.Int("limit", 20, "max messages (1-100)")
	drafts := f.fs.Bool("drafts", false, "include draft messages")
	comments := f.fs.Bool("comments", false, "include team comments")
	rest, err := f.parse(args)
	if err != nil {
		return shRequest{}, err
	}
	id, err := shOneID(rest, "thread-id")
	if err != nil {
		return shRequest{}, err
	}
	a, err := f.baseArgs()
	if err != nil {
		return shRequest{}, err
	}
	if a["message_limit"], err = shLimit(*limit, 100); err != nil {
		return shRequest{}, err
	}
	a["thread_id"] = id
	a["include_drafts"] = *drafts
	a["include_comments"] = *comments
	return shRequest{Tool: "get_thread", Args: a, JSON: f.json, Render: shRenderThread}, nil
}

func shParseMessage(args []string) (shRequest, error) {
	f := newSHFlags("message", true)
	rawHTML := f.fs.Bool("html", false, "include the raw HTML body")
	rest, err := f.parse(args)
	if err != nil {
		return shRequest{}, err
	}
	id, err := shOneID(rest, "message-id")
	if err != nil {
		return shRequest{}, err
	}
	a, err := f.baseArgs()
	if err != nil {
		return shRequest{}, err
	}
	a["message_id"] = id
	if *rawHTML {
		a["include_raw_html"] = true
	}
	return shRequest{Tool: "get_message", Args: a, JSON: f.json, Render: shRenderMessage}, nil
}

func shParseDrafts(args []string) (shRequest, error) {
	f := newSHFlags("drafts", true)
	thread := f.fs.String("thread", "", "only drafts on this thread")
	limit := f.fs.Int("limit", 25, "max drafts (1-50)")
	cursor := f.fs.String("cursor", "", "next_cursor from a previous page")
	if _, err := f.parse(args); err != nil {
		return shRequest{}, err
	}
	a, err := f.baseArgs()
	if err != nil {
		return shRequest{}, err
	}
	if a["limit"], err = shLimit(*limit, 50); err != nil {
		return shRequest{}, err
	}
	if *thread != "" {
		a["thread_id"] = *thread
	}
	if *cursor != "" {
		a["cursor"] = *cursor
	}
	return shRequest{Tool: "list_drafts", Args: a, JSON: f.json, Render: shRenderDrafts}, nil
}

var shDraftTypes = map[string]bool{"new": true, "reply": true, "reply_all": true, "forward": true}

func shParseDraft(args []string, env shEnv) (shRequest, error) {
	f := newSHFlags("draft", true)
	kind := f.fs.String("type", "", "new|reply|reply_all|forward")
	thread := f.fs.String("thread", "", "thread to reply to or forward")
	message := f.fs.String("message", "", "message in the thread to reply to")
	draftID := f.fs.String("draft", "", "existing draft to update")
	var to, cc, bcc shStrings
	f.fs.Var(&to, "to", "recipients (comma-separated)")
	f.fs.Var(&cc, "cc", "CC recipients (comma-separated)")
	f.fs.Var(&bcc, "bcc", "BCC recipients (comma-separated)")
	subject := f.fs.String("subject", "", "subject line")
	body := f.fs.String("body", "", "exact body text")
	bodyFile := f.fs.String("body-file", "", "read the body from a file (- for stdin)")
	isHTML := f.fs.Bool("html", false, "body is already HTML")
	instructions := f.fs.String("instructions", "", "what the draft should say, written in your style by Superhuman")
	rest, err := f.parse(args)
	if err != nil {
		return shRequest{}, err
	}
	if len(rest) > 0 {
		return shRequest{}, fmt.Errorf("unexpected argument %q (use --body or --instructions)", rest[0])
	}
	if *body != "" && *bodyFile != "" {
		return shRequest{}, errors.New("use --body or --body-file, not both")
	}
	if *bodyFile != "" {
		var data []byte
		if *bodyFile == "-" {
			data, err = io.ReadAll(env.Stdin)
		} else {
			data, err = os.ReadFile(*bodyFile)
		}
		if err != nil {
			return shRequest{}, fmt.Errorf("read body: %w", err)
		}
		*body = string(data)
	}
	if strings.TrimSpace(*body) == "" && strings.TrimSpace(*instructions) == "" {
		return shRequest{}, errors.New("need --body, --body-file or --instructions")
	}
	t := *kind
	if t == "" {
		t = "new"
		if *thread != "" || *message != "" {
			t = "reply"
		}
	}
	if !shDraftTypes[t] {
		return shRequest{}, fmt.Errorf("--type %q: use new, reply, reply_all or forward", t)
	}
	a, err := f.baseArgs()
	if err != nil {
		return shRequest{}, err
	}
	a["type"] = t
	set := func(key, v string) {
		if v != "" {
			a[key] = v
		}
	}
	set("thread_id", *thread)
	set("message_id", *message)
	set("draft_id", *draftID)
	set("subject", *subject)
	set("instructions", strings.TrimSpace(*instructions))
	if strings.TrimSpace(*body) != "" {
		if *isHTML {
			a["body"] = *body
		} else {
			a["body"] = shTextToHTML(*body)
		}
	}
	if len(to) > 0 {
		a["to"] = []string(to)
	}
	if len(cc) > 0 {
		a["cc"] = []string(cc)
	}
	if len(bcc) > 0 {
		a["bcc"] = []string(bcc)
	}
	return shRequest{Tool: "create_or_update_draft", Args: a, Write: true, JSON: f.json, Render: shRenderDraftSaved}, nil
}

func shTextToHTML(text string) string {
	text = strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	return strings.ReplaceAll(html.EscapeString(text), "\n", "<br>")
}

func shParseDiscard(args []string) (shRequest, error) {
	f := newSHFlags("discard-draft", true)
	rest, err := f.parse(args)
	if err != nil {
		return shRequest{}, err
	}
	id, err := shOneID(rest, "draft-id")
	if err != nil {
		return shRequest{}, err
	}
	a, err := f.baseArgs()
	if err != nil {
		return shRequest{}, err
	}
	a["draft_id"] = id
	return shRequest{Tool: "discard_draft", Args: a, Write: true, JSON: f.json, Render: shRenderDone("discarded draft " + id)}, nil
}

func shParseArchive(args []string) (shRequest, error) {
	f := newSHFlags("archive", true)
	last := f.fs.String("last-message", "", "id of the newest message in the thread")
	rest, err := f.parse(args)
	if err != nil {
		return shRequest{}, err
	}
	id, err := shOneID(rest, "thread-id")
	if err != nil {
		return shRequest{}, err
	}
	if *last == "" {
		return shRequest{}, errors.New("need --last-message <msg-id> (last_message_id from inbox or read)")
	}
	a, err := f.baseArgs()
	if err != nil {
		return shRequest{}, err
	}
	a["thread_id"] = id
	a["last_message_id"] = *last
	a["mark_done"] = true
	return shRequest{Tool: "update_thread", Args: a, JSON: f.json, Render: shRenderDone("archived thread " + id)}, nil
}

func shParseCalendar(args []string, env shEnv) (shRequest, error) {
	f := newSHFlags("calendar", true)
	start := f.fs.String("start", "", "range start, RFC3339 (default today 00:00Z)")
	end := f.fs.String("end", "", "range end, RFC3339 (default start + 7 days)")
	query := f.fs.String("query", "", "filter on title, location, people")
	limit := f.fs.Int("limit", 50, "max events (1-250)")
	if _, err := f.parse(args); err != nil {
		return shRequest{}, err
	}
	a, err := f.baseArgs()
	if err != nil {
		return shRequest{}, err
	}
	if a["max_results"], err = shLimit(*limit, 250); err != nil {
		return shRequest{}, err
	}
	now := env.Now
	if now.IsZero() {
		now = time.Now()
	}
	from := *start
	if from == "" {
		y, m, d := now.UTC().Date()
		from = time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	}
	until := *end
	if until == "" {
		t, perr := time.Parse(time.RFC3339, from)
		if perr != nil {
			t, perr = time.Parse("2006-01-02", from)
		}
		if perr != nil {
			return shRequest{}, fmt.Errorf("--start %q is not RFC3339; give --end too", from)
		}
		until = t.Add(7 * 24 * time.Hour).Format(time.RFC3339)
	}
	a["start_date"] = from
	a["end_date"] = until
	if *query != "" {
		a["query"] = *query
	}
	return shRequest{Tool: "list_calendar_events", Args: a, JSON: f.json, Render: shRenderEvents}, nil
}

func shParseTools(args []string) (shRequest, error) {
	f := newSHFlags("tools", false)
	if _, err := f.parse(args); err != nil {
		return shRequest{}, err
	}
	return shRequest{ListTools: true, JSON: f.json, Render: shRenderTools}, nil
}

func shNormalizeTool(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.TrimPrefix(n, "mcp__superhuman__")
	return strings.ReplaceAll(n, "-", "_")
}

func shDenied(name string) error {
	if shDeniedTools[shNormalizeTool(name)] {
		return fmt.Errorf("tool %q is disabled: sending and destructive Superhuman actions are blocked in triage-cli (drafts only; send from Superhuman yourself)", name)
	}
	return nil
}

func shDeniedArgs(name string, a map[string]any) error {
	if name != "update_thread" {
		return nil
	}
	if _, ok := a["move_to_folder"]; ok {
		return errors.New("update_thread move_to_folder is blocked in triage-cli (it can trash or spam a thread); use archive")
	}
	labels, _ := a["add_labels"].([]any)
	for _, l := range labels {
		if s, _ := l.(string); strings.EqualFold(s, "TRASH") || strings.EqualFold(s, "SPAM") {
			return fmt.Errorf("update_thread add_labels %q is blocked in triage-cli (sending and destructive actions are disabled)", s)
		}
	}
	return nil
}

func shParseCall(args []string, env shEnv) (shRequest, error) {
	f := newSHFlags("call", true)
	argsJSON := f.fs.String("args", "", "tool arguments as a JSON object")
	argsFile := f.fs.String("args-file", "", "read tool arguments from a file (- for stdin)")
	rest, err := f.parse(args)
	if err != nil {
		return shRequest{}, err
	}
	if len(rest) != 1 {
		return shRequest{}, errors.New("need exactly one <tool-name>")
	}
	name := shNormalizeTool(rest[0])
	if err := shDenied(rest[0]); err != nil {
		return shRequest{}, err
	}
	if *argsJSON != "" && *argsFile != "" {
		return shRequest{}, errors.New("use --args or --args-file, not both")
	}
	raw := []byte(*argsJSON)
	if *argsFile != "" {
		if *argsFile == "-" {
			raw, err = io.ReadAll(env.Stdin)
		} else {
			raw, err = os.ReadFile(*argsFile)
		}
		if err != nil {
			return shRequest{}, fmt.Errorf("read args: %w", err)
		}
	}
	a := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil || a == nil {
			return shRequest{}, errors.New("--args must be a JSON object")
		}
	}
	if err := shDeniedArgs(name, a); err != nil {
		return shRequest{}, err
	}
	if _, ok := a["acting_email"]; !ok {
		acting, err := f.actingEmail()
		if err != nil {
			return shRequest{}, err
		}
		if acting != "" {
			a["acting_email"] = acting
		}
	}
	write := true
	for _, p := range shReadPrefixes {
		if strings.HasPrefix(name, p) {
			write = false
		}
	}
	return shRequest{Tool: name, Args: a, Write: write, JSON: true}, nil
}

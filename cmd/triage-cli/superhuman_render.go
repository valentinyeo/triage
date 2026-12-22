package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/valentin-yeo/triage/internal/superhuman"
)

type shObj = map[string]any

func shStr(m shObj, keys ...string) string {
	for _, k := range keys {
		switch v := m[k].(type) {
		case string:
			if v != "" {
				return v
			}
		case []any:
			var parts []string
			for _, x := range v {
				if s, ok := x.(string); ok {
					parts = append(parts, s)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, ", ")
			}
		case map[string]any:
			if s := shStr(v, "email", "name"); s != "" {
				return s
			}
		}
	}
	return ""
}

func shList(m shObj, key string) []shObj {
	arr, _ := m[key].([]any)
	out := make([]shObj, 0, len(arr))
	for _, x := range arr {
		if o, ok := x.(map[string]any); ok {
			out = append(out, o)
		}
	}
	return out
}

func shHas(m shObj, key, want string) bool {
	arr, _ := m[key].([]any)
	for _, x := range arr {
		if s, _ := x.(string); s == want {
			return true
		}
	}
	return false
}

func shDecode(raw json.RawMessage) (shObj, error) {
	var m shObj
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errors.New("unexpected Superhuman reply; rerun with --json")
	}
	return m, nil
}

func shWhen(s string) string {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format("2006-01-02 15:04")
	}
	return s
}

func shMore(w io.Writer, m shObj) {
	if c := shStr(m, "next_cursor"); c != "" {
		fmt.Fprintf(w, "(more: --cursor %s)\n", c)
	}
}

func shRenderAccounts(w io.Writer, raw json.RawMessage) error {
	m, err := shDecode(shDropRetiredAccounts(raw))
	if err != nil {
		return err
	}
	accounts := shList(m, "accounts")
	if len(accounts) == 0 {
		fmt.Fprintln(w, "(no linked accounts)")
	}
	for _, a := range accounts {
		mark := ""
		if p, _ := a["isPrimary"].(bool); p {
			mark = "  (primary)"
		}
		fmt.Fprintf(w, "%s%s\n", shStr(a, "accountEmail", "email"), mark)
	}
	return nil
}

func shDropRetiredAccounts(raw json.RawMessage) json.RawMessage {
	m, err := shDecode(raw)
	if err != nil {
		return raw
	}
	listed := shList(m, "accounts")
	kept := make([]any, 0, len(listed))
	for _, a := range listed {
		if !shIsRetiredAccount(shStr(a, "accountEmail", "email")) {
			kept = append(kept, a)
		}
	}
	if len(kept) == len(listed) {
		return raw
	}
	m["accounts"] = kept
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

func shRenderThreads(w io.Writer, raw json.RawMessage) error {
	m, err := shDecode(raw)
	if err != nil {
		return err
	}
	threads := shList(m, "threads")
	if len(threads) == 0 {
		fmt.Fprintln(w, "(no threads)")
	}
	for _, t := range threads {
		from := ""
		if msgs := shList(t, "messages"); len(msgs) > 0 {
			from = shStr(msgs[len(msgs)-1], "from")
		}
		if from == "" {
			from = shStr(t, "participants")
		}
		unread := " "
		if shHas(t, "labels", "UNREAD") {
			unread = "*"
		}
		fmt.Fprintf(w, "%s %s  %s  %s\n", unread, shWhen(shStr(t, "last_message_at")), from, firstNonEmpty(shStr(t, "subject"), "(no subject)"))
		fmt.Fprintf(w, "    thread %s  last %s\n", shStr(t, "thread_id"), shStr(t, "last_message_id"))
		if s := shPlain(shStr(t, "snippet")); s != "" {
			fmt.Fprintf(w, "    %s\n", clipRunes(oneLine(s), 160))
		}
	}
	shMore(w, m)
	return nil
}

func shRenderThread(w io.Writer, raw json.RawMessage) error {
	m, err := shDecode(raw)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "%s\n", firstNonEmpty(shStr(m, "subject"), "(no subject)"))
	fmt.Fprintf(w, "thread %s  last %s\n", shStr(m, "thread_id"), shStr(m, "last_message_id"))
	for _, msg := range shList(m, "messages") {
		shWriteMessage(w, msg)
	}
	for _, c := range shList(m, "comments") {
		fmt.Fprintf(w, "\n# comment %s  %s\n%s\n", shStr(c, "author", "from", "author_email"), shWhen(shStr(c, "created_at", "sent_at")), shPlain(shStr(c, "body", "text", "content")))
	}
	return nil
}

func shWriteMessage(w io.Writer, msg shObj) {
	fmt.Fprintf(w, "\n--- %s  %s\n", shWhen(shStr(msg, "sent_at")), shStr(msg, "from"))
	if to := shStr(msg, "to"); to != "" {
		fmt.Fprintf(w, "to: %s\n", to)
	}
	if cc := shStr(msg, "cc"); cc != "" {
		fmt.Fprintf(w, "cc: %s\n", cc)
	}
	fmt.Fprintf(w, "message %s\n", shStr(msg, "message_id"))
	if n := len(shList(msg, "attachments")); n > 0 {
		fmt.Fprintf(w, "attachments: %d\n", n)
	}
	fmt.Fprintf(w, "\n%s\n", shPlain(shStr(msg, "body", "snippet")))
}

func shRenderMessage(w io.Writer, raw json.RawMessage) error {
	m, err := shDecode(raw)
	if err != nil {
		return err
	}
	msg := m
	if inner, ok := m["message"].(map[string]any); ok {
		msg = inner
	}
	fmt.Fprintf(w, "%s\n", firstNonEmpty(shStr(msg, "subject"), "(no subject)"))
	fmt.Fprintf(w, "thread %s\n", shStr(msg, "thread_id"))
	shWriteMessage(w, msg)
	if h := shStr(msg, "raw_html", "html", "body_html"); h != "" {
		fmt.Fprintf(w, "\n--- raw html\n%s\n", h)
	}
	return nil
}

func shRenderDrafts(w io.Writer, raw json.RawMessage) error {
	m, err := shDecode(raw)
	if err != nil {
		return err
	}
	drafts := shList(m, "drafts")
	if len(drafts) == 0 {
		fmt.Fprintln(w, "(no drafts)")
	}
	for _, d := range drafts {
		fmt.Fprintf(w, "%s  %-9s  to %s  %s\n", shWhen(shStr(d, "updated_at")), shStr(d, "action"), firstNonEmpty(shStr(d, "to"), "-"), firstNonEmpty(shStr(d, "subject"), "(no subject)"))
		fmt.Fprintf(w, "    draft %s  thread %s\n", shStr(d, "draft_id"), shStr(d, "thread_id"))
		if s := shStr(d, "snippet"); s != "" {
			fmt.Fprintf(w, "    %s\n", clipRunes(oneLine(s), 160))
		}
	}
	shMore(w, m)
	return nil
}

func shRenderDraftSaved(w io.Writer, raw json.RawMessage) error {
	m, err := shDecode(raw)
	if err != nil {
		return err
	}
	d := m
	if inner, ok := m["draft"].(map[string]any); ok {
		d = inner
	}
	fmt.Fprintf(w, "draft saved, not sent: draft %s  thread %s\n", shStr(d, "draft_id", "id"), shStr(d, "thread_id"))
	if to := shStr(d, "to"); to != "" {
		fmt.Fprintf(w, "to: %s\n", to)
	}
	if s := shStr(d, "subject"); s != "" {
		fmt.Fprintf(w, "subject: %s\n", s)
	}
	if b := shPlain(shStr(d, "body", "snippet")); b != "" {
		fmt.Fprintf(w, "\n%s\n", b)
	}
	if note := shStr(m, "shared_conversation_note", "draft_share_label"); note != "" {
		fmt.Fprintf(w, "\nnote: %s\n", note)
	}
	return nil
}

func shRenderDone(msg string) func(io.Writer, json.RawMessage) error {
	return func(w io.Writer, _ json.RawMessage) error {
		_, err := fmt.Fprintln(w, msg)
		return err
	}
}

func shRenderAnswer(w io.Writer, raw json.RawMessage) error {
	m, err := shDecode(raw)
	if err != nil {
		return err
	}
	if s := shStr(m, "answer", "text", "response", "result"); s != "" {
		_, err := fmt.Fprintln(w, strings.TrimSpace(s))
		return err
	}
	return shWriteJSON(w, raw)
}

func shRenderEvents(w io.Writer, raw json.RawMessage) error {
	m, err := shDecode(raw)
	if err != nil {
		return err
	}
	events := shList(m, "events")
	if len(events) == 0 {
		fmt.Fprintln(w, "(no events)")
	}
	for _, e := range events {
		when := shStr(e, "start") + " → " + shStr(e, "end")
		if allDay, _ := e["is_all_day"].(bool); allDay {
			when = shStr(e, "start") + " (all day)"
		}
		line := fmt.Sprintf("%s  %s", when, firstNonEmpty(shStr(e, "title"), "(no title)"))
		if s := shStr(e, "my_status"); s != "" {
			line += "  [" + s + "]"
		}
		fmt.Fprintln(w, line)
		if loc := shStr(e, "location", "meeting_url"); loc != "" {
			fmt.Fprintf(w, "    %s\n", loc)
		}
	}
	if t, _ := m["truncated"].(bool); t {
		fmt.Fprintln(w, "(truncated: narrow the range)")
	}
	return nil
}

func shRenderTools(w io.Writer, raw json.RawMessage) error {
	var res struct {
		Tools []superhuman.Tool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return err
	}
	sort.Slice(res.Tools, func(i, j int) bool { return res.Tools[i].Name < res.Tools[j].Name })
	for _, t := range res.Tools {
		mark := ""
		if shDeniedTools[t.Name] {
			mark = "  [blocked]"
		}
		desc := t.Description
		if i := strings.IndexAny(desc, ".\n"); i > 0 {
			desc = desc[:i]
		}
		fmt.Fprintf(w, "%-34s %s%s\n", t.Name, clipRunes(desc, 100), mark)
	}
	return nil
}

var (
	shHTMLHint   = regexp.MustCompile(`(?i)<(!doctype|html|body|div|p|br|span|table|td|a)[\s>/]`)
	shHTMLBlocks = regexp.MustCompile(`(?is)<(style|script|head)\b.*?</(style|script|head)\s*>`)
	shHTMLBreaks = regexp.MustCompile(`(?i)<br\s*/?>|</(p|div|li|tr|h[1-6]|table)\s*>`)
	shHTMLTags   = regexp.MustCompile(`(?s)<[^>]*>`)
	shSpaces     = regexp.MustCompile(`[ \t\f\v\x{a0}]+`)
	shBlankLines = regexp.MustCompile(`\n\s*\n+`)
)

func shPlain(s string) string {
	if shHTMLHint.MatchString(s) {
		s = shHTMLBlocks.ReplaceAllString(s, " ")
		s = shHTMLBreaks.ReplaceAllString(s, "\n")
		s = shHTMLTags.ReplaceAllString(s, " ")
		s = html.UnescapeString(s)
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = shSpaces.ReplaceAllString(s, " ")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
	return strings.TrimSpace(shBlankLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func superhumanStatusResult() statusResult {
	res := statusResult{Status: "error"}
	ctx, cancel := context.WithTimeout(context.Background(), statusTimeout)
	defer cancel()
	raw, err := shNewClient().CallTool(ctx, "list_accounts", map[string]any{}, true)
	if err != nil {
		res.Detail = oneLine(err.Error())
		return res
	}
	m, err := shDecode(shDropRetiredAccounts(raw))
	if err != nil {
		res.Detail = oneLine(err.Error())
		return res
	}
	accounts := shList(m, "accounts")
	primary := ""
	for _, a := range accounts {
		if p, _ := a["isPrimary"].(bool); p {
			primary = shStr(a, "accountEmail", "email")
		}
	}
	res.OK, res.Status = true, "ok"
	res.Detail = fmt.Sprintf("%d linked accounts", len(accounts))
	if primary != "" {
		res.Detail += ", primary " + primary
	}
	return res
}

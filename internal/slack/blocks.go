package slack

import (
	"encoding/json"
	"strconv"
	"strings"
)

type TextObject struct {
	Type string `json:"type,omitempty"`
	Text string `json:"text,omitempty"`
}

type Block struct {
	Type     string            `json:"type"`
	Text     *TextObject       `json:"text,omitempty"`
	Fields   []TextObject      `json:"fields,omitempty"`
	Elements []json.RawMessage `json:"elements,omitempty"`
}

func (b *Block) UnmarshalJSON(data []byte) error {
	type plain Block
	var p plain
	if json.Unmarshal(data, &p) == nil {
		*b = Block(p)
		return nil
	}
	var loose struct {
		Type     json.RawMessage `json:"type"`
		Text     json.RawMessage `json:"text"`
		Fields   json.RawMessage `json:"fields"`
		Elements json.RawMessage `json:"elements"`
	}
	*b = Block{}
	if json.Unmarshal(data, &loose) != nil {
		return nil
	}
	json.Unmarshal(loose.Type, &b.Type)
	var text TextObject
	var raw string
	if json.Unmarshal(loose.Text, &text) == nil && text.Text != "" {
		b.Text = &text
	} else if json.Unmarshal(loose.Text, &raw) == nil && raw != "" {
		b.Text = &TextObject{Type: "mrkdwn", Text: raw}
	}
	var fields []json.RawMessage
	if json.Unmarshal(loose.Fields, &fields) == nil {
		for _, f := range fields {
			var field TextObject
			if json.Unmarshal(f, &field) == nil && field.Text != "" {
				b.Fields = append(b.Fields, field)
			}
		}
	}
	json.Unmarshal(loose.Elements, &b.Elements)
	return nil
}

type AttachmentField struct {
	Title string `json:"title,omitempty"`
	Value string `json:"value,omitempty"`
}

type richElement struct {
	Type        string            `json:"type"`
	Text        string            `json:"text"`
	URL         string            `json:"url"`
	UserID      string            `json:"user_id"`
	ChannelID   string            `json:"channel_id"`
	UsergroupID string            `json:"usergroup_id"`
	Name        string            `json:"name"`
	Range       string            `json:"range"`
	Fallback    string            `json:"fallback"`
	Style       json.RawMessage   `json:"style"`
	Indent      int               `json:"indent"`
	Offset      int               `json:"offset"`
	Elements    []json.RawMessage `json:"elements"`
}

type richStyle struct {
	Bold   bool `json:"bold"`
	Italic bool `json:"italic"`
	Strike bool `json:"strike"`
	Code   bool `json:"code"`
}

var mrkdwnEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func decodeElements(raws []json.RawMessage) []richElement {
	out := make([]richElement, 0, len(raws))
	for _, raw := range raws {
		var e richElement
		if json.Unmarshal(raw, &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

func (m Message) FullText() string {
	base := strings.TrimSpace(m.Text)
	blockText := renderBlocks(m.Blocks, base != "")
	attachText := renderAttachments(m.Attachments)
	if blockText == "" && attachText == "" {
		return m.Text
	}
	result := base
	if blockText != "" {
		switch {
		case base == "" || strings.Contains(blockText, base) || len(blockText) > len(base):
			result = blockText
		case strings.Contains(base, blockText):
			result = base
		default:
			result = base + "\n\n" + blockText
		}
	}
	if attachText != "" && !strings.Contains(result, attachText) {
		if result != "" {
			result += "\n\n"
		}
		result += attachText
	}
	if result == "" {
		return m.Text
	}
	return result
}

func renderBlocks(blocks []Block, haveText bool) string {
	if haveText {
		structured := false
		for _, b := range blocks {
			switch b.Type {
			case "header", "section", "context", "markdown":
				structured = true
			}
		}
		if !structured {
			return ""
		}
	}
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if text := strings.TrimSpace(renderBlock(b)); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func renderBlock(b Block) string {
	switch b.Type {
	case "header":
		if b.Text == nil {
			return ""
		}
		text := strings.TrimSpace(b.Text.Text)
		if text == "" || (len(text) > 1 && strings.HasPrefix(text, "*") && strings.HasSuffix(text, "*")) {
			return text
		}
		return "*" + text + "*"
	case "section", "markdown":
		lines := make([]string, 0, len(b.Fields)+1)
		if b.Text != nil && strings.TrimSpace(b.Text.Text) != "" {
			lines = append(lines, strings.TrimSpace(b.Text.Text))
		}
		for _, f := range b.Fields {
			if strings.TrimSpace(f.Text) != "" {
				lines = append(lines, strings.TrimSpace(f.Text))
			}
		}
		return strings.Join(lines, "\n")
	case "context":
		items := make([]string, 0, len(b.Elements))
		sep := " · "
		for _, e := range decodeElements(b.Elements) {
			if e.Type != "mrkdwn" && e.Type != "plain_text" {
				continue
			}
			text := strings.TrimSpace(e.Text)
			if text == "" {
				continue
			}
			if strings.Contains(text, "\n") {
				sep = "\n"
			}
			items = append(items, text)
		}
		return strings.Join(items, sep)
	case "rich_text":
		return renderRichBlocks(decodeElements(b.Elements))
	}
	return ""
}

func renderRichBlocks(elements []richElement) string {
	var out strings.Builder
	for _, e := range elements {
		var part string
		switch e.Type {
		case "rich_text_section":
			part = renderInline(decodeElements(e.Elements))
		case "rich_text_list":
			part = renderList(e)
		case "rich_text_quote":
			lines := strings.Split(strings.TrimRight(renderInline(decodeElements(e.Elements)), "\n"), "\n")
			for i, line := range lines {
				lines[i] = "> " + line
			}
			part = strings.Join(lines, "\n")
		case "rich_text_preformatted":
			part = "```\n" + strings.Trim(renderInline(decodeElements(e.Elements)), "\n") + "\n```"
		default:
			continue
		}
		if part == "" {
			continue
		}
		if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
			out.WriteString("\n")
		}
		out.WriteString(part)
	}
	return strings.TrimRight(out.String(), "\n ")
}

func renderList(list richElement) string {
	var style string
	json.Unmarshal(list.Style, &style)
	indent := strings.Repeat("    ", list.Indent)
	lines := make([]string, 0, len(list.Elements))
	n := list.Offset
	for _, item := range decodeElements(list.Elements) {
		text := strings.TrimSpace(renderInline(decodeElements(item.Elements)))
		if text == "" {
			continue
		}
		n++
		marker := "• "
		if style == "ordered" {
			marker = strconv.Itoa(n) + ". "
		}
		lines = append(lines, indent+marker+text)
	}
	return strings.Join(lines, "\n")
}

func renderInline(elements []richElement) string {
	var out strings.Builder
	for _, e := range elements {
		switch e.Type {
		case "text":
			out.WriteString(styled(mrkdwnEscaper.Replace(e.Text), e.Style))
		case "link":
			label := mrkdwnEscaper.Replace(e.Text)
			if label == "" {
				out.WriteString(styled("<"+e.URL+">", e.Style))
			} else {
				out.WriteString(styled("<"+e.URL+"|"+label+">", e.Style))
			}
		case "user":
			out.WriteString("<@" + e.UserID + ">")
		case "usergroup":
			out.WriteString("<!subteam^" + e.UsergroupID + ">")
		case "channel":
			out.WriteString("<#" + e.ChannelID + ">")
		case "emoji":
			out.WriteString(":" + e.Name + ":")
		case "broadcast":
			out.WriteString("@" + e.Range)
		case "date":
			out.WriteString(mrkdwnEscaper.Replace(e.Fallback))
		}
	}
	return out.String()
}

func styled(text string, raw json.RawMessage) string {
	var s richStyle
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return text
	}
	core := strings.TrimSpace(text)
	if core == "" {
		return text
	}
	lead := text[:strings.Index(text, core)]
	trail := text[len(lead)+len(core):]
	if s.Code {
		core = "`" + core + "`"
	}
	if s.Strike {
		core = "~" + core + "~"
	}
	if s.Italic {
		core = "_" + core + "_"
	}
	if s.Bold {
		core = "*" + core + "*"
	}
	return lead + core + trail
}

func renderAttachments(attachments []Attachment) string {
	parts := make([]string, 0, len(attachments))
	for _, a := range attachments {
		if text := renderAttachment(a); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func renderAttachment(a Attachment) string {
	if a.FromURL != "" || a.OriginalURL != "" {
		return ""
	}
	if a.ImageURL != "" && strings.TrimSpace(a.Text) == "" && len(a.Fields) == 0 && len(a.Blocks) == 0 && strings.TrimSpace(a.Pretext) == "" {
		return ""
	}
	parts := make([]string, 0, 6)
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	add(a.Pretext)
	if title := strings.TrimSpace(a.Title); title != "" {
		if a.TitleLink != "" {
			add("<" + a.TitleLink + "|" + title + ">")
		} else {
			add("*" + title + "*")
		}
	}
	add(a.Text)
	fields := make([]string, 0, len(a.Fields))
	for _, f := range a.Fields {
		title, value := strings.TrimSpace(f.Title), strings.TrimSpace(f.Value)
		switch {
		case title != "" && value != "":
			fields = append(fields, "*"+title+"*: "+value)
		case value != "":
			fields = append(fields, value)
		case title != "":
			fields = append(fields, "*"+title+"*")
		}
	}
	add(strings.Join(fields, "\n"))
	add(renderBlocks(a.Blocks, false))
	add(a.Footer)
	return strings.Join(parts, "\n")
}

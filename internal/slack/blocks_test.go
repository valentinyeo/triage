package slack

import (
	"encoding/json"
	"strings"
	"testing"
)

const growthBotMessage = `{
	"type": "message",
	"ts": "1796643098.907619",
	"bot_id": "B0GROWTH",
	"text": "*Suggested A/B test decisions (Opus 5.5)* · Mon 7 Dec",
	"blocks": [
		{"type": "section", "block_id": "pegmq", "text": {"type": "mrkdwn", "text": "*Suggested A/B test decisions (Opus 5.5)* · Mon 7 Dec\n\n*:white_check_mark: Ship*\n• <@U01ENG> · <https://example.com/ACME-1731|ACME-1731 Checkout copy> · +4.2% CVR"}},
		{"type": "section", "block_id": "BoAyw", "text": {"type": "mrkdwn", "text": "• <@U01DES> · <https://example.com/ACME-1789|ACME-1789 Hero image> · keep running"}},
		{"type": "context", "elements": [{"type": "mrkdwn", "text": "_Signals, not proof: check the dashboard before acting._"}]}
	]
}`

func decodeMessage(t *testing.T, raw string) Message {
	t.Helper()
	var m Message
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return m
}

func TestFullTextGrowthBotSections(t *testing.T) {
	m := decodeMessage(t, growthBotMessage)
	want := "*Suggested A/B test decisions (Opus 5.5)* · Mon 7 Dec\n\n*:white_check_mark: Ship*\n• <@U01ENG> · <https://example.com/ACME-1731|ACME-1731 Checkout copy> · +4.2% CVR\n\n• <@U01DES> · <https://example.com/ACME-1789|ACME-1789 Hero image> · keep running\n\n_Signals, not proof: check the dashboard before acting._"
	got := m.FullText()
	if got != want {
		t.Fatalf("FullText\n got %q\nwant %q", got, want)
	}
	if strings.Count(got, "Suggested A/B test decisions") != 1 {
		t.Fatal("fallback header duplicated")
	}
}

func TestFullTextHumanRichTextUnchanged(t *testing.T) {
	m := decodeMessage(t, `{"ts":"1.1","user":"U1","text":"hey <@U2> see <https://example.com|this> &amp; *that* ","blocks":[{"type":"rich_text","block_id":"x","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"hey "},{"type":"user","user_id":"U2"},{"type":"text","text":" see "},{"type":"link","url":"https://example.com","text":"this"},{"type":"text","text":" & "},{"type":"text","text":"that","style":{"bold":true}}]}]}]}`)
	if got := m.FullText(); got != m.Text {
		t.Fatalf("human text changed: %q", got)
	}
}

func TestFullTextHeaderFieldsContextIgnoresActions(t *testing.T) {
	m := decodeMessage(t, `{"ts":"1.1","text":"Deploy finished","blocks":[
		{"type":"header","text":{"type":"plain_text","text":"Deploy finished","emoji":true}},
		{"type":"section","text":{"type":"mrkdwn","text":"Service *api* is live."},"fields":[{"type":"mrkdwn","text":"*Env:* prod"},{"type":"plain_text","text":"Took 3m"}],"accessory":{"type":"button","text":{"type":"plain_text","text":"Open"},"url":"https://example.com"}},
		{"type":"actions","elements":[{"type":"button","text":{"type":"plain_text","text":"Roll back"},"value":"rb"}]},
		{"type":"divider"},
		{"type":"context","elements":[{"type":"image","image_url":"https://example.com/a.png","alt_text":"bot"},{"type":"mrkdwn","text":"by deploybot"},{"type":"plain_text","text":"12:00"}]}
	]}`)
	want := "*Deploy finished*\n\nService *api* is live.\n*Env:* prod\nTook 3m\n\nby deploybot · 12:00"
	if got := m.FullText(); got != want {
		t.Fatalf("FullText\n got %q\nwant %q", got, want)
	}
}

func TestFullTextRichTextWithoutText(t *testing.T) {
	m := decodeMessage(t, `{"ts":"1.1","text":"","blocks":[{"type":"rich_text","elements":[
		{"type":"rich_text_section","elements":[{"type":"text","text":"Plan "},{"type":"text","text":"today ","style":{"bold":true}},{"type":"emoji","name":"rocket"},{"type":"text","text":" <now> & "},{"type":"broadcast","range":"here"},{"type":"text","text":"\n"}]},
		{"type":"rich_text_list","style":"bullet","indent":0,"elements":[
			{"type":"rich_text_section","elements":[{"type":"text","text":"ask "},{"type":"user","user_id":"U2"}]},
			{"type":"rich_text_section","elements":[{"type":"link","url":"https://example.com/doc","text":"the doc"},{"type":"text","text":" in "},{"type":"channel","channel_id":"C9"}]}
		]},
		{"type":"rich_text_list","style":"ordered","indent":1,"elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"x","style":{"code":true}}]}]},
		{"type":"rich_text_quote","elements":[{"type":"text","text":"quoted"}]},
		{"type":"rich_text_preformatted","elements":[{"type":"text","text":"go vet"}]}
	]}]}`)
	want := "Plan *today* :rocket: &lt;now&gt; &amp; @here\n• ask <@U2>\n• <https://example.com/doc|the doc> in <#C9>\n    1. `x`\n> quoted\n```\ngo vet\n```"
	if got := m.FullText(); got != want {
		t.Fatalf("FullText\n got %q\nwant %q", got, want)
	}
}

func TestFullTextAttachments(t *testing.T) {
	m := decodeMessage(t, `{"ts":"1.1","text":"Build report","attachments":[
		{"pretext":"Nightly run","title":"Build 42","title_link":"https://ci.example.com/42","text":"All green","fields":[{"title":"Tests","value":"812","short":true},{"value":"no flakes"}],"blocks":[{"type":"section","text":{"type":"mrkdwn","text":"Coverage *81%*"}}],"footer":"ci bot","fallback":"Build 42 passed"},
		{"service_name":"Giphy","image_url":"https://media.giphy.com/x.gif","title":"party","fallback":"party gif"},
		{"service_name":"Example","from_url":"https://example.com/post","title":"A post","title_link":"https://example.com/post","text":"Page description"}
	]}`)
	want := "Build report\n\nNightly run\n<https://ci.example.com/42|Build 42>\nAll green\n*Tests*: 812\nno flakes\nCoverage *81%*\nci bot"
	if got := m.FullText(); got != want {
		t.Fatalf("FullText\n got %q\nwant %q", got, want)
	}
}

func TestFullTextImageAndUnfurlAttachmentsKeepText(t *testing.T) {
	m := decodeMessage(t, `{"ts":"1.1","text":"look https://example.com/post","attachments":[
		{"service_name":"Giphy","image_url":"https://media.giphy.com/x.gif","title":"party","fallback":"party gif"},
		{"service_name":"Example","original_url":"https://example.com/post","title":"A post","title_link":"https://example.com/post","text":"Page description"}
	]}`)
	if got := m.FullText(); got != m.Text {
		t.Fatalf("unfurl leaked into text: %q", got)
	}
}

func TestMessagesDecodeWithUnexpectedBlocks(t *testing.T) {
	var page historyResp
	raw := `{"messages":[
		{"ts":"1.1","text":"","blocks":[{"type":"markdown","text":"**Weekly** summary"},{"type":"section","text":"bare string","fields":[{"type":"mrkdwn","text":"kept"},7]},{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":{"bad":true}},{"type":"text","text":"ok"}]},5]},42,null]},
		{"ts":"2.2","text":"plain"}
	]}`
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if len(page.Messages) != 2 || page.Messages[1].FullText() != "plain" {
		t.Fatal("neighbouring message lost")
	}
	want := "**Weekly** summary\n\nbare string\nkept\n\nok"
	if got := page.Messages[0].FullText(); got != want {
		t.Fatalf("FullText\n got %q\nwant %q", got, want)
	}
	cached, err := json.Marshal(page.Messages)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var again []Message
	if err := json.Unmarshal(cached, &again); err != nil || len(again) != 2 || again[0].FullText() != want {
		t.Fatal("blocks did not survive the thread cache round trip")
	}
}

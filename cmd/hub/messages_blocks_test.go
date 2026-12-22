package main

import (
	"net/url"
	"testing"
)

const growthBotReport = `{"type":"message","ts":"1796643098.907619","bot_id":"B0GROWTH","username":"Acme Growth Bot","text":"*Suggested A/B test decisions (Opus 5.5)* · Mon 7 Dec","reply_count":1,"latest_reply":"1796643200.000100","blocks":[{"type":"section","block_id":"pegmq","text":{"type":"mrkdwn","text":"*Suggested A/B test decisions (Opus 5.5)* · Mon 7 Dec\n\n*:white_check_mark: Ship*\n• <@U01ENG> · <https://example.com/ACME-1731|ACME-1731 Checkout copy> · +4.2% CVR"}},{"type":"section","block_id":"BoAyw","text":{"type":"mrkdwn","text":"• <@U01DES> · <https://example.com/ACME-1789|ACME-1789 Hero image> · keep running"}},{"type":"context","elements":[{"type":"mrkdwn","text":"_Signals, not proof: check the dashboard before acting._"}]}]}`

func TestSlackBlockKitMessagesRenderFullText(t *testing.T) {
	h, f := newFixtureHub(t)
	f.usersPages = map[string]string{
		"": `{"ok":true,"members":[{"id":"SELF","name":"Fixture Self"},{"id":"U1","profile":{"display_name":"Fixture Peer"}},{"id":"U01ENG","profile":{"real_name":"Fixture Engineer"}},{"id":"U01DES","profile":{"display_name":"Fixture Designer"}}]}`,
	}
	f.historyBody = `{"ok":true,"messages":[` + growthBotReport + `]}`
	f.repliesBody = `{"ok":true,"messages":[` + growthBotReport + `,{"ts":"1796643200.000100","thread_ts":"1796643098.907619","user":"U1","text":"shipping 1731"}]}`
	report := "*Suggested A/B test decisions (Opus 5.5)* · Mon 7 Dec\n\n*:white_check_mark: Ship*\n• @Fixture Engineer · <https://example.com/ACME-1731|ACME-1731 Checkout copy> · +4.2% CVR\n\n• @Fixture Designer · <https://example.com/ACME-1789|ACME-1789 Hero image> · keep running\n\n_Signals, not proof: check the dashboard before acting._"
	rows := decodeRows(t, request(h, "GET", "messages?chat="+url.QueryEscape(slackChat)+"&limit=80", ""))
	if len(rows) != 2 {
		t.Fatalf("rows %d, want 2", len(rows))
	}
	reply, parent := rows[0], rows[1]
	if parent["MsgID"] != "1796643098.907619" || parent["Text"] != report || parent["DisplayText"] != report {
		t.Fatalf("block report text %q", parent["Text"])
	}
	if reply["Text"] != "shipping 1731" || reply["DisplayText"] != "> "+report+"\nshipping 1731" {
		t.Fatalf("reply quote %q", reply["DisplayText"])
	}
}

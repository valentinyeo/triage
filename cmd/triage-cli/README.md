# triage-cli (Central Intelligence Router)

Binary: `cmd/triage-cli/main.go` → `./triage-cli`. Lets sessions read, search, and write Slack, Gmail, WhatsApp, and Superhuman scoped to a project.

- `triage-cli whatsapp voices "chat name" [--account NAME] [--direction sent|received|both] [--limit 1-5]`: show recent saved voice transcripts. Defaults to five messages in both directions. Direction filters apply before the limit. Specify an account or a longer name when matches are ambiguous. Each online request checks message metadata and reuses saved transcripts. If the store or laptop is unavailable, a saved selection may be shown with its sync time. The store's last-sync time is not a live freshness guarantee.
- Voice transcripts use validated Postbox raw sidecars when available. Missing transcripts use the existing local, CPU-only Whisper installation and verified base model on the laptop, through the existing local-helper connection. The CLI never sends audio to a speech service or downloads a model. It stores private results under the user's cache directory with full message identity, audio hash and engine identity. Missing audio, an unavailable laptop, missing sync metadata and incomplete transcription return errors rather than invented results. Transcription can contain mistakes.
- `triage-cli status [--json]`: live check of every Slack workspace, Gmail account and WhatsApp account in the config, plus the Superhuman MCP login. Exit 1 if any fails. Run it first when a source looks empty.
- Config: `~/.config/triage/triage-channels.json` (fallback `$TRIAGE_HOME/triage-channels.json`) maps project → `{slack: [refs], gmail: {account, query}, whatsapp: [{jid, name, account}]}`. Gmail account: `work` (default `gws` config), `personal` (`~/.config/gws-personal`), or any name `N` → `~/.config/gws-N`. WhatsApp account: `personal` (default store) or `N` → VM store `~/.local/state/wacli-N` (e.g. `business` = `+15550100100`).
- Superhuman aliases and retired accounts live in `~/.config/triage/superhuman-accounts.json` (override with `TRIAGE_SUPERHUMAN_ACCOUNTS`).
- Slack credentials: loaded once per invocation from 1Password through the cached `yeo-key` helper. Non-secret workspace metadata lives in `~/.config/triage/slack-workspaces.json` (fallback `$TRIAGE_HOME/slack-workspaces.json`).
- Commands: `projects`, `slack channels|inbox|search|thread|post <project>`, `gmail inbox|search|read <project>`, `whatsapp chats|inbox|search|send|discover <project>`.
- `triage-cli slack file <file-id|permalink> [-o path] [--project P | --team ID]`: download a Slack attachment (requires `files:read`); inbox, search and thread include `files` in JSON and `[file]` lines in plain output.
- WhatsApp: shells out to `wacli`. Live sync uses systemd user unit `wacli-sync@<store>.service` (`sync --follow`). Reads use `--read-only` so they run alongside it; sends use `--lock-wait 30s`. Every response is wrapped in `{"success","data","error"}` — `internal/whatsapp/wacli.go` unwraps that envelope. Auth (`wacli auth` → QR scan) must run once before any command returns data.
- Env: `TRIAGE_HOME` locates fallback `slack-workspaces.json` + `triage-channels.json` when absent from `~/.config/triage/`.
- Hypertask access: use the official `hypertask` CLI, not a `triage-cli` wrapper.
- **Skill consumers (keep working when changing the CLI):** downstream skills depend on the JSON shapes of `slack inbox --json` (`{channel,sender,text,permalink,time_utc,message:{subtype,bot_id}}`) and `gmail inbox`.

## Superhuman (`triage-cli superhuman`, alias `sh`)

Reads Superhuman mail and calendar through the Superhuman MCP (`https://mcp.mail.superhuman.com/mcp`) and writes drafts. It never sends.

- `accounts`: linked accounts and which one is primary.
- `inbox [--unread] [--split NAME] [--limit N] [--cursor C]`: inbox threads (default 25, max 50).
- `search [--from A,B] [--to A,B] [--subject S] [--body S] [--label L]... [--unread] [--start DATE] [--end DATE] [--limit N] [query...]`: structured search on `list_threads`. A positional query is a body substring. For natural-language questions use `ask`.
- `ask <question...>`: `query_email_and_calendar`.
- `read <thread-id> [--limit N] [--drafts] [--comments]`, `message <message-id> [--html]`: full thread or message as plain text.
- `drafts [--thread ID] [--limit N]`: saved drafts.
- `draft [--type new|reply|reply_all|forward] [--thread ID] [--message ID] [--draft ID] [--to A,B] [--cc A,B] [--bcc A,B] [--subject S] (--body TEXT | --body-file PATH|- | --instructions TEXT) [--html]`: saves a draft. With `--thread` or `--message` and no `--type`, the type is `reply`, else `new`. Plain-text bodies are escaped and line breaks kept; pass `--html` for HTML. `--instructions` lets Superhuman write it in the owner's style.
- `discard-draft <draft-id>`, `archive <thread-id> --last-message <msg-id>`.
- `calendar [--start RFC3339] [--end RFC3339] [--query TEXT] [--limit N]`: events, default today 00:00 UTC to +7 days.
- `tools`: every Superhuman MCP tool; blocked ones are marked.
- `call <tool> [--args JSON | --args-file PATH|-]`: any other tool, raw JSON out.
- Every command takes `--json` (exact Superhuman JSON) and `--account EMAIL|<alias>` or `--project P` (the project's Gmail account). Without either, Superhuman uses the primary account.

**Draft-only guarantee.** `triage-cli` refuses, before any network call, every tool that sends or destroys or reaches other people: `send_draft`, `undo_send`, `trash_thread`, `mark_spam`, `unsubscribe`, `add_account`, `remove_account`, `set_default_account`, `share_thread`, `unshare_thread`, `invite_teammate`, the shared-thread comment and reaction tools, `create_or_update_event`, `delete_event`, `set_rsvp_event`, `update_settings`, `update_personalization`. `call update_thread` also refuses `move_to_folder` and adding a TRASH or SPAM label. Send drafts from Superhuman yourself.

**Login.** It reuses the Superhuman login of Claude Code: the `mcpOAuth` entry whose key starts with `superhuman|` in `~/.claude/.credentials.json` (override with `SUPERHUMAN_CREDENTIALS_PATH`). An access token within 60 seconds of expiry, or one the server rejects with 401, is refreshed once with the stored refresh token, and the new tokens are written back atomically (mode 0600, every other key kept). If the refresh fails, sign in to Superhuman again from any Claude Code session. `SUPERHUMAN_ACCESS_TOKEN` skips the file; `SUPERHUMAN_MCP_URL` points at another server. Errors never contain tokens. Read calls retry 429 and 5xx; writes retry only 429, so a draft is never created twice. `triage-cli status` adds a `superhuman` row.

## Slack CLI Gotchas
- `search.messages` `in:#name` operator is name-sensitive and unreliable — always filter hits by channel ID post-hoc (see `cmd/triage-cli/main.go` search handler).
- Channel discovery: `TRIAGE_SLACK_DISCOVER=1 go test ./internal/slack -run Discover -v` — walks all workspaces, writes `/tmp/triage-channels.discovered.json`.
- `internal/slack` can't be imported outside the module; for ad-hoc probes use gated `*_test.go` with env-var skips (pattern: `search_probe_test.go`, `discover_probe_test.go`).
- Custom flag parser in `cmd/triage-cli/main.go` (`splitFlagsPositional`) because stdlib `flag` stops at the first positional — required so `slack search <project> <query> --count 5` works in any arg order.

## gws Gmail JSON Shape
`gws gmail list|search` returns `{"messages":[...]}`, not a bare array. Renderers must unmarshal both shapes (see `renderGmailList` in `cmd/triage-cli/main.go`).

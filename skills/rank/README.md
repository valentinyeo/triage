# Jev inbox rank

Ranks the workspace owner's inbox with Jev (`typesafe/jev-1.14` on OpenRouter) and sends each finished run to Triage Web (`$TRIAGE_WEB_API_URL/api/ingest` or `triage_web_api_url` from `~/.config/triage/rank-profile.json`).

## Runtime configuration

Personal accounts, calendars, VIP rules, tags, and context live outside git in `~/.config/triage/rank-profile.json` (override with `TRIAGE_RANK_PROFILE`), and project channels live in `~/.config/triage/triage-channels.json` (override with `TRIAGE_CHANNELS`).

Two optional profile fields give each case a project badge. `account_tags` maps an account to a tag, and that tag replaces a generic `Other` or `Tools`. `tag_badges` gives a tag its `bg` and `fg` hex colors and an `icon` (a base64 SVG or PNG data URI). Both go to Triage Web only when set:

```json
{
  "account_tags": {"acme.slack.com": "Acme", "alex@acme.example": "Acme"},
  "tag_badges": {"Acme": {"bg": "#112233", "fg": "#ffffff", "icon": "data:image/svg+xml;base64,PHN2Zy8+"}}
}
```

## One run

`run.sh` holds `~/.local/state/inbox-rank/run.lock`, writes a run folder under `~/.local/state/inbox-rank/`, and runs:

1. `collect.py`: Slack, WhatsApp and Hypertask threads through `triage-cli` and `hypertask`. Hypertask reads the default login as account `hypertask`, plus every extra login under `~/.config/triage-rank/hypertask-profiles/<account>/.hypertask/config.json` (run with `HOME` set to that folder, account = folder name). Each account is capped on its own; one failing account is skipped.
2. `judge_main.py`: Jev judges Slack, WhatsApp, Hypertask, the mail accounts from `profile.py` (Superhuman) and the configured calendars (`gws`), in parallel. `identities.py` loads the owner's mail accounts from `profile.py`.
3. `combine.py`: one score per thread into `ranked.json`.
4. `fireflies.py`, `todos.py`, `pecunia.py` and Hypertask tasks with a due date, then `prio_jev.py` (Jev priority questions) and `prio.py merge` into `priorities.json`. Mail that left the inbox since collection is dropped from the topics and listed under `archived`, which step 6 sends as archive actions. Every email thread, Slack thread, chat, task and todo stays its own item; a todo copied from a Slack thread folds into that thread. A VIP message is pinned to the top only when it asks the owner to act. A VIP message in the Hypertask inbox is also pinned when it mentions the owner or is worth knowing today, for up to 14 days instead of 3; agent posts and settled threads are not pinned.
5. `summarize.py`: writes a short situation summary and a headline for every active topic (up to 250, resolved and noisy ones left out), calendar events included, into `priorities.json`, through `google/gemini-2.5-flash-lite` on OpenRouter (`TRIAGE_SUMMARY_MODEL` overrides it). The headline goes in `case`; `subject` keeps the original channel or mail subject. It speaks to the owner as "you" and leads with their open tasks. An unusable answer is asked for once more; a topic whose call still fails is sent without a summary.
6. `ingest_triage_web.py`: builds the `InboxDataSchema` payload and POSTs it.

The 45-day deadline sweep is cached for an hour in `~/.local/state/inbox-rank/deadlines-cache.json`, and `prio_jev.py` keeps each thread's Jev judgement in `~/.local/state/inbox-rank/prio-judge-cache.json` keyed on the day and the thread's own content, so only new or changed threads cost Jev calls. `summarize.py` keeps summaries for 7 days in `~/.local/state/inbox-rank/summaries-cache.json` (`TRIAGE_SUMMARY_CACHE` overrides it), keyed on the thread's messages.

`pecunia.py` reads open finance cases from the endpoint in the profile field `pecunia_url` (for example `https://finance.example.com/app/triage/cases`). Each case carries its own urgency, so `prio.py` scores it from a fixed table and it never goes to Jev:

| Urgency | Score | With a due date |
|---|---|---|
| `now` | 92 | 100 when overdue or due within 7 days |
| `soon` | 65 | 75 within 7 days, 80 within 2 days, 90 when overdue |
| `fyi` | 25 | 25 |

Without a URL or token the step is skipped, and Pecunia is listed in `sources` only when it returned cases or an error. `summarize.py` sends case text to OpenRouter, like every other topic.

A source that fails (a mail login, Fireflies, the calendar) becomes a `failed` entry in the payload's `sources` and the run goes on. Without a Fireflies key, Fireflies is skipped and reported as ok with no items. The run stops only when nothing was ranked or the ingest fails.

`ingest_triage_web.py <folder> --dry-run` writes `payload.json` into the folder and sends nothing.

Gemini meeting notes (`gemini-notes@google.com`) are only surfaced when the owner has a task in `Suggested next steps`, and Jev judges their task list instead of the truncated notes (`meeting_notes.py`).

A single-message email that names a major vendor from an unrelated domain counts as phishing (`phishing.py`): it is scored as noise without a Jev call and left out of the deadline sweep. It is never archived in Superhuman.

## Keys

- Jev: 1Password item "Jev for Triage Openrouter" through `yeo-key`. Every call is logged with its cost in the run's `jev-cost.log`; answers are cached for two days by content hash in `jev-cache.json`.
- Pecunia: 1Password item "Pecunia Triage Token" (`PECUNIA_TRIAGE_TOKEN`). Behind Cloudflare Access, also "Pecunia Access" (`CF_ACCESS_CLIENT_ID`, `CF_ACCESS_CLIENT_SECRET`).
- Triage Web: `TRIAGE_WEB_INGEST_TOKEN`, else `~/.config/triage-web/ingest-token`. `TRIAGE_WEB_API_URL` overrides the API.
- Wazig hub events: 1Password item "Triage Hub Wazig" (`WAZIG_HUB_URL`, `WAZIG_HUB_TOKEN`).

## Schedules

The units in `systemd/` use `%h/projects/triage/skills/rank/`:

- `triage-jev-rank.timer` runs `triage-jev-rank.service` 2 minutes after boot and then every 10 minutes.
- `triage-jev-sse.service` runs `sse_watch.py`, which listens to the hub's `/v1/wazig/events`. On a new message (`msg` or `message`) it waits 5 seconds for more, then starts `triage-jev-rank.service`, at most once a minute. Read, delete, reaction and reset events are ignored.
- `triage-archive-sync.timer` runs `sync_archives.py` every 20 seconds. It reads the Triage Web marks queued for archive; with none queued it exits without touching Superhuman. Each queued mail thread is marked done in Superhuman (reversible, never trashed), then reported back as `synced` or `failed`. `--dry-run` prints the threads and changes nothing.

Install:

```
ln -sf "$HOME/projects/triage/skills/rank/systemd/triage-jev-"* ~/.config/systemd/user/
ln -sf "$HOME/projects/triage/skills/rank/systemd/triage-archive-sync."* ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now triage-jev-rank.timer triage-jev-sse.service triage-archive-sync.timer
```

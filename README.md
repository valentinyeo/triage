# triage

Unified messaging hub, CLI router, and inbox ranking pipeline for Slack, Gmail, WhatsApp, Signal, Telegram, Superhuman, and Hypertask.

## Repository layout

- `cmd/hub/`: Authenticated HTTP + SSE messaging hub bridging Slack, WhatsApp (`wa-bridge`), Signal (`signal-cli`), and Telegram (MTProto). See [cmd/hub/README.md](cmd/hub/README.md).
- `cmd/triage-cli/`: CLI for reading, searching, and drafting across Slack, Gmail (`gws`), WhatsApp (`wacli`), and Superhuman MCP. See [cmd/triage-cli/README.md](cmd/triage-cli/README.md).
- `cmd/wa-bridge/`, `cmd/wa-call/`, `cmd/wacli-remote/`, `cmd/slack-bridge/`: Transport bridges and remote helpers for WhatsApp and Slack.
- `cmd/check-no-comments/`: Enforces zero code comments across tracked source files in CI.
- `internal/`: Shared Go packages for Slack, Superhuman, WhatsApp, and repository policy checks.
- `skills/rank/`: Jev-powered inbox collection, scoring, priority merging, archive sync, and Triage Web ingest. See [skills/rank/README.md](skills/rank/README.md).
- `scripts/`: Live provenance and Signal-link verification checks for `cmd/hub`.

## Runtime configuration (`~/.config/triage/`)

All personal and workspace-specific configuration stays outside Git under `~/.config/triage/`:

- `~/.config/triage/slack-workspaces.json`: Non-secret Slack workspace metadata (tokens are loaded at runtime via `yeo-key`).
- `~/.config/triage/triage-channels.json`: Project-to-channel mapping across Slack, Gmail, and WhatsApp.
- `~/.config/triage/superhuman-accounts.json`: Superhuman account aliases and retired accounts (`{"aliases": {...}, "retired": [...]}`). Override path with `TRIAGE_SUPERHUMAN_ACCOUNTS`.
- `~/.config/triage/rank-profile.json`: Owner identity, mail accounts, calendars, VIP regex, focus channels, tags, calendar tag rules, and ranking context for `skills/rank/`. Override path with `TRIAGE_RANK_PROFILE`.

When a config file is absent from `~/.config/triage/`, tools fall back to `$TRIAGE_HOME` or clean empty defaults so tests and CI run without personal configuration.

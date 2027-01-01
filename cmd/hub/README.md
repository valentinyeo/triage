# triage hub

One authenticated API for Wazig and other messaging clients. Sign-ins live on
triage, not the PC: Slack uses triage-cli's existing sign-ins; WhatsApp stays on
wa-bridge and is forwarded without duplicating its stores or login flow.
Signal uses a local signal-cli linked device, with QR linking through the hub.
Telegram uses a pure Go MTProto user client, also linked through the hub.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `-listen` | `127.0.0.1:8800` | HTTP listen address |
| `-key-file` | required | Plaintext hub bearer key, at least 32 characters |
| `-tokens` | `~/.config/triage/slack-workspaces.json` (fallback `$TRIAGE_HOME/slack-workspaces.json`) | Non-secret workspace metadata shared with triage-cli |
| `-slack-teams` | empty | Comma-separated team IDs from that metadata file; no workspace is hardcoded |
| `-wa-url` | empty | wa-bridge base URL, without `/v1` |
| `-wa-key-file` | empty | Plaintext wa-bridge send-scope bearer key |
| `-signal-url` | empty | signal-cli HTTP origin, e.g. `http://127.0.0.1:8820`; empty disables Signal |
| `-signal-db` | empty | Required when Signal is enabled; private SQLite history file |
| `-telegram-session` | empty | Private Telegram MTProto session file; requires `-telegram-app-file` |
| `-telegram-app-file` | empty | Mode 0600 application credentials file; requires `-telegram-session` |

WhatsApp is disabled unless both WhatsApp flags are nonempty. Slack can run
alone. Slack credentials are loaded once at startup from 1Password through the
existing cached `yeo-key` helper, including a workspace's `xoxd` override in
preference to the shared `d` cookie. See [token operations](../../docs/slack-session-tokens.md)
for field mapping, deployment and rollback. Existing Slack sign-ins must permit
the selected APIs. No token or upstream response body is logged. Keep both key
files outside Git, readable only by the service user. The two bearer keys are independent. Signal is independent of both other
providers; omitting `-signal-url` leaves all existing routing and responses
unchanged. Only literal loopback HTTP addresses are accepted for signal-cli.

## Slack emoji scope

This repository uses existing Slack session sign-ins, not an OAuth app installer,
and had no Slack app manifest or scope declaration. `slack-scopes.json` records
`emoji:read` as a user-scope manifest fragment. For an app-based installation,
merge that scope into the existing app manifest without replacing its other
scopes, then reinstall the Slack app in each workspace to grant it. No app is
reinstalled by the hub. Existing session sign-ins must also permit `emoji.list`.

## API

All requests except `/version`, `/link/{token}` and its subroutes require `Authorization: Bearer <hub key>`.
JSON response shapes match wa-bridge, not a Slack API envelope.

| Route | Behavior |
|---|---|
| `GET /v1/wazig/chats?archived=&unread=&limit=&provider=` | Merged, newest-first chat array, deterministic ID tie-break; each row has `provider: "slack"`, `"whatsapp"`, `"signal"` or `"telegram"`. `provider=whatsapp\|slack\|signal\|telegram` (case-insensitive) queries only that source; any other value is 400 `unknown provider`. A failing source or Slack workspace is logged and left out; the call is 502 only when every queried source fails |
| `GET /v1/wazig/messages?chat=&limit=&before=` | Message array with `MsgID`, `ChatJID`, `Text`, `DisplayText`, `Timestamp`, `SenderJID`, `SenderName`, `FromMe` |
| `POST /v1/wazig/send` | `{chat,text,reply_to,client_id}`; Slack, WhatsApp, Signal and Telegram also accept multipart `chat`, `text`, `file`, `client_id` |
| `POST /v1/wazig/mark-read` | `{chat,message_id}`; Slack resolves newest message when message_id is empty, then calls conversations.mark |
| `POST /v1/wazig/react` | `{chat,msg,emoji,client_id}` |
| `POST /v1/wazig/delete` | `{chat,msg,client_id}`; Slack deletes one of your own messages, WhatsApp passes through to wa-bridge `POST /v1/delete` |
| `POST /v1/wazig/archive-batch` | WhatsApp pass-through: `{account,chats:[{chat}],archived}` returns `{results:[{chat,ok,status?,error?}]}`; use account-prefixed chat IDs with an empty account for multiple accounts |
| `POST /v1/wazig/archive` | WhatsApp archive/unarchive; Slack, Signal and Telegram return 502 unsupported |
| `GET /v1/wazig/events` | Merged SSE; numeric `id:` equals JSON `id`, with `chat`, `ts`, `kind` and optional `account` |
| `GET /v1/wazig/media/{chat}/{msg}` | WhatsApp, Slack, Signal or Telegram attachment bytes; supports Range and Content-Type |
| `GET /v1/wazig/slack/emoji?account={team}` | Slack emoji name-to-URL/alias index as `{emoji:{...}}`; private per-team cache for one hour |
| `GET /v1/wazig/slack/emoji/media?account={team}&name={name}` | Original custom emoji image bytes; bounded alias resolution, at most 1 MiB |
| `GET /v1/wazig/signal/link` | Signal linked status, or `{status:"unlinked",uri:"sgnl://linkdevice?..."}` |
| `GET /v1/wazig/signal/link.png` | PNG QR of the pending link URI; 404 when linked |
| `GET /v1/wazig/telegram/link` | Telegram linked status, pending QR URI, or password-required status |
| `GET /v1/wazig/telegram/link.png` | PNG QR of the pending login URI; 404 when linked or password is required |
| `POST /v1/wazig/telegram/password` | `{password}` completes Telegram cloud-password login |
| `POST /v1/wazig/telegram/link-page` | Telegram-only; mints `{path,expires}` for a browser link valid for 24 hours, replacing the previous link |
| `GET /link/{token}` | No bearer required; current unexpired token opens the auto-refreshing Telegram QR and cloud-password page |
| `GET /link/{token}/status` | No bearer required; current unexpired token returns the same Telegram link status JSON |
| `GET /link/{token}/qr.png` | No bearer required; current unexpired token returns the current Telegram QR PNG, or 404 without a pending QR |
| `POST /link/{token}/password` | No bearer required; current unexpired token accepts `{password}` with the same Telegram cloud-password responses |
| `GET /v1/wazig/avatar/{chat}` | WhatsApp or Telegram avatar bytes; Telegram returns JPEG or 404 when no photo |
| `GET /v1/wazig/workspace-icon/{team}` | Configured Slack workspace icon bytes; private 24 h cache, 10 min negative cache; 404 if unavailable |
| `/v1/wazig/accounts`, `/health`, `/groups`, `/statuses` | WhatsApp pass-through |

Except for enabled Signal and Telegram routes, every other `/v1/wazig/*` path is forwarded to wa-bridge `/v1/*`, with the
wa-bridge bearer key substituted. Its explicit-account media/avatar paths work
too. Other query parameters, write fields and binary headers are preserved.
See [wa-bridge's API](../wa-bridge/README.md).

Slack chat rows include `team_name`, the workspace name from cached Slack
`team.info`, when available; it is omitted if the metadata request fails.
The same per-team metadata cache supplies workspace icons.

Slack chat IDs are `slack:<team>:<channel>`; WhatsApp IDs retain wa-bridge's
`<account>:<jid>` prefix. Clients must treat IDs as opaque and URL-encode them.
The hub restores the account segment omitted by Wazig's unified media/avatar
paths. Slack paths never fall through to WhatsApp, including unsupported actions.
Slack channels are limited to membership, plus IMs and MPIMs; DM names come from
users.list, activity and unread state from users.counts. Histories include thread
replies from conversations.replies, with `quoted_msg_id`; reaction rows carry
`ReactionToID` and `ReactionEmoji`. `reply_to` becomes Slack `thread_ts`.
`before` accepts wa-bridge's `<MsgID>:<Timestamp>` cursor or an RFC3339 timestamp.
Slack avatars remain unsupported, returning 502. Slack history and
replies preserve `reactions` name/count arrays and `attachments` with
`service_name`, `image_url` and normalized `image_mimetype`. The first attachment
image supplies `MediaType`, `MimeType` and `Filename` only when no Slack file is
present. The existing media route proxies that original image, not a thumbnail;
transient attachment downloads return 202 with Retry-After, unavailable sources
return 404. Slack files retain priority. Messages with two or more Slack files
also carry a `files` array of `{index, media_type, mime_type, filename, size}`;
download each with `/v1/wazig/media/{chat}/{msg}:file:{index}` or
`?file={index}`, while the plain media path still returns the first file. Message
lists retain first-file or
attachment metadata per team and channel for 30 minutes, up to 2,000 messages,
so listed media downloads skip the Slack message lookup. Cache misses fall back
to history or replies. Slack lookup and download rate limits return 429 with
Retry-After. WhatsApp Channel media returns 410 without contacting the bridge.
Request logs include the provider, without chat or message identifiers.

Emoji and attachment image proxies accept only HTTPS `files.slack.com`,
`*.slack-edge.com` and `*.slack-imgs.com` sources. DNS addresses must be public,
connections are pinned to the validated addresses, and redirects are refused.
Session credentials go only to `files.slack.com`, never to CDN hosts. Attachments
are limited to 64 MiB, matching Slack files. External Giphy URLs must already be
Slack-proxied to be served; arbitrary external image URLs are not fetched.
Emoji routes return 404 for unknown accounts/names or cyclic aliases, and
401/403 for upstream authentication/permission failures. Reaction writes also
accept canonical Slack custom names; client-private glyphs are rejected.
Slack updates are polling notifications that invalidate history, not message-row
payloads or Slack Events API webhooks, so emoji changes refresh within one hour
rather than through an `emoji_changed` subscription.

Slack JSON text writes coalesce repeated client IDs.
Coalescing stays within each team and endpoint.
Send IDs become Slack `client_msg_id`.
Ambiguous text sends return HTTP 409.
Their status remains `unknown`.
Text deduplication disappears after a hub restart.

Slack multipart sends keep a private, versioned ledger.
`slack-uploads` lives beside the hub key file.
Keep that directory persistent and service-owned.
Require directory permissions of `0700`.
The ledger retains 10,000 operation records.
At capacity, new operations fail closed.
Retain records until duplicate-send risks are resolved.
Each record keeps its payload fingerprint.
Each record keeps its original client ID.
Changed payloads with the same ID conflict.

Pre-completion failures may retry grants and bytes.
Persisted completion intent prevents another completion attempt.
Later retries make one `files.info` request.
Each lookup honors `Retry-After`.
Intended channel and thread must match.
Unconfirmed shares return `unknown`.
Confirmation returns the shared message timestamp.
Keep records across restarts and rollbacks.
Restoring older records can duplicate sends.
File operations use locks for each key.
JSON/file admission assumes one hub process.
Clients must reuse original IDs on retries.

WhatsApp keeps wa-bridge's persistent deduplication.
Successful sends return `{client_id,msg_id,ts,status}`.
Unsupported mark-read permissions return 502.
This matches wa-bridge's failed-action response.
Listing and polling never mark messages read.

The cache (15 s, 500 entries per team), per-method rate limiter (1 request/s,
burst 5), Retry-After handling and 10 s users.counts diff polling reuse the
slack-bridge policy. Writes and activity changes invalidate history/reply caches.
SSE has hub-owned monotonic IDs, a 24 h receipt-time replay window and 20 s comment
heartbeats. Send `Last-Event-ID` to replay; invalid, expired or future IDs get a
JSON `kind: "reset"`. Restart IDs are clock-seeded. A slow consumer disconnects
rather than silently losing changes and can reconnect with its last ID. The
WhatsApp source reconnects on the existing 10 s polling cadence and resumes
using its own separate upstream event ID.

## Signal history and linking

Run signal-cli v0.14.x native on the hub machine in multi-account mode (no `-a`),
with exactly one personal linked account. Pin one native release (0.14.9 on the
hub since 2026-10-23) and re-check signal-cli releases every 3 months: its own
README says older releases may stop working. RPC is `POST /api/v1/rpc`; incoming
messages use `GET /api/v1/events`. The hub adds no Signal chats when the daemon
is down or unlinked, without failing the other providers. Signal-specific
requests never fall through to WhatsApp when Signal is enabled.

Direct chat IDs are `signal:<ACI>` (a number only when no ACI is available).
Groups are `signal:group:<base64url group ID without padding>`, so no ID contains
`/`. Note to Self uses the account's own chat. Message IDs are
`<author>:<timestamp milliseconds>`. Clients must URL-encode these opaque IDs.
History uses the existing message fields, `quoted_msg_id`, `ReactionToID` and
`ReactionEmoji`; media fields include `MediaType`, `MimeType`, `Filename` and
`MediaSize`. `before` accepts a message ID, `<MsgID>:<Timestamp>`, or RFC3339.

Own message rows carry an integer `ReadBy`: how many other people reported
reading the message, taken from Signal read receipts kept in the private store.
A receipt for a newer message also covers earlier own messages; the count never
moves backwards. Incoming rows carry `ReadBy: 0`. Group chat rows carry
`member_count` from signal-cli's group list, counting every member including the
account itself, so a tick can wait for `ReadBy` to reach `member_count - 1`.

The hub owns a SQLite history and read-state store because signal-cli has no
history API. Only messages received from the link day onward are available;
there is no backfill. Keep the receiver running: signal-cli SSE has no replay,
so messages consumed while the hub is stopped or disconnected cannot be
recovered. The receiver reconnects after one second and emits a merged reset
on an interrupted stream. Messages, reactions and read changes use the existing
merged SSE event shape and hub replay window.

Use a private directory for `-signal-db`. The database is mode 0600 and bound to
the first account; another account requires a separate database. Contact and
group names and unread state persist across restarts. Listing history/chats
never marks anything read. `mark-read` sends `sendReceipt` with `type:"read"`,
grouped by original author, for unread incoming messages through `message_id`
(or all currently unread messages if omitted). `message_id` also accepts a
`signal:`-prefixed ID, an RFC3339 time, or the ID of a message no longer stored;
its timestamp then sets the boundary. Newer messages remain unread; failed
receipts do not clear local state.

Sending a message or reaction, or removing a reaction, from the hub or another
linked device clears the unread count for that chat up to that moment. Read and
viewed events synced from the phone do the same. If the synced message is not
stored, the sender's direct chat is used. Opening the database also clears old
unread messages that already have a later reply or reaction from the account.

Signal archiving and avatars are unsupported (502).

Received attachments are served directly from
`$XDG_DATA_HOME/signal-cli/attachments`, defaulting to
`~/.local/share/signal-cli/attachments`; run both services as the same user with
the same XDG data directory and default signal-cli config location. Do not use
`--ignore-attachments`. The database stores local attachment paths but never
returns them to clients. Outgoing multipart files are stored privately in
`signal-uploads` next to the database. Back up the database, upload directory
and signal-cli data together; they are sensitive and have no automatic expiry.
Only the first attachment of a multi-attachment message has a media route.

Signal writes return `{client_id,msg_id,ts,status:"sent"}` and are never silently
retried. `client_id` is echoed, not an upstream idempotency guarantee; do not
automatically retry an ambiguous failure. Rate limiting returns HTTP 429 with
`{"error":"signal rate limited","retry_after":seconds}` and `Retry-After`.
A CAPTCHA challenge returns HTTP 403 with
`{"error":"signal captcha required"}`; challenge tokens are neither returned
nor logged. There is no automatic challenge solver.

Open the authenticated link PNG in a trusted client and scan it using Signal's
linked-devices screen. The JSON route returns the same pending URI, refreshing
it after 60 seconds. `finishLink` waits in the background with device name
`Wazig hub`. Once linked, JSON returns `{status:"linked"}` and PNG returns 404.
Both linking responses disable caching. QR encoding uses
[`github.com/boombuler/barcode` v1.1.0](https://github.com/boombuler/barcode),
a maintained, dependency-free MIT-licensed Go library, with a four-module quiet
zone. All link routes require the normal hub bearer key; never log QR URIs.

### Loopback signal-cli systemd user service

Install the native v0.14.x binary as `~/.local/bin/signal-cli`. Do not expose
its unauthenticated RPC/SSE listener through a tunnel or public interface.
Use the authenticated hub for remote access. Keep signal-cli output out of the
journal because upstream diagnostics may contain private identifiers or text.

`~/.config/systemd/user/signal-cli.service`:

```ini
[Unit]
Description=Signal linked-device daemon
After=network-online.target

[Service]
ExecStart=%h/.local/bin/signal-cli daemon --http 127.0.0.1:8820 --no-receive-stdout
Restart=on-failure
UMask=0077
StandardOutput=null
StandardError=null

[Install]
WantedBy=default.target
```

Add `After=signal-cli.service` and `Wants=signal-cli.service` to the hub unit's
`[Unit]` section and append these flags to its `ExecStart`:

```text
-signal-url http://127.0.0.1:8820 -signal-db %h/.local/share/triage-hub/signal.sqlite
```

Then reload and start both units:

```sh
systemctl --user daemon-reload
systemctl --user enable --now signal-cli.service triage-hub.service
```

## Telegram history and linking

Telegram is enabled only when both `-telegram-session` and `-telegram-app-file`
are set. Omitting either leaves all existing provider routing and responses
unchanged. Telegram-specific requests never fall through to WhatsApp while
Telegram is enabled. Unlinked or unavailable Telegram adds no chats without
failing other providers.

The client uses [`github.com/gotd/td` v0.163.0](https://github.com/gotd/td),
a pure Go, MIT-licensed MTProto user client, not a bot or an external daemon.
Obtain your own application credentials from Telegram's application settings.
Provision the application file outside Git, with mode 0600 and exactly two lines:

```text
api_id=<application integer>
api_hash=<32 hexadecimal characters>
```

The session file is mode 0600; its parent directory is created privately when
missing. Keep both files private, back up the session securely, and never put
credentials, login tokens or cloud passwords in source, command arguments or
logs. Use a separate session file for each account. The hub does not persist
Telegram messages: history is fetched from `messages.getHistory`, including
messages from before the hub was linked. Listing chats/history never marks read.
Only peer access hashes and display names are cached in memory.

Chat IDs are `telegram:user:<id>`, `telegram:chat:<id>` for basic groups, and
`telegram:channel:<id>` for supergroups/channels. Saved Messages uses the account's
own user chat ID and carries `saved:true`. Clients must treat IDs as opaque and
URL-encode them. Message IDs are decimal strings scoped to a chat. `before`
accepts a message ID, `<MsgID>:<Timestamp>`, or RFC3339. Dialog unread counts and
archive state come from Telegram. The merged chat array stays newest-first.

Text sends accept `reply_to`; multipart sends accept `chat`, `text`, `file`,
`client_id`, and optional `reply_to`. JPEG/PNG images are uploaded as photos;
other files are uploaded as documents. Captions use `text`. Media downloads use
`upload.getFile` against the file's data center, with a private temporary file
removed after the response; the media route supports Range requests.
History uses the existing message, quote, reaction and media fields.
Own message rows carry an integer `ReadBy`: `1` in a direct chat once the peer's
dialog read position covers the message, and the number of other group members
once Telegram reports the message read for everyone. Incoming rows carry
`ReadBy: 0`. Group chat rows carry `member_count` when Telegram reports it:
basic groups from the dialog list, supergroups after their first history fetch.
It counts every member including the account itself, so a tick waits for
`ReadBy` to reach `member_count - 1`.
When a Telegram auto-delete timer is set, chat rows carry an integer
`ttl_period` and message rows an integer `TTLPeriod`, both in seconds. Both are
omitted when no timer is set, and reaction rows never carry `TTLPeriod`.
`mark-read` reads through `message_id`, or through the newest remote message
when empty. `react` accepts an emoji or an empty emoji to remove the reaction.
Archive is unsupported (502). Avatars download the small profile photo as JPEG;
photo bytes and photo IDs, including missing photos, are cached per chat for 24 hours.

Telegram writes return `{client_id,msg_id,ts,status:"sent"}`. The client echoes
`client_id`; it is not a persistent idempotency guarantee. No FLOOD_WAIT is
silently retried: it returns HTTP 429,
`{"error":"telegram rate limited","retry_after":seconds}`, with `Retry-After`.
Do not automatically retry an ambiguous failed send. Live message, reaction and
read updates enter the existing merged SSE stream with kinds `message`,
`reaction`, `read` and `reset`; replay IDs remain hub-owned. Connection loss or
an unrecoverable update gap emits `reset`; refetch remote history after a reset.
Telegram delete updates also emit `reset`: with the chat ID for channels and
supergroups, and without a chat otherwise, because Telegram does not say which
chat the deleted messages were in.

Open the authenticated `telegram/link.png` in a trusted client and scan it using
Telegram's device-linking screen. `telegram/link` returns
`{status:"unlinked",uri:"tg://login?token=..."}`; QR tokens are refreshed five
seconds before expiry. If Telegram requires the cloud password, the status is
`{status:"password"}` and PNG returns 404. Submit `{password}` to
`POST /v1/wazig/telegram/password` over authenticated HTTPS. A bad password
returns 401 `{"error":"telegram password invalid"}` and leaves login pending.
Successful login returns `{status:"linked"}`; linked PNG requests return 404.
All three login routes require the normal bearer key and disable caching.
Never log or share the QR URI or password. A terminal session/authentication
failure requires restarting the hub after correcting the private configuration.

Append these flags to the hub unit's `ExecStart` after provisioning the files:

```text
-telegram-session %h/.local/share/triage-hub/telegram.session -telegram-app-file %h/.config/triage-hub/telegram-app
```

Keep `UMask=0077` and the listener loopback-only. Reload and restart the hub
through your normal deployment procedure; no additional daemon is needed.

## Wazig on the PC

Expose the loopback listener through your existing authenticated HTTPS tunnel
or reverse proxy. Do not expose plaintext HTTP on a public interface. Wazig's
production endpoint parser requires HTTPS and an origin URL without a path.

Set user environment variables, using your own HTTPS origin and the hub key:

```powershell
[Environment]::SetEnvironmentVariable('WAZIG_HUB_URL', 'https://hub.example.invalid', 'User')
[Environment]::SetEnvironmentVariable('WAZIG_HUB_TOKEN', '<hub bearer key>', 'User')
```

Restart Wazig. It uses only `/v1/wazig/*` on that hub, with no Slack sign-in or
wa-bridge credentials on the PC. Wazig stores the hub token through its existing
Windows secret storage. Never put the real key in shell history or this README;
set it through a private local mechanism instead of pasting a literal key into
the example. Other apps can use the same HTTP contract.

## Host systemd user service

Have the runner build `./cmd/hub` on the build server and install its artifact
as `~/.local/bin/triage-hub`. Provision private key files under
`~/.config/triage-hub/` with mode 0600. Fill in the team IDs locally using the
existing sign-in file; keep the unit and optional environment file out of Git.

`~/.config/triage-hub/hub.env`:

```ini
SLACK_TEAMS=TEAM_ID_A,TEAM_ID_B
WA_URL=https://bridge.example.invalid
```

`~/.config/systemd/user/triage-hub.service`:

```ini
[Unit]
Description=Triage messaging hub
After=network-online.target

[Service]
EnvironmentFile=%h/.config/triage-hub/hub.env
ExecStart=%h/.local/bin/triage-hub -listen 127.0.0.1:8800 -key-file %h/.config/triage-hub/key -tokens %h/.config/triage/slack-workspaces.json -slack-teams ${SLACK_TEAMS} -wa-url ${WA_URL} -wa-key-file %h/.config/triage-hub/wa-key
Restart=on-failure
UMask=0077

[Install]
WantedBy=default.target
```

For Slack only, remove both WhatsApp flags. Then:

```sh
systemctl --user daemon-reload
systemctl --user enable --now triage-hub.service
journalctl --user -u triage-hub.service
```

Enable user lingering through your normal host administration if the unit must
remain up after logout. Configure the HTTPS frontend to stream SSE without
buffering, and keep the hub listener loopback-only.

## Build provenance

`GET /version` is public and read-only. It returns only
`{"commit":"<full git revision>","dirty":false}` from Go's embedded VCS build
information, never from a runtime environment override. It disables caching,
returns 503 without a revision, and exposes no credentials or account data.

Build from a clean checkout on the build server with `go build -buildvcs=true`.
Keep Git metadata available during the build. A dirty build reports `dirty:true`
and is rejected even if its revision is on main. Install that binary using the
existing systemd deployment procedure above; no unit or secret changes are needed.

The `Hub main provenance` workflow runs on GitHub-hosted runners, on pushes
to main and the integration branch, hourly on main, and on manual dispatch.
It validates the live JSON commit and clean stamp, refreshes `origin/main`, and
requires `git merge-base --is-ancestor <commit> origin/main`. A successful HTTP
response alone is not evidence. The controls job also proves acceptance of main
history and rejection of a ticket-only revision, missing stamps, and dirty builds.

`GET /signal-status` is public and read-only like `/version`. It returns only
`{"signal":"linked"|"unlinked"|"disabled"|"unreachable"}` from the signal-cli
account list, starts no link and never carries a phone number; `unreachable` is
HTTP 503. The `hub-signal-linked` job in the same workflow runs
`scripts/check-hub-signal.mjs` hourly and fails unless the value is `linked`, so
a Signal device that lost its link shows as a red hourly run.

The first live run fails until the version route is deployed. That failure proves
missing provenance, not the identity of the old binary's commit. To finish the
handoff, merge this branch with a merge commit, not squash or rebase, to retain
the existing hub history. Then take the stamped hub build from clean main (the workflow uploads it as an artifact),
install the binary on the hub host, restart the existing hub unit, and dispatch
this workflow on main. Its live job must be green. Do not bypass the check by
comparing with the ticket branch or by substituting a configured commit value.

## Runner verification

Do not run builds/tests on the editing machine. On the runner's build server:

```sh
go mod tidy
go build -buildvcs=true -o triage-hub ./cmd/hub
go test -race ./cmd/hub
go test ./cmd/hub ./cmd/slack-bridge ./cmd/wa-bridge ./internal/...
go vet ./cmd/... ./internal/...
go run ./cmd/check-no-comments --all
node cmd/hub/signal_mutations.mjs
```

The hub tests use a fake Telegram client plus httptest Slack, wa-bridge and
signal-cli JSON-RPC/SSE servers,
fake sign-ins and fake
bearer keys matching the existing gitleaks test-token allowlist. No real accounts
or network service are required.

The mutation check is build-server-only. It first runs all hub tests, temporarily
breaks each Signal feature, requires its focused test to fail (not a compile
error), and restores the source in `finally`. Run it in an otherwise idle copy.

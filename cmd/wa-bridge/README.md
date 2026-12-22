# wa-bridge

Authed HTTP front end over the wacli stores on this VM for the Wazig desktop
client and triage-cli. The bridge never syncs: a systemd unit
`wacli-sync@<store>` already runs `wacli sync --follow` per store, so the
bridge only reads (`--read-only`) and writes (`--lock-wait 30s`). wacli is a
local binary (`/usr/local/bin/wacli`), no SSH wrapper. Listens on localhost
only; a cloudflared tunnel fronts it.

## Flags

```
-addr             127.0.0.1:8792   listen address
-store-root       ~/.local/state   parent dir of the wacli stores (wacli, wacli-<name>)
-accounts         ""               comma-separated account names; empty = discover under the store root
-wacli            wacli            wacli binary path
-keys-file        ~/.config/wa-bridge/keys.json   per-device key file (JSON array)
-state-dir        ~/.local/state/wa-bridge         send idempotency log, upload temp files
-timeout          30s              wacli timeout for reads and sends
-media-timeout    10m              wacli timeout for media downloads
-poll-interval    2s               poll each store for changes (SSE source)
-heartbeat        20s              SSE comment heartbeat interval
-sync-unit-template wacli-sync@%s.service  systemd unit template for the per-store sync service; empty disables store-lock pausing
-new-key NAME                      print a fresh 32-byte hex key plus the keys-file line, then exit
-scope            read             scope for -new-key: read or send
```

Accounts: `personal` maps to `<store-root>/wacli`, any other name to
`<store-root>/wacli-<name>` (e.g. `business`). Names must match
`^[a-z0-9-]+$`. Without `-accounts`, the bridge lists the stores itself.

## Keys file

```json
[
  {"name": "wazig-pc", "sha256": "<sha256 hex of the bearer token>", "scope": "send"},
  {"name": "triage-cli", "sha256": "<sha256 hex>", "scope": "read"}
]
```

Clients send `Authorization: Bearer <key>`. The file holds sha256 only, is
re-read on every request (new devices take effect without a restart), and the
comparison is constant time. `read` devices may only use GET/HEAD; `send`
devices may use everything. Each request logs device name, method, path,
status and duration, never the key.

Create one:

```
wa-bridge -new-key wazig-pc -scope send
```

prints the key once and the JSON line to paste into the keys file.

## Endpoints

All JSON unless noted; all bearer-authed. Rows are wacli's own `--json` rows
unchanged, except chat/message/group id fields get an account prefix
(`"business:15550100100@s.whatsapp.net"`). Requests accept prefixed or
unprefixed ids plus the `account` param; a prefix wins over the param.

```
GET  /v1/health                     {ok, accounts: [{account, state, last_event_at}]}
GET  /v1/accounts                   [{account, jid, state: linked|logged_out, last_event_at}]
GET  /v1/chats?account=&archived=&unread=&limit=250
GET  /v1/messages?account=&chat=&limit=80&before=<msg_id>:<ts>
GET  /v1/statuses?account=&limit=200   statuses from the last 24 h, newest first
GET  /v1/media/{account}/status@broadcast/{msg}   verified status media; 202 pending, 410 unavailable
GET  /v1/groups?account=
GET  /v1/media/{account}/{chat}/{msg}   bytes; Range + ETag (http.ServeContent);
                                        if not downloaded yet: one background
                                        `wacli media download`, 202 {status:"pending"},
                                        media-ready event when it lands; non-lock download failures
                                        return 410 {error:"media unavailable"} for 15 minutes
GET  /v1/avatar/{account}/{jid}         picture bytes via wacli profile picture-info, else 404
POST /v1/send        {account, chat, text?, reply_to?, client_id}  or multipart (fields + file, max 64 MB;
                    ptt=true sends OGG/Opus as a voice note, wacli fills seconds + waveform via ffprobe)
                    -> {client_id, msg_id, ts, status}; 403 {status:"error",
                    error:"you are not a participant in that group"} when WhatsApp
                    refuses a group you have left
POST /v1/react       {account, chat, msg, emoji, client_id}        -> same shape, same 403
POST /v1/delete      {account, chat, msg, client_id}             -> same shape, status "deleted";
                     delete for everyone, refused with 403 when the message is not yours,
                     already deleted, or older than 2 days 12 hours
POST /v1/mark-read   {account, chat}          (chats mark-read --receipts when the wacli knows it)
POST /v1/archive     {account, chat, archived}
POST /v1/archive-batch {account, chats:[{chat}], archived} -> {results:[{chat,ok,status?,error?}]}
GET  /v1/events      Server-Sent Events, one JSON event {id, account, chat, ts, kind}
```

Notes:

- Archive batches preserve input order and return an independent result for every chat.
  Account-prefixed IDs allow multiple accounts in one batch when `account` is empty.
  `ok:true,status:"queued"` means accepted, with completion reported by the archive event.
  Failed items do not stop later items; errors omit upstream diagnostics.

- `chat`, `msg` and group ids are prefixed as above; `last_event_at` is the
  newest message ts seen while polling (RFC3339).
- `state` comes from `wacli auth status`: `logged_out` when not
  authenticated, else `linked`. (`syncing`/`stale` are reserved vocabulary
  the bridge does not currently emit.)
- Sends are idempotent on `client_id` scoped per device and endpoint
  (`device + endpoint + client_id`): successful results are kept 7 days in
  `<state-dir>/sends.jsonl` (compacted via temp+rename every 500 appends)
  and a retry returns the stored result without running wacli again.
  Before wacli starts the bridge persists an attempt record, so a retry
  after a timeout/crash/unparseable reply gets `409 {client_id,
  status:"unknown"}` instead of a second send. Only errors from before
  wacli started (validation, `client_id` over 128 chars), a refused
  store lock (`503`, retryable) or a definite refusal that sent nothing
  (`403`: not a participant in the group, message not deletable) can
  rerun. Concurrent duplicates wait for the in-flight send and share its
  result.
- `/v1/messages` paginates with `before=<msg_id>:<ts>` (both from a message
  row); wacli's `--before` takes the ts, the bridge also drops the exact
  boundary row so same-second ties cannot loop the client.
- Events: ring buffer of the last 24 h, ids seeded from the wall clock at
  startup (so a restart cannot reissue low ids) and monotonic within a run.
  Kinds: `msg` (store activity changed), `read`, `archive`, `react`,
  `media-ready`, `send` (also on failure, not on a 403 refusal), `reset`.
  `Last-Event-ID` replays newer events; a gap of more than one aged-out id (or an id from a
  previous incarnation) starts the stream with one `reset` and the client
  refetches its baseline. At most 20 concurrent streams; further ones get
  503. A comment heartbeat goes out every 20 s. Each event is flushed
  immediately. Activity comes from polling each store's `chats list` every
  2 s, parsing RFC3339 timestamps before comparing, and clearing a sticky
  poll error on recovery.
- Nothing in the bridge ever marks a chat read except an explicit
  `POST /v1/mark-read`.

## Store lock and sync pausing

A systemd unit `wacli-sync@<store>.service` runs `wacli sync --follow` per
store and holds the store lock permanently (`<store>` is `wacli` for
personal, `wacli-<name>` otherwise, matching `-store-root`). wacli
(0.22+) delegates `send`, `chats mark-read` and `chats archive/unarchive`
to the running sync process, so those work without touching the lock.
`mark-read --receipts` sends read receipts without waiting for WhatsApp
app-state recovery; plain `mark-read` and archive wait for it and time
out while the phone has not answered a recovery request. `media download`
and `profile picture-info` are not delegated.

Every store op first runs with `--lock-wait 0s`. A wacli timeout is
reported as a failure (502), never as a lock. On a lock error the bridge
pauses the sync unit
via `-sync-unit-template` (default `wacli-sync@%s.service`, empty disables
pausing):

- Ops for one store are queued and coalesced: the first op waits 3 s to
  batch, then `systemctl --user stop <unit>`, all queued ops run
  sequentially, then `systemctl --user start <unit>` (always restarted,
  even when an op fails).
- A minimum of 5 min between pauses per store, so an app-state recovery
  the sync requested at start has time to finish; ops arriving during the
  cooldown wait in the queue. A caller that would wait more than 10 s
  gets `202 {status:"queued"}` immediately and the matching event
  (`read` / `archive` / `media-ready`) when the op completes.
- Background media downloads are capped at 2 concurrent (the rest queue);
  wacli processes overall are capped at 4. Avatar fetches are cached 24 h
  per jid, and only `https://*.whatsapp.net` picture URLs are fetched
  (redirects disabled).

Other hardening: `http.Server` runs with `ReadHeaderTimeout 10s` and
`IdleTimeout 120s` (no WriteTimeout, SSE is long-lived); media responses
carry `X-Content-Type-Options: nosniff` and `Content-Disposition:
attachment` unless the mime type is `image/`, `audio/` or `video/`; logs
and JSON errors carry only the wacli subcommand path (`"send text"`),
never message text or other argument values.

## Deploy (VM)

1. Build and install:
   `go build -o /usr/local/bin/wa-bridge ./cmd/wa-bridge`
2. Create the key file:
   `install -d ~/.config/wa-bridge`
   `wa-bridge -new-key wazig-pc -scope send` -> paste the printed line into
   `~/.config/wa-bridge/keys.json`
3. Systemd user unit `~/.config/systemd/user/wa-bridge.service`:

   ```
   [Unit]
   Description=wa-bridge HTTP front end for wacli stores
   After=wacli-sync@personal.service

   [Service]
   ExecStart=/usr/local/bin/wa-bridge
   Restart=on-failure

   [Install]
   WantedBy=default.target
   ```

4. `systemctl --user daemon-reload && systemctl --user enable --now wa-bridge`
5. Point cloudflared at `http://127.0.0.1:8792` and give the tunnel
   hostname's clients their key.

## Tests

`go test ./cmd/wa-bridge/` runs against a fake wacli runner (no network, no
real wacli): id prefixing, idempotent and concurrent sends, read-scope
rejection, Last-Event-ID replay and reset, Range/ETag on media from a temp
file, and the 202 pending path with its media-ready event.

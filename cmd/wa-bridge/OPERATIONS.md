# wa-bridge operations

The API is frozen in `README.md`; this page covers running it.

## wa-bridge
- `cmd/wa-bridge`: authed HTTP + SSE front end over the VM's `wacli` stores, for Wazig. `cmd/wa-bridge/README.md` is the frozen API.
- Runs on the WhatsApp VM: `wa-bridge.service` (`127.0.0.1:8792`) behind an HTTPS tunnel (`https://wa-bridge.example.com`). Deploy via CI build artifact installed to `~/.local/bin/wa-bridge` and `systemctl --user restart wa-bridge`.
- Keys: `~/.config/wa-bridge/keys.json` on the VM (sha256 + scope). Mint with `wa-bridge -new-key NAME -scope read|send`.
- `wacli sync --follow` holds the store lock; send/react/file/edit are delegated to it. mark-read/archive/media/avatar pause `wacli-sync@<store>` in batches (3 s batch, 5 min cooldown). `messages delete` still takes the store lock, so on a lock error delete pauses `wacli-sync@<store>` at once: no batch wait, no cooldown, one pause at a time per store with the batches.
- Desktop clients use `cmd/wacli-remote` as their `wacli.exe` (set `WA_BRIDGE_URL` and `WACLI_REMOTE_HOST` in the environment). Reads go to wa-bridge HTTPS with the read key in `%USERPROFILE%\.wacli\bridge-read.key`; mark-read/archive go via `wa-call` (remote wrapper -> VM `~/.local/bin/wa-call`, bridge key `pc-forwarder` stays on the VM; source and test in `cmd/wa-call`, deploy with `bash cmd/wa-call/deploy.sh`; mark-read succeeds only on a 200); `sync --follow` touches `.wacli\wacli.db-wal`/`HEARTBEAT` and starts a detached media mirror into `.wacli\remote-media`; `profile picture-info` fetches `/v1/avatar` once a week per jid into `.wacli\remote-avatars` and returns a `file:///` URL (empty file = no picture).
- Chat names: `wacli` resets a DM name to its JID when WhatsApp has no contact name, so names live in `whatsmeow_contacts` (`session.db`, `full_name`), not only `chats.name`.
- VM units: only `wacli-sync@wacli` and `wacli-sync@wacli-business`. Keep legacy single-instance services disabled so they never fight for the store lock.
- Sends (forwarder and bridge) run with `--lock-wait 0s` plus a 1-minute retry on a lock error. Keeping an SSH `ControlMaster` open to the VM cuts forwarder latency.
- `slack-bridge` has a 15 s read cache, per-method throttle and `/events` SSE (`users.counts` poller).

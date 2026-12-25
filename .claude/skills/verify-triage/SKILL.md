---
name: verify-triage
description: Prove a triage change works on the real system. Drives the Jev inbox rank into Triage Web, the triage-cli read paths and the Wazig hub event stream. Use after changing skills/rank, cmd/triage-cli or cmd/hub, before calling the work done.
---

# Verify triage

Run each part that covers what you changed. Never run `go test` or `go build` on a shared VPS; CI does that. Never print tokens.

## Jev rank to Triage Web (`skills/rank/`)

1. Check the payload offline first. Copy a recent run folder from `~/.local/state/inbox-rank/` to `/tmp`, then run `python3 skills/rank/ingest_triage_web.py <copy> --dry-run`. It prints `dry run items=… topics=… todos=…` and writes `payload.json`.
2. Check that payload against the contract this repo owns, run from the repo root:

   ```sh
   cd "$TRIAGE_HOME"
   python3 - /tmp/<copy>/payload.json <<'EOF'
   import json, sys
   sys.path.insert(0, "skills/rank")
   from ingest_triage_web import BANDS, CATEGORIES
   p = json.load(open(sys.argv[1]))
   required = {"actions", "items", "run", "sources", "todos", "topics"}
   assert required <= set(p) <= required | {"account_tags", "tag_badges"}, sorted(p)
   assert p["run"]["state"] == "ok" and p["run"]["id"] and p["run"]["cost_usd"] >= 0, p["run"]
   bad = [t["thread_id"] for t in p["topics"] if t.get("category") is not None and t["category"] not in CATEGORIES]
   bad += [i["thread_id"] for i in p["items"] if i["judgement"]["category"] not in CATEGORIES]
   assert not bad, f"categories outside the allow-list: {bad[:3]}"
   assert all(i["thread_id"] and i["source"] and i["judgement"]["band"] in BANDS for i in p["items"])
   print(f"payload ok items={len(p['items'])} topics={len(p['topics'])} todos={len(p['todos'])} sources={len(p['sources'])}")
   EOF
   ```

   Pass: it prints `payload ok items=… topics=… todos=… sources=…`. Also break it once: set one item's `judgement.category` to `client_update` and confirm the assert fails, so you know the check bites.

   The only claim here is the payload's shape and the category allow-list, which `skills/rank/ingest_triage_web.py` owns. Decoding the payload against Triage Web's own `InboxDataSchema` is not reproduced locally: Triage Web owns that schema and rejects a bad payload with a non-200 on ingest. Steps 3 and 4 are that decode, end to end.
   For a change to `summarize.py`, run it on the copy before the dry run, with `TRIAGE_SUMMARY_CACHE` and `JEV_LOG` pointing into `/tmp`. Pass: topics in `payload.json` carry a `summary` with a non-empty `why_now`, and a second run logs `0 calls`.
3. Run one live pass: `bash skills/rank/run.sh`. Pass: the log ends with `ingested seq=<n> items=<n> topics=<n> cost=$<n>` and `run finished clean`, and the run folder's `jev-cost.log` names `typesafe/jev-1.14` with a cost. A payload Triage Web's schema rejects comes back as `ingest HTTP 400` here, so a clean `ingested seq=` line is the schema passing.
4. Read the feed back: `curl -s -H "Authorization: Bearer $(cat ~/.config/triage-web/ingest-token)" "${TRIAGE_WEB_API_URL:-https://app.example.com}/api/inbox/feed"`. Pass: HTTP 200, incidents carry `INC-<n>` numbers, and at least one incident id `<source>:<account>:<thread_id>` matches a topic or item from this run's `payload.json`.
5. Hub watcher: run `sse_watch.py` under `yeo-key --env "Triage Hub Wazig"` for about a minute with `Trigger(start=…)` swapped for a logger. Pass: it logs `connected`, ignores `reset` and `read`, and logs one start a few seconds after a `msg` event.

## triage-cli (`cmd/triage-cli/`)

After installing the CI build artifact: `triage-cli status --json` shows every source ok, and `triage-cli slack inbox <project> --json` returns rows that carry `message`, `channel` and `permalink`.

## Wazig hub (`cmd/hub/`)

`curl -N` the hub's `/v1/wazig/events` with the hub token. Pass: HTTP 200, a `reset` event first, `: keep-alive` comments about every 20 seconds, and a `msg` event when a message arrives.

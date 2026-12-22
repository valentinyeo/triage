---
name: formal-wa-bridge-lock
description: Model-check the per-account store lock in the WhatsApp bridge, where a delete stops wacli-sync for one account, writes through the store, and resumes the daemon. Proves a delete never writes while the sync daemon runs, two deletes for one account never hold the store together, and a delete that fails or times out never leaves wacli-sync stopped. Use when changing cmd/wa-bridge/pause.go, the delete path, or the sync unit handling.
---

# Formal check: wa-bridge per-account store lock

One account of the bridge must be able to write to the SQLite store while the sync
daemon `wacli-sync@<account>.service` is stopped, and must always turn that daemon
back on. A bug here costs a user messages: a daemon left stopped silently stops
receiving, and two overlapping writes corrupt or fail a delete.

Read the results with the pstack `/statechart` skill. It turns each violation into the
shortest path through the states in plain words, and draws the passing graph.

## Run it

Copy the two model files out of this folder into a scratch directory, then run TLC:

```sh
mkdir -p /tmp/fv-wa-bridge && cp .claude/skills/formal-wa-bridge-lock/wa_bridge_lock.{tla,cfg} /tmp/fv-wa-bridge/
cd /tmp/fv-wa-bridge && java -cp "$HOME/.local/share/tla/tla2tools.jar" tlc2.TLC -workers 1 -config wa_bridge_lock.cfg wa_bridge_lock.tla
```

Pass: `Model checking completed. No error has been found.` in about a second, over 64
distinct states. The same command with `-deadlock` added must also pass; `-deadlock`
turns the deadlock check off, so run it both ways and compare. Java 21 and
`tla2tools.jar` are already on this machine.

## What is covered

Base commit, confirmed against the model: `951f3d7483277749809c6857bd2460a1ee1e9ed6`
(`origin/main`).

- `cmd/wa-bridge/delete.go` `handleDelete` (line 23), `runDelete` (line 84): the
  direct `NoLockWait` attempt, then the pause-and-retry on a lock error.
- `cmd/wa-bridge/pause.go` `unitLock` (line 173), `pauseUnit` (line 187),
  `runBatch` (line 202), `runImmediate` (line 210), `runOp` (line 219).
- `cmd/wa-bridge/bridge.go` `isLockErr` (line 38), `cliFor` with `PausedLockWait`
  (line 181); the `held` map that holds the per-account mutex is `pause.go` line 72.

Each piece of the spec maps to one of those lines:

- `pc[w] = "direct"` is `runDelete`'s first `cli.run(whatsapp.Send, args...)`.
- `pc[w] = "waitLock"` is `isLockErr` turning that error into a pause request.
- `Pause` is `pauseUnit`: take `p.held[account]`, then `unitStop`.
- `StoreEnter` and `StoreExit` are the wacli command under `PausedLockWait`.
- `Resume` is the closure `pauseUnit` returns: `unitStart`, then unlock.
- `svc` is the systemd unit, `syncIn` is one polling cycle of wacli-sync inside the
  store, `inStore` is a bridge write inside the store.

## The two rules

1. `ExclusiveStoreAccess`: a delete is in the paused section only while
   `wacli-sync` is stopped, two deletes for the same account are never in that
   section together, and at most one bridge write holds the store. Harm: two
   overlapping deletes, or a delete racing a live sync, fight over one SQLite file.
2. `NoLostSyncResume`: once no delete is in the paused section, `wacli-sync` is
   running. Harm: a stopped daemon stops receiving, so the user silently stops
   getting messages until someone happens to restart it.

Both are checked in every reachable state, not at an end state: `Spec == Init /\ [][Next]_vars`.

## Bounds

- `Writers = {"d1", "d2"}`: two delete requests for one account. One account only,
  because the mutex and the unit are both per account.
- One store command per paused section. `runBatch` can run a list of ops under one
  resume; the resume covers the whole list, and one op already exercises every
  interleaving a longer list can add.
- One sync poll cycle at a time. Two concurrent polls of the same store change
  nothing here: both need the same store lock.
- No clock, no cooldown, no batch timer. `pauseCooldown`, `batchWait` and the
  `respondWait` 202-versus-503 branch only decide how long someone waits.

## Assumptions

- `wacli`'s own SQLite file lock admits one process at a time. The model keeps that
  as an entry guard rather than proving it; `NoLockWait` and `PausedLockWait` are the
  Go code leaning on it.
- `systemctl --user stop` returns after the daemon is gone, so `svc = "stopped"`
  means no new poll starts.
- `systemctl --user start` succeeds. `pauseUnit` logs a failed stop or start and
  carries on either way.
- The bridge process does not crash between the stop and the start. A crash there
  leaves the unit stopped, and no model here covers it.

## Reading a failure

A violation is a real bug when the path uses only steps the Go code really takes.
Check the path against `pause.go`: the counterexample for the mutex is two delete
requests, both refused by `NoLockWait`, both entering `runImmediate`, which is what
`p.held[account]` is there to prevent. If a path uses a step the code cannot make,
the model is wrong: fix the model, never the invariant.

## Prove the check still bites

Each rule has been seen to fail on a scratch copy, and the copy discarded:

- Delete the `lock = "free"` guard and the `lock' = w` line from `Pause`, and the
  `lock = w` check from `Resume` (the per-account mutex removed):
  `Invariant ExclusiveStoreAccess is violated` after d1 and d2 both pause.
- Send `StoreExit` with outcome `error` or `timeout` straight to `done` instead of
  `resuming` (the deferred resume dropped):
  `Invariant NoLostSyncResume is violated` with the daemon left stopped.
- Drop `svc' = "stopped"` from `Pause` (the unit never stopped):
  `Invariant ExclusiveStoreAccess is violated` in 22 states.

When you change the code, rerun these three first if you doubt the model, then move
the base commit forward in this file once the model describes the new code. Then read
the result with `/statechart`.

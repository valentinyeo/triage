-------------------------- MODULE wa_bridge_lock --------------------------
\* Formal model of the per-account store lock in cmd/wa-bridge.
\*
\* Code under verification:
\*   pauser.pauseUnit      cmd/wa-bridge/pause.go:187  mutex p.held[account], unitStop
\*   pauser.runImmediate   cmd/wa-bridge/pause.go:210  defer pauseUnit(...)()
\*   pauser.runBatch       cmd/wa-bridge/pause.go:202  defer pauseUnit(...)()
\*   pauser.unitLock       cmd/wa-bridge/pause.go:173  one mutex per account
\*   (*Bridge).runDelete   cmd/wa-bridge/delete.go:84  NoLockWait, then pause on lock error
\*   (*Bridge).handleDelete cmd/wa-bridge/delete.go:23
\*   (*Bridge).cliFor      cmd/wa-bridge/bridge.go:204 PausedLockWait for the paused retry
\*
\* One account, two concurrent delete requests (Writers). wacli-sync@<account> is
\* the sync daemon. Every variable name below maps to a value the Go code stores.
\*
\* Assumptions, all of them relied on by the Go code and none of them verified here:
\*   A1 wacli's own SQLite file lock makes one store holder at a time. The model
\*      keeps that as an entry guard (inStore = {} and ~syncIn) instead of
\*      proving it. whatsapp.NoLockWait and whatsapp.PausedLockWait are how the
\*      Go code leans on it.
\*   A2 systemctl --user stop returns only after the daemon is gone, so
\*      svc = "stopped" means no further sync poll starts.
\*   A3 A failed systemctl stop or start is logged and the op still runs
\*      (pause.go:191, pause.go:195). The model takes the successful path only.
\*   A4 The bridge process itself does not crash between the pause and the resume.
\*      A crash there leaves the unit stopped; that is outside this model.
\***************************************************************************

EXTENDS Naturals, FiniteSets, TLC

CONSTANTS Writers

\* svc:    state of wacli-sync@<account>.service. "running" or "stopped".
\* syncIn: a sync poll currently holds the SQLite store (a real process, modelled
\*         as one boolean because one daemon polls one store).
\* lock:   holder of pauser.held[account]; "free" or the writer holding it.
\* inStore: writers inside a wacli store command (the paused retry that holds the store).
\* pc:     per-writer position, matching delete.go:84 runDelete and pause.go:210.
VARIABLES svc, syncIn, lock, inStore, pc

vars == <<svc, syncIn, lock, inStore, pc>>

Init ==
    /\ svc = "running"
    /\ syncIn = FALSE
    /\ lock = "free"
    /\ inStore = {}
    /\ pc = [w \in Writers |-> "start"]

\* handleDelete: the request arrives and the client is built with NoLockWait.
Request(w) ==
    /\ pc[w] = "start"
    /\ pc' = [pc EXCEPT ![w] = "direct"]
    /\ UNCHANGED <<svc, syncIn, lock, inStore>>

\* runDelete: the direct cli.run(whatsapp.Send, ...) with NoLockWait gets the store
\* and finishes. One indivisible step: wacli holds the lock for milliseconds and
\* the OS lock keeps every other process out during it.
DirectWrite(w) ==
    /\ pc[w] = "direct"
    /\ syncIn = FALSE
    /\ inStore = {}
    /\ pc' = [pc EXCEPT ![w] = "done"]
    /\ UNCHANGED <<svc, syncIn, lock, inStore>>

\* runDelete: NoLockWait returns errStoreLocked, so the request asks for a pause.
DirectLocked(w) ==
    /\ pc[w] = "direct"
    /\ ~(syncIn = FALSE /\ inStore = {})
    /\ pc' = [pc EXCEPT ![w] = "waitLock"]
    /\ UNCHANGED <<svc, syncIn, lock, inStore>>

\* runImmediate at pause.go:215: defer pauseUnit(...)() calls unitStop while holding
\* p.held[account]. The mutex waits here while another writer holds it, which is
\* the whole point of pauser.unitLock.
Pause(w) ==
    /\ pc[w] = "waitLock"
    /\ lock = "free"
    /\ lock' = w
    /\ svc' = "stopped"
    /\ pc' = [pc EXCEPT ![w] = "paused"]
    /\ UNCHANGED <<syncIn, inStore>>

\* The paused retry runs its wacli command with PausedLockWait, which waits for the
\* store lock. The command takes time, so it is its own step.
StoreEnter(w) ==
    /\ pc[w] = "paused"
    /\ syncIn = FALSE
    /\ inStore = {}
    /\ inStore' = {w}
    /\ UNCHANGED <<svc, syncIn, lock, pc>>

\* The command returns: stored, refused, lock error or timeout. Every outcome keeps
\* the writer inside the pause, because the resume is a defer and runs either way.
StoreExit(w, outcome) ==
    /\ w \in inStore
    /\ outcome \in {"ok", "error", "timeout"}
    /\ inStore' = {}
    /\ pc' = [pc EXCEPT ![w] = "resuming"]
    /\ UNCHANGED <<svc, syncIn, lock>>

\* The deferred resume: unitStart then unlock, in that order (pause.go:194).
Resume(w) ==
    /\ pc[w] = "resuming"
    /\ lock = w
    /\ svc' = "running"
    /\ lock' = "free"
    /\ pc' = [pc EXCEPT ![w] = "done"]
    /\ UNCHANGED <<syncIn, inStore>>

\* A sync poll opens the store. It happens whenever the daemon runs, which is why
\* the bridge has to stop the daemon before it writes.
SyncEnter ==
    /\ svc = "running"
    /\ syncIn = FALSE
    /\ inStore = {}
    /\ syncIn' = TRUE
    /\ UNCHANGED <<svc, lock, inStore, pc>>

SyncExit ==
    /\ syncIn = TRUE
    /\ syncIn' = FALSE
    /\ UNCHANGED <<svc, lock, inStore, pc>>

\* Both requests finished and nothing is in flight. Keeps every reachable state
\* with a step out, so a deadlock report means a real one.
AllDone ==
    /\ \A w \in Writers: pc[w] = "done"
    /\ UNCHANGED vars

Next ==
    \/ \E w \in Writers:
        \/ Request(w) \/ DirectWrite(w) \/ DirectLocked(w) \/ Pause(w)
        \/ StoreEnter(w) \/ Resume(w)
        \/ \E outcome \in {"ok", "error", "timeout"}: StoreExit(w, outcome)
    \/ SyncEnter \/ SyncExit \/ AllDone

Spec == Init /\ [][Next]_vars

\* Rule 1. A delete never touches the store while wacli-sync runs, and no two
\* deletes for the same account are in the paused section together.
ExclusiveStoreAccess ==
    /\ \A w \in Writers: pc[w] = "paused" => svc = "stopped"
    /\ \A i, j \in Writers: i # j => ~(pc[i] = "paused" /\ pc[j] = "paused")
    /\ Cardinality(inStore) <= 1

\* Rule 2. Once no delete is in the paused section, wacli-sync runs. A delete that
\* succeeded, failed or timed out never leaves the daemon stopped.
NoLostSyncResume ==
    ~(\E w \in Writers: pc[w] \in {"paused", "resuming"}) => svc = "running"

============================================================================

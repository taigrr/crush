---- MODULE CheckpointSnapshot ----
(***************************************************************************)
(* Checkpoint snapshots vs concurrent tool writes and restores, as-is.     *)
(*                                                                         *)
(* Actions -> Go:                                                          *)
(*   StartTurn(t)   agent/run.go user message created; with SyncSnapshot  *)
(*                  goroutine spawned with wg.Go; the turn (LLM stream and *)
(*                  tool calls) proceeds without waiting for it (wg.Wait   *)
(*                  only at return, run.go:355).                           *)
(*   SnapLock(t)    checkpoint/repo.go:206 snapshotMu.Lock in              *)
(*                  CreateSnapshotCtx (only snapshots take this lock).     *)
(*   SnapRead(t)    repo.go:405-519 buildTree/addBlob reads one file at a  *)
(*                  time (os.ReadFile per entry, sorted walk).             *)
(*   SnapCommit(t)  repo.go:236-262 commit + HEAD, unlock; service.go:181- *)
(*                  204 ref + DB row.                                      *)
(*   ToolWrite(t,f) agent/tools/edit.go:273 / write / bash: os.WriteFile   *)
(*                  during the turn, no checkpoint lock.                   *)
(*   EndTurn(t)     run.go returns.                                        *)
(*   RestoreBegin(s) backend/snapshot.go:59-67 -> checkpoint/service.go:   *)
(*                  211-237 -> repo.go:288-312: no busy check on any       *)
(*                  session, no snapshotMu.                                *)
(*   RestoreWrite   repo.go:637-699 restoreTree writes one entry at a time.*)
(*   RestoreEnd     restoreTree returns; RestoreSnapshot returns nil.      *)
(*                                                                         *)
(* Abstracted: file contents are the id of the last writer ("init", a turn *)
(* id, or "r" for a restore write is replaced by the restored value);     *)
(* directories, excludes, blobCache (assumed precise), cleanupExtraneous,  *)
(* DB failures, timeouts, ctx cancel. Turns may be different sessions in   *)
(* one workspace (they share one Repo) or the same session in sequence.    *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, Sequences, TLC

CONSTANTS Turns, Files, FileOrder,
  SyncSnapshot,  \* CKPT-1 fix: Run waits for the pre-turn snapshot.
  FsLock,        \* CKPT-2 fix: tool writes excluded during snapshots.
  RestoreLock    \* CKPT-3 fix: restores exclusive with writes/snapshots.

VARIABLES fs, turn, snap, snapPc, snapHolder, seen, rst, lastRestoreOk

vars == <<fs, turn, snap, snapPc, snapHolder, seen, rst, lastRestoreOk>>

Vals == {"init"} \cup Turns
NoSnap == [f \in Files |-> "none"]

Init ==
  /\ fs = [f \in Files |-> "init"]
  /\ turn = [t \in Turns |-> "idle"]
  /\ snap = [t \in Turns |-> NoSnap]
  /\ snapPc = [t \in Turns |-> 0]          \* 0 not started, 1..N reading, N+1 done
  /\ snapHolder = "none"
  /\ seen = {[f \in Files |-> "init"]}
  /\ rst = [active |-> FALSE, target |-> NoSnap, pc |-> 1]
  /\ lastRestoreOk = TRUE

N == Len(FileOrder)

StartTurn(t) ==
  /\ turn[t] = "idle"
  /\ turn' = [turn EXCEPT ![t] = "running"]
  /\ UNCHANGED <<fs, snap, snapPc, snapHolder, seen, rst, lastRestoreOk>>

SnapLock(t) ==
  /\ turn[t] # "idle" /\ snapPc[t] = 0 /\ snapHolder = "none"
  /\ RestoreLock => ~rst.active
  /\ snapHolder' = t
  /\ snapPc' = [snapPc EXCEPT ![t] = 1]
  /\ UNCHANGED <<fs, turn, snap, seen, rst, lastRestoreOk>>

SnapRead(t) ==
  /\ snapHolder = t /\ snapPc[t] \in 1..N
  /\ LET f == FileOrder[snapPc[t]] IN
       snap' = [snap EXCEPT ![t][f] = fs[f]]
  /\ snapPc' = [snapPc EXCEPT ![t] = @ + 1]
  /\ UNCHANGED <<fs, turn, snapHolder, seen, rst, lastRestoreOk>>

SnapCommit(t) ==
  /\ snapHolder = t /\ snapPc[t] = N + 1
  /\ snapHolder' = "none"
  /\ snapPc' = [snapPc EXCEPT ![t] = N + 2]
  /\ UNCHANGED <<fs, turn, snap, seen, rst, lastRestoreOk>>

SnapDone(t) == snapPc[t] = N + 2

SetFs(f, v) ==
  /\ fs' = [fs EXCEPT ![f] = v]
  /\ seen' = seen \cup {[fs EXCEPT ![f] = v]}

\* Each turn writes each file at most once (bounds the model).
ToolWrite(t, f) ==
  /\ turn[t] = "running" /\ fs[f] # t
  /\ SyncSnapshot => SnapDone(t)
  /\ FsLock => snapHolder = "none"
  /\ RestoreLock => ~rst.active
  /\ SetFs(f, t)
  /\ UNCHANGED <<turn, snap, snapPc, snapHolder, rst, lastRestoreOk>>

\* Run returns only after wg.Wait, i.e. after the snapshot goroutine.
EndTurn(t) ==
  /\ turn[t] = "running" /\ SnapDone(t)
  /\ turn' = [turn EXCEPT ![t] = "done"]
  /\ UNCHANGED <<fs, snap, snapPc, snapHolder, seen, rst, lastRestoreOk>>

RestoreBegin(s) ==
  /\ ~rst.active /\ SnapDone(s)
  /\ RestoreLock => snapHolder = "none"
  /\ rst' = [active |-> TRUE, target |-> snap[s], pc |-> 1]
  /\ UNCHANGED <<fs, turn, snap, snapPc, snapHolder, seen, lastRestoreOk>>

RestoreWrite ==
  /\ rst.active /\ rst.pc \in 1..N
  /\ LET f == FileOrder[rst.pc] IN SetFs(f, rst.target[f])
  /\ rst' = [rst EXCEPT !.pc = @ + 1]
  /\ UNCHANGED <<turn, snap, snapPc, snapHolder, lastRestoreOk>>

RestoreEnd ==
  /\ rst.active /\ rst.pc = N + 1
  /\ lastRestoreOk' = (fs = rst.target)
  /\ rst' = [active |-> FALSE, target |-> NoSnap, pc |-> 1]
  /\ UNCHANGED <<fs, turn, snap, snapPc, snapHolder, seen>>

Next ==
  \/ \E t \in Turns : StartTurn(t) \/ SnapLock(t) \/ SnapRead(t)
                       \/ SnapCommit(t) \/ EndTurn(t)
                       \/ \E f \in Files : ToolWrite(t, f)
  \/ \E s \in Turns : RestoreBegin(s)
  \/ RestoreWrite \/ RestoreEnd

\* Bound: at most one restore per behaviour keeps the model tiny.
Spec == Init /\ [][Next]_vars

TypeOK ==
  /\ fs \in [Files -> Vals]
  /\ turn \in [Turns -> {"idle", "running", "done"}]
  /\ snapHolder \in Turns \cup {"none"}

\* run.go:364 "Create snapshot of filesystem state" for the user message:
\* the checkpoint of message t is the state before t's tools ran, so that
\* restoring it undoes turn t.
SnapshotPreTurn ==
  \A t \in Turns : SnapDone(t) => \A f \in Files : snap[t][f] # t

\* A snapshot is a state the work tree was actually in (not torn).
SnapshotConsistent ==
  \A t \in Turns : SnapDone(t) => snap[t] \in seen

\* After RestoreSnapshot returns success the tree equals the snapshot.
RestoreExact == lastRestoreOk
====

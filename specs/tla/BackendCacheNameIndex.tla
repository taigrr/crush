---- MODULE BackendCacheNameIndex ----
(***************************************************************************)
(* As-is model of the swarm name index for ONE detached data directory:   *)
(* the periodic refresher, one address lookup, writers and teardown marks. *)
(*                                                                         *)
(* Action -> Go code (backend/name_index.go):                              *)
(*  Snap      :138-141 RLock: prev entry, startGen = gen[dd]               *)
(*  Acquire   :142 guarded -> stallGuard.acquire (BackendCacheStallGuard); *)
(*            GuardFail = ErrDataDirUnavailable, :150-153 logs and returns *)
(*  GStamp    :143-146 dbStamp; non-force with same stamp: unchanged       *)
(*  GRead     :147-148 PeekSessionsWithArchived                            *)
(*  Release   backend/stall_guard.go:105-106 deferred release when fn ends *)
(*  Commit    Lock: drop when gen moved or a later-started read already  *)
(*            committed (reads/committed tickets, fix for BC-1),           *)
(*            force clears dirty,                                          *)
(*            store the new names and stamp                                *)
(*  LStart    :236 lookupNameIndex begins (detachedEntries)                *)
(*  LCheck    :240-244, :217-229 staleNameEntries (RLock): unknown, dirty  *)
(*            or stamp != dbStamp; stale -> refreshNameDirs(force) :245    *)
(*            up to nameLookupAttempts (:208) times                        *)
(*  LAnswer   :248-275 RLock, match against the in-memory names           *)
(*  Write     another process writes the database (stamp changes)          *)
(*  Mark      backend/backend.go:951-958 teardown closes the workspace     *)
(*            (its last write) then markNameDirDirty :192-203              *)
(*  The periodic loop is runNameIndex :278-289 -> refreshNameIndex :113.   *)
(*                                                                         *)
(* Abstracted: one directory, names reduced to the database version they  *)
(* were read at, perfect stamps, ownership filter, deletion of directories *)
(* that become attached, refreshMu (only one periodic pass is modelled).   *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS MaxVer, MaxRounds, Attempts, CanFail, None

Procs == {"P", "K"}

VARIABLES ver, gen, dirty, est, edat, guard,
          rpc, prevOK, prevSt, sgen, rst, rdat, chg,
          rounds, kpc, katt, ksv, kans, wpc, reads, tk, ctk

vars == <<ver, gen, dirty, est, edat, guard, rpc, prevOK, prevSt, sgen, rst, rdat, chg,
          rounds, kpc, katt, ksv, kans, wpc, reads, tk, ctk>>

TypeOK ==
  /\ ver \in 0..MaxVer
  /\ rpc \in [Procs -> {"idle", "snap", "acq", "stamp", "read", "rel", "commit"}]
  /\ kpc \in {"idle", "check", "refresh", "answer", "done"}

Init ==
  /\ ver = 0 /\ gen = 0 /\ dirty = FALSE /\ est = None /\ edat = None /\ guard = "free"
  /\ rpc = [p \in Procs |-> "idle"]
  /\ prevOK = [p \in Procs |-> FALSE] /\ prevSt = [p \in Procs |-> 0]
  /\ sgen = [p \in Procs |-> 0] /\ rst = [p \in Procs |-> 0]
  /\ rdat = [p \in Procs |-> 0] /\ chg = [p \in Procs |-> FALSE]
  /\ rounds = 0 /\ kpc = "idle" /\ katt = 0 /\ ksv = 0 /\ kans = None
  /\ wpc = "idle"
  /\ reads = 0 /\ tk = [p \in Procs |-> 0] /\ ctk = 0

Force(p) == p = "K"
KVars == <<kpc, katt, ksv, kans>>
RVars == <<prevOK, prevSt, sgen, rst, rdat, chg, reads, tk, ctk>>

\* ---- shared refresh (refreshNameDir) ----
Snap(p) ==
  /\ rpc[p] = "snap"
  /\ prevOK' = [prevOK EXCEPT ![p] = est # None]
  /\ prevSt' = [prevSt EXCEPT ![p] = est]
  /\ sgen' = [sgen EXCEPT ![p] = gen]
  /\ reads' = reads + 1 /\ tk' = [tk EXCEPT ![p] = reads + 1]
  /\ rpc' = [rpc EXCEPT ![p] = "acq"]
  /\ UNCHANGED <<ver, gen, dirty, est, edat, guard, rst, rdat, chg, ctk, rounds, KVars, wpc>>

Done(p) == IF p = "K" THEN kpc' = "check" /\ katt' = katt + 1 /\ UNCHANGED <<ksv, kans>>
           ELSE UNCHANGED KVars

Acquire(p) ==
  /\ rpc[p] = "acq" /\ guard = "free"
  /\ guard' = p /\ rpc' = [rpc EXCEPT ![p] = "stamp"]
  /\ UNCHANGED <<ver, gen, dirty, est, edat, RVars, rounds, KVars, wpc>>

GuardFail(p) ==
  /\ CanFail /\ rpc[p] = "acq"
  /\ rpc' = [rpc EXCEPT ![p] = "idle"] /\ Done(p)
  /\ UNCHANGED <<ver, gen, dirty, est, edat, guard, RVars, rounds, wpc>>

GStamp(p) ==
  /\ rpc[p] = "stamp"
  /\ rst' = [rst EXCEPT ![p] = ver]
  /\ IF ~Force(p) /\ prevOK[p] /\ prevSt[p] = ver
     THEN chg' = [chg EXCEPT ![p] = FALSE] /\ rpc' = [rpc EXCEPT ![p] = "rel"]
     ELSE rpc' = [rpc EXCEPT ![p] = "read"] /\ UNCHANGED chg
  /\ UNCHANGED <<ver, gen, dirty, est, edat, guard, prevOK, prevSt, sgen, rdat, reads, tk, ctk, rounds, KVars, wpc>>

GRead(p) ==
  /\ rpc[p] = "read"
  /\ rdat' = [rdat EXCEPT ![p] = ver] /\ chg' = [chg EXCEPT ![p] = TRUE]
  /\ rpc' = [rpc EXCEPT ![p] = "rel"]
  /\ UNCHANGED <<ver, gen, dirty, est, edat, guard, prevOK, prevSt, sgen, rst, reads, tk, ctk, rounds, KVars, wpc>>

Release(p) ==
  /\ rpc[p] = "rel" /\ guard' = "free" /\ rpc' = [rpc EXCEPT ![p] = "commit"]
  /\ UNCHANGED <<ver, gen, dirty, est, edat, RVars, rounds, KVars, wpc>>

Commit(p) ==
  /\ rpc[p] = "commit"
  /\ IF gen # sgen[p] \/ ctk > tk[p]
     THEN UNCHANGED <<dirty, est, edat, ctk>>
     ELSE /\ ctk' = tk[p]
          /\ dirty' = (IF Force(p) THEN FALSE ELSE dirty)
          /\ IF chg[p] THEN est' = rst[p] /\ edat' = rdat[p] ELSE UNCHANGED <<est, edat>>
  /\ rpc' = [rpc EXCEPT ![p] = "idle"] /\ Done(p)
  /\ UNCHANGED <<ver, gen, guard, prevOK, prevSt, sgen, rst, rdat, chg, reads, tk, rounds, wpc>>

\* ---- periodic pass ----
PStart ==
  /\ rpc["P"] = "idle" /\ rounds < MaxRounds
  /\ rounds' = rounds + 1 /\ rpc' = [rpc EXCEPT !["P"] = "snap"]
  /\ UNCHANGED <<ver, gen, dirty, est, edat, guard, RVars, KVars, wpc>>

\* ---- lookup ----
LStart ==
  /\ kpc = "idle" /\ kpc' = "check" /\ ksv' = ver
  /\ UNCHANGED <<ver, gen, dirty, est, edat, guard, rpc, RVars, rounds, katt, kans, wpc>>

Stale == est = None \/ dirty \/ est # ver

LCheck ==
  /\ kpc = "check"
  /\ IF Stale /\ katt < Attempts
     THEN kpc' = "refresh" /\ rpc' = [rpc EXCEPT !["K"] = "snap"]
     ELSE kpc' = "answer" /\ UNCHANGED rpc
  /\ UNCHANGED <<ver, gen, dirty, est, edat, guard, RVars, rounds, katt, ksv, kans, wpc>>

LAnswer ==
  /\ kpc = "answer" /\ kpc' = "done" /\ kans' = edat
  /\ UNCHANGED <<ver, gen, dirty, est, edat, guard, rpc, RVars, rounds, katt, ksv, wpc>>

\* ---- writers ----
Write ==
  /\ wpc = "idle" /\ ver < MaxVer /\ ver' = ver + 1
  /\ UNCHANGED <<gen, dirty, est, edat, guard, rpc, RVars, rounds, KVars, wpc>>

TeardownWrite ==
  /\ wpc = "idle" /\ ver < MaxVer /\ ver' = ver + 1 /\ wpc' = "mark"
  /\ UNCHANGED <<gen, dirty, est, edat, guard, rpc, RVars, rounds, KVars>>

Mark ==
  /\ wpc = "mark" /\ gen' = gen + 1 /\ dirty' = TRUE /\ wpc' = "idle"
  /\ UNCHANGED <<ver, est, edat, guard, rpc, RVars, rounds, KVars>>

Next ==
  \/ PStart \/ LStart \/ LCheck \/ LAnswer \/ Write \/ TeardownWrite \/ Mark
  \/ \E p \in Procs : Snap(p) \/ Acquire(p) \/ GuardFail(p) \/ GStamp(p)
                      \/ GRead(p) \/ Release(p) \/ Commit(p)

Spec == Init /\ [][Next]_vars

\* A lookup sees every session written before it began (name_index.go:231-235).
LookupFresh == kpc = "done" => kans # None /\ kans >= ksv

\* Stored names are never older than the stamp they are filed under.
EntrySound == est # None => edat >= est
====

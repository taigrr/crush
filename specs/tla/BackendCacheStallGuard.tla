---- MODULE BackendCacheStallGuard ----
(***************************************************************************)
(* As-is model of stallGuard: one key, several callers of guarded().      *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*  Arrive     backend/stall_guard.go:94-103 (ctx deadline = now+limit),   *)
(*             acquire :56-73: free slot -> claim (start=now); in-flight   *)
(*             call older than limit -> fail fast :75-77; else wait.       *)
(*  Wake       stall_guard.go:78-79,57-73 cur.done closed, loop, claim.    *)
(*  Finish     stall_guard.go:105-110 fn returns, res sent, release        *)
(*             :83-90 frees the slot and closes done; the caller, if       *)
(*             still waiting on res, takes it (:112-113, :115-118 prefers  *)
(*             res when ctx.Done is ready too).                            *)
(*  Timeout    stall_guard.go:80-81 (waiting) and :114-120 (running): the  *)
(*             caller returns ErrDataDirUnavailable; its fn goroutine      *)
(*             keeps the slot until it finishes.                           *)
(*  Tick       wall clock. Timers fire promptly: time does not pass while *)
(*             a caller is past its deadline or a finished fn is unreleased *)
(*             or a woken waiter has not reclaimed the slot.                 *)
(*                                                                         *)
(* Abstracted: one key; integer time; fn duration chosen at claim from     *)
(* Durs (Stuck = never returns); the value returned.                      *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS Callers, L, Durs, Stuck, MaxT, None

VARIABLES now, pc, dl, owner, ostart, odur, blame

vars == <<now, pc, dl, owner, ostart, odur, blame>>

TypeOK ==
  /\ now \in 0..MaxT
  /\ pc \in [Callers -> {"idle", "wait", "run", "ok", "fail"}]
  /\ owner \in Callers \cup {None}

Init ==
  /\ now = 0
  /\ pc = [c \in Callers |-> "idle"]
  /\ dl = [c \in Callers |-> 0]
  /\ owner = None /\ ostart = 0 /\ odur = Stuck
  /\ blame = [c \in Callers |-> FALSE]

\* A call is stuck when it runs at least the limit (or never returns).
IsStuck(d) == d = Stuck \/ d >= L
FnDone == owner # None /\ odur # Stuck /\ now >= ostart + odur

Claim(c) ==
  \E d \in Durs : owner' = c /\ ostart' = now /\ odur' = d /\ pc' = [pc EXCEPT ![c] = "run"]

Arrive(c) ==
  /\ pc[c] = "idle"
  /\ dl' = [dl EXCEPT ![c] = now + L]
  /\ IF owner = None THEN Claim(c) /\ UNCHANGED blame
     ELSE IF now - ostart >= L
          THEN pc' = [pc EXCEPT ![c] = "fail"] /\ blame' = [blame EXCEPT ![c] = IsStuck(odur)]
               /\ UNCHANGED <<owner, ostart, odur>>
          ELSE pc' = [pc EXCEPT ![c] = "wait"] /\ UNCHANGED <<owner, ostart, odur, blame>>
  /\ UNCHANGED now

Wake(c) ==
  /\ pc[c] = "wait" /\ owner = None /\ now < dl[c]
  /\ Claim(c)
  /\ UNCHANGED <<now, dl, blame>>

Finish ==
  /\ FnDone
  /\ pc' = IF pc[owner] = "run" THEN [pc EXCEPT ![owner] = "ok"] ELSE pc
  /\ owner' = None
  /\ UNCHANGED <<now, dl, ostart, odur, blame>>

Timeout(c) ==
  /\ pc[c] \in {"wait", "run"} /\ now >= dl[c]
  /\ ~(owner = c /\ FnDone)
  /\ pc' = [pc EXCEPT ![c] = "fail"]
  \* Blame the call the caller was stuck behind: its own, or the owner.
  /\ blame' = [blame EXCEPT ![c] = owner # None /\ IsStuck(odur)]
  /\ UNCHANGED <<now, dl, owner, ostart, odur>>

Tick ==
  /\ now < MaxT
  /\ \A c \in Callers : pc[c] \in {"wait", "run"} => now < dl[c]
  /\ ~FnDone
  /\ ~(owner = None /\ \E c \in Callers : pc[c] = "wait")
  /\ now' = now + 1
  /\ UNCHANGED <<pc, dl, owner, ostart, odur, blame>>

Next == Tick \/ Finish \/ \E c \in Callers : Arrive(c) \/ Wake(c) \/ Timeout(c)

Spec == Init /\ [][Next]_vars

\* Always fires on a stuck read: no caller outlives its own deadline.
CallerBounded == \A c \in Callers : pc[c] \in {"wait", "run"} => now <= dl[c]

\* Never fires on progress: a caller fails only behind a stuck call.
NoFalseFire == \A c \in Callers : pc[c] = "fail" => blame[c]

\* A stuck call holds the key: at most one fn in flight.
OkMeansFinished == \A c \in Callers : pc[c] = "ok" => owner # c
====

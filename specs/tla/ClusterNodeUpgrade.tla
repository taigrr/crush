---- MODULE ClusterNodeUpgrade ----
(***************************************************************************)
(* As-is model of the per-member upgrade acknowledgement loop.             *)
(*                                                                         *)
(* Action -> Go code (paths relative to internal/):                        *)
(*  Snapshot     cluster/upgrade.go:100-106 targets = otherMembers(),      *)
(*               results slice sized once, one goroutine per target        *)
(*               (cluster/upgrade.go:107-113)                              *)
(*  Attempt      cluster/upgrade.go:120-124 callMember under a per-try     *)
(*               ctx derived from the caller's ctx; the call itself is     *)
(*               cluster/peer.go:200-232 (probe, callAs, retry on notSent) *)
(*  Acked        cluster/upgrade.go:125-128                                *)
(*  PeerStatus   cluster/upgrade.go:130-134 (member answered non-2xx)      *)
(*  Classify     cluster/upgrade.go:135 -> classifyTransport               *)
(*               cluster/upgrade.go:158-176: non-timeout -> offline; else  *)
(*               TCP-dial each ADVERTISED direct endpoint (m.Endpoints     *)
(*               only, not device hosts) under a fresh probe budget        *)
(*               (context.WithoutCancel; fixed on branch fix/node-1)       *)
(*  Backoff      cluster/upgrade.go:136-143 (stop on last attempt or       *)
(*               ctx.Err(); a ctx that ends during the backoff select      *)
(*               stops the loop: fixed on branch fix/node-1)               *)
(*  CtxEnd       caller ctx deadline/cancel, any time                      *)
(*                                                                         *)
(* Abstracted: durations, backoff growth, error strings, Only filter (a    *)
(* subset of targets, still one result per index), endpoint selection     *)
(* inside callMember (an attempt to a hung member always ends in a         *)
(* timeout error, to a down one in a dial error).                          *)
(* Member kinds: up (acks), reject (answers non-2xx), hung (TCP accepts,   *)
(* never answers), down (refuses). viaDevice: the hung member's only       *)
(* TCP-reachable address is a device-record host (peerdial.go:47-71),      *)
(* which classifyTransport does not dial.                                  *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS Members, Attempts, AllowCtxEnd, AllowViaDevice

Kinds == {"up", "reject", "hung", "down"}
Outcomes == {"none", "acked", "failed", "unresponsive", "offline"}

VARIABLES kind, viaDevice, pc, tries, outcome, reported, ctxDone

vars == <<kind, viaDevice, pc, tries, outcome, reported, ctxDone>>

TypeOK ==
  /\ kind \in [Members -> Kinds]
  /\ viaDevice \in [Members -> BOOLEAN]
  /\ pc \in [Members -> {"call", "classify", "backoff", "done"}]
  /\ tries \in [Members -> 0..Attempts]
  /\ outcome \in [Members -> Outcomes]
  /\ reported \in [Members -> Nat]
  /\ ctxDone \in BOOLEAN

Init ==
  /\ kind \in [Members -> Kinds]
  /\ viaDevice \in [Members -> IF AllowViaDevice THEN BOOLEAN ELSE {FALSE}]
  /\ pc = [m \in Members |-> "call"]
  /\ tries = [m \in Members |-> 0]
  /\ outcome = [m \in Members |-> "none"]
  /\ reported = [m \in Members |-> 0]
  /\ ctxDone = FALSE

Finish(m) == /\ pc' = [pc EXCEPT ![m] = "done"]
             /\ reported' = [reported EXCEPT ![m] = @ + 1]

\* A call under an ended ctx fails as a timeout without reaching anyone.
Attempt(m) ==
  /\ pc[m] = "call" /\ tries[m] < Attempts
  /\ tries' = [tries EXCEPT ![m] = @ + 1]
  /\ IF ~ctxDone /\ kind[m] = "up"
       THEN /\ outcome' = [outcome EXCEPT ![m] = "acked"] /\ Finish(m)
     ELSE IF ~ctxDone /\ kind[m] = "reject"
       THEN /\ outcome' = [outcome EXCEPT ![m] = "failed"] /\ Finish(m)
     ELSE /\ pc' = [pc EXCEPT ![m] = "classify"]
          /\ UNCHANGED <<outcome, reported>>
  /\ UNCHANGED <<kind, viaDevice, ctxDone>>

\* isTimeout(err): hung or ctx-ended attempts time out; down refuses.
Classify(m) ==
  /\ pc[m] = "classify"
  /\ LET timeout == ctxDone \/ kind[m] = "hung"
         dialOK  == kind[m] = "hung" /\ ~viaDevice[m]
     IN outcome' = [outcome EXCEPT ![m] =
                      IF timeout /\ dialOK THEN "unresponsive" ELSE "offline"]
  /\ IF tries[m] >= Attempts \/ ctxDone
       THEN Finish(m)
       ELSE /\ pc' = [pc EXCEPT ![m] = "backoff"] /\ UNCHANGED reported
  /\ UNCHANGED <<kind, viaDevice, tries, ctxDone>>

Backoff(m) ==
  /\ pc[m] = "backoff"
  /\ IF ctxDone
       THEN Finish(m)
       ELSE /\ pc' = [pc EXCEPT ![m] = "call"] /\ UNCHANGED reported
  /\ UNCHANGED <<kind, viaDevice, tries, outcome, ctxDone>>

CtxEnd ==
  /\ AllowCtxEnd /\ ~ctxDone /\ ctxDone' = TRUE
  /\ UNCHANGED <<kind, viaDevice, pc, tries, outcome, reported>>

Next == CtxEnd \/ \E m \in Members : Attempt(m) \/ Classify(m) \/ Backoff(m)

Spec == Init /\ [][Next]_vars /\ \A m \in Members :
          WF_vars(Attempt(m)) /\ WF_vars(Classify(m)) /\ WF_vars(Backoff(m))

AllDone == \A m \in Members : pc[m] = "done"

\* upgrade.go:88-90: one result per targeted member.
ReportedOnce == \A m \in Members : reported[m] <= 1
ReportedExactlyOnceAtEnd == AllDone => \A m \in Members : reported[m] = 1
EveryResultHasOutcome == \A m \in Members : pc[m] = "done" => outcome[m] # "none"
\* upgrade.go:23-28 and 156-157: a hung member is unresponsive, not offline.
HungIsUnresponsive ==
  \A m \in Members : (pc[m] = "done" /\ kind[m] = "hung") => outcome[m] = "unresponsive"
\* A member that never accepted TCP is never called unresponsive.
DownIsOffline ==
  \A m \in Members : (pc[m] = "done" /\ kind[m] = "down") => outcome[m] = "offline"

Terminates == <>AllDone
====

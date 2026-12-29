---- MODULE PairingRevoke ----
(***************************************************************************)
(* Device revocation enforcement on one node, as-is. One device D.        *)
(* Revoke (HTTP), re-pair approval (onApprove) and a replicated record   *)
(* race through Registry.Merge; the registry watcher (run after Merge     *)
(* drops r.mu, so notifications can reorder) marks NATS users dirty; the  *)
(* apply loop and onApprove both reinstall users from reg.List() under    *)
(* natsMu. Claim: a revoked device is dropped from the NATS users         *)
(* (pairing.go:369-375, 520-534) and revocation is permanent              *)
(* (registry.go newer: revoked always wins).                              *)
(*                                                                         *)
(* Action -> Go code (paths relative to internal/):                       *)
(*   RevGet / RevMerge     server/pairing.go:1037-1054 handleRevokeDevice *)
(*                         -> pairing/registry.go:310-326 Revoke: Get,    *)
(*                         then Merge (not atomic)                        *)
(*   ApGet / ApMerge       server/pairing.go:294-308 onApprove: Get, then *)
(*                         Merge with Rev = cur.Rev+1                     *)
(*   ApLock/ApSet          server/pairing.go:309-314 applyNATS under      *)
(*                         natsMu before the poll reports success         *)
(*   Repl                  server/pairing.go:418-433 receive -> Merge of  *)
(*                         a peer record (separate NATS goroutine)        *)
(*   Merge (shared)        pairing/registry.go:281-307: compare/store     *)
(*                         under r.mu, notify after unlock                *)
(*   Notify                server/pairing.go:124-153 watcher: revoked +   *)
(*                         first + bridge -> AfterFunc grace, else        *)
(*                         markNATSDirty                                  *)
(*   Grace                 server/pairing.go:136-139 AfterFunc fires      *)
(*   LoopTake/LoopSet      server/pairing.go:520-534 applyLoop: take      *)
(*                         token, applyNATS (natsMu, List, Set)           *)
(*   markNATSDirty         server/pairing.go:367-372 buffered chan of 1   *)
(* Abstracted: SetClientUsers failure + retry, mesh stop/start, gate,     *)
(* bridge notices, Rev/UpdatedAt ties (rev bounded to 0..3).              *)
(***************************************************************************)
EXTENDS Naturals, Sequences

VARIABLES rev, revoked, notes, dirty, timer, seen, installed, mu,
          rpc, rsnap, apc, asnap, alist, lpc, llist, repl

vars == <<rev, revoked, notes, dirty, timer, seen, installed, mu,
          rpc, rsnap, apc, asnap, alist, lpc, llist, repl>>

Active == rev > 0 /\ ~revoked

\* newer(a, b) from pairing/registry.go:147-158 (ties lose).
Newer(ar, arv) == IF arv # revoked THEN arv ELSE ar > rev

Init == /\ rev = 1 /\ revoked = FALSE /\ notes = <<>> /\ dirty = FALSE
        /\ timer = FALSE /\ seen = FALSE /\ installed = TRUE /\ mu = "none"
        /\ rpc = "idle" /\ rsnap = 0 /\ apc = "idle" /\ asnap = 0
        /\ alist = FALSE /\ lpc = "idle" /\ llist = FALSE /\ repl = TRUE

\* Merge of record (r, rv): store under r.mu and queue the notification.
DoMerge(r, rv) ==
  IF Newer(r, rv)
    THEN /\ rev' = r /\ revoked' = rv /\ notes' = Append(notes, rv)
    ELSE UNCHANGED <<rev, revoked, notes>>

RevGet == /\ rpc = "idle" /\ rsnap' = rev /\ rpc' = IF revoked THEN "done" ELSE "got"
          /\ UNCHANGED <<rev, revoked, notes, dirty, timer, seen, installed, mu,
                         apc, asnap, alist, lpc, llist, repl>>
RevMerge == /\ rpc = "got" /\ DoMerge(rsnap + 1, TRUE) /\ rpc' = "done"
            /\ UNCHANGED <<dirty, timer, seen, installed, mu, rsnap,
                           apc, asnap, alist, lpc, llist, repl>>

ApGet == /\ apc = "idle" /\ asnap' = rev
         /\ apc' = IF revoked THEN "fail" ELSE "got"
         /\ UNCHANGED <<rev, revoked, notes, dirty, timer, seen, installed, mu,
                        rpc, rsnap, alist, lpc, llist, repl>>
ApMerge == /\ apc = "got"
           /\ IF Newer(asnap + 1, FALSE)
                THEN DoMerge(asnap + 1, FALSE) /\ apc' = "lock"
                ELSE UNCHANGED <<rev, revoked, notes>> /\ apc' = "fail"
           /\ UNCHANGED <<dirty, timer, seen, installed, mu, rpc, rsnap,
                          asnap, alist, lpc, llist, repl>>
ApLock == /\ apc = "lock" /\ mu = "none" /\ mu' = "ap" /\ alist' = Active
          /\ apc' = "set"
          /\ UNCHANGED <<rev, revoked, notes, dirty, timer, seen, installed,
                         rpc, rsnap, asnap, lpc, llist, repl>>
ApSet == /\ apc = "set" /\ installed' = alist /\ mu' = "none" /\ apc' = "ok"
         /\ UNCHANGED <<rev, revoked, notes, dirty, timer, seen,
                        rpc, rsnap, asnap, alist, lpc, llist, repl>>

\* A peer's copy of D: a stale non-revoked record at rev 2.
Repl == /\ repl /\ repl' = FALSE /\ DoMerge(2, FALSE)
        /\ UNCHANGED <<dirty, timer, seen, installed, mu, rpc, rsnap,
                       apc, asnap, alist, lpc, llist>>

\* Watcher; the bridge is attached, so a first revocation defers.
Notify == /\ notes # <<>> /\ notes' = Tail(notes)
          /\ IF Head(notes) /\ ~seen
               THEN seen' = TRUE /\ timer' = TRUE /\ UNCHANGED dirty
               ELSE dirty' = TRUE /\ UNCHANGED <<seen, timer>>
          /\ UNCHANGED <<rev, revoked, installed, mu, rpc, rsnap,
                         apc, asnap, alist, lpc, llist, repl>>
Grace == /\ timer /\ timer' = FALSE /\ dirty' = TRUE
         /\ UNCHANGED <<rev, revoked, notes, seen, installed, mu, rpc, rsnap,
                        apc, asnap, alist, lpc, llist, repl>>

LoopTake == /\ lpc = "idle" /\ dirty /\ dirty' = FALSE /\ lpc' = "lock"
            /\ UNCHANGED <<rev, revoked, notes, timer, seen, installed, mu,
                           rpc, rsnap, apc, asnap, alist, llist, repl>>
LoopLock == /\ lpc = "lock" /\ mu = "none" /\ mu' = "loop" /\ llist' = Active
            /\ lpc' = "set"
            /\ UNCHANGED <<rev, revoked, notes, dirty, timer, seen, installed,
                           rpc, rsnap, apc, asnap, alist, repl>>
LoopSet == /\ lpc = "set" /\ installed' = llist /\ mu' = "none" /\ lpc' = "idle"
           /\ UNCHANGED <<rev, revoked, notes, dirty, timer, seen,
                          rpc, rsnap, apc, asnap, alist, llist, repl>>

Next == RevGet \/ RevMerge \/ ApGet \/ ApMerge \/ ApLock \/ ApSet \/ Repl
        \/ Notify \/ Grace \/ LoopTake \/ LoopLock \/ LoopSet

Spec == Init /\ [][Next]_vars
        /\ WF_vars(RevGet) /\ WF_vars(RevMerge) /\ WF_vars(ApGet)
        /\ WF_vars(ApMerge) /\ WF_vars(ApLock) /\ WF_vars(ApSet)
        /\ WF_vars(Notify) /\ WF_vars(Grace) /\ WF_vars(LoopTake)
        /\ WF_vars(LoopLock) /\ WF_vars(LoopSet)

TypeOK == rev \in 0..4 /\ Len(notes) <= 3

\* Revocation is permanent (registry.go:147-149).
RevokedSticky == [][revoked => revoked']_vars
\* A successful approval leaves the device installed unless it was revoked.
ApprovalInstalls == apc = "ok" => (installed \/ revoked)
\* Once every step has settled, a revoked device is not a NATS user.
QuiescentDropped ==
  (notes = <<>> /\ ~dirty /\ ~timer /\ lpc = "idle" /\ apc \in {"idle", "ok", "fail"}
   /\ revoked) => ~installed
\* Revocation is eventually enforced.
EventuallyDropped == revoked ~> ~installed
====

---- MODULE ClusterPairOffer ----
(***************************************************************************)
(* Device pairing offer approval (internal/pairing/offers.go), as-is.     *)
(* One claimed offer; the device (Confirm) and the operator (Approve)      *)
(* race to commit. Both set their flag under m.mu, call                    *)
(* prepareApprovalLocked, drop the lock, run OnApprove (stores and        *)
(* replicates the device), then re-lock to finish.                         *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*   Prepare(p)   offers.go:548-568 (Confirm), 578-595 (Approve),         *)
(*                prepareApprovalLocked 607-626 (sets approving)          *)
(*   CommitOK(p)  commitApproval 628-649: OnApprove ok, endLocked Approved *)
(*   CommitErr(p) commitApproval 637-644: OnApprove error, operatorOK=0   *)
(*   Expire       refreshLocked 178-187 (skips approving)                 *)
(*   Reject       Reject 651-664 (refuses approving/approved)             *)
(*   Abort        Abort 666-690 (refuses approving/approved)              *)
(*   DoubleClaim  Claim 505-511 (second valid claim; skipped if approving)*)
(* Abstracted: MACs/signatures (all valid), claim itself (offer starts    *)
(* claimed), rate limits, tombstones, Poll/Wait, OnApprove partial writes *)
(***************************************************************************)
EXTENDS Naturals

Procs == {"device", "operator"}
Terminal == {"approved", "expired", "aborted", "rejected"}

VARIABLES st, deviceOK, operatorOK, approving, stored, pc, holds

vars == <<st, deviceOK, operatorOK, approving, stored, pc, holds>>

Init == st = "claimed" /\ deviceOK = FALSE /\ operatorOK = FALSE
        /\ approving = FALSE /\ stored = 0
        /\ pc = [p \in Procs |-> "idle"] /\ holds = [p \in Procs |-> FALSE]

Live == st \notin Terminal

Prepare(p) ==
  /\ pc[p] = "idle" /\ Live
  /\ p = "operator" => ~approving
  /\ LET dOK == IF p = "device" THEN TRUE ELSE deviceOK
         oOK == IF p = "operator" THEN TRUE ELSE operatorOK
         get == dOK /\ oOK /\ ~approving /\ st = "claimed"
     IN /\ deviceOK' = dOK /\ operatorOK' = oOK
        /\ approving' = (approving \/ get)
        /\ holds' = [holds EXCEPT ![p] = get]
        /\ pc' = [pc EXCEPT ![p] = IF get THEN "commit" ELSE "idle"]
  /\ UNCHANGED <<st, stored>>

CommitOK(p) ==
  /\ pc[p] = "commit" /\ holds[p]
  /\ stored' = stored + 1 /\ st' = "approved" /\ approving' = FALSE
  /\ pc' = [pc EXCEPT ![p] = "done"] /\ holds' = [holds EXCEPT ![p] = FALSE]
  /\ UNCHANGED <<deviceOK, operatorOK>>

CommitErr(p) ==
  /\ pc[p] = "commit" /\ holds[p]
  /\ approving' = FALSE /\ operatorOK' = FALSE
  /\ pc' = [pc EXCEPT ![p] = "idle"] /\ holds' = [holds EXCEPT ![p] = FALSE]
  /\ UNCHANGED <<st, stored, deviceOK>>

End(s) == Live /\ ~approving /\ st' = s
          /\ UNCHANGED <<deviceOK, operatorOK, approving, stored, pc, holds>>

Next == \/ \E p \in Procs : Prepare(p) \/ CommitOK(p) \/ CommitErr(p)
        \/ End("expired") \/ End("rejected") \/ End("aborted")

Spec == Init /\ [][Next]_vars

\* A paired device record is written once per offer.
StoredAtMostOnce == stored <= 1
\* An approved offer has a stored device and vice versa.
ApprovedIffStored == (st = "approved") <=> (stored = 1)
\* The approving freeze holds: nothing ends the offer mid-commit.
NoEndWhileApproving == approving => st = "claimed"
====

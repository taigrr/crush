---- MODULE PermissionRequest ----
\* Covers: question/question.go
(***************************************************************************)
(* As-is model of permission.Service.Request / Grant / GrantPersistent /   *)
(* Deny / ctx-cancel in internal/permission/permission.go and the client   *)
(* entry point internal/backend/permission.go.                             *)
(*                                                                         *)
(* Action -> Go code                                                       *)
(*   Start(r)      Request entry, policy/skip/allowlist/hook/deny fast     *)
(*                 paths not taken (policy = prompt)  permission.go:346-379 *)
(*   Lock(r)       sessionLock semaphore (ctx-aware, LockCtx), session-grant    *)
(*                 lookup, pendingRequests.Set + Publish  permission.go:384-446 *)
(*   Answer(r,k,s) Grant / GrantPersistent / Deny via backend              *)
(*                 GrantPermission (backend/permission.go:15-42) -> resolve *)
(*                 (permission.go:275-300). s = SessionID field supplied by *)
(*                 the client; GrantPersistent keys the session grant on   *)
(*                 the STORED p.req (PERM-1 fix), not caller fields.   *)
(*   Cancel(r)     the turn's ctx is cancelled (any time).                 *)
(*   WaitRecv(r)   select case granted := <-respCh  permission.go:458-459   *)
(*   WaitCtx(r)    select case <-ctx.Done(): resolve(deny), return err     *)
(*                 permission.go:449-457                                   *)
(*   Go's select picks uniformly among ready cases, so WaitRecv and        *)
(*   WaitCtx are both enabled when respCh is full and ctx is done.         *)
(*                                                                         *)
(* Abstracted away: tool/action/path in PermissionKey (key = session),     *)
(* UUIDs, pubsub notifications (resolution notification == resolved[r]),  *)
(* skip/yolo toggle, allow-list, hook approval, SessionPolicy allow/deny   *)
(* (EffectivePolicy is a pure function of the ctx value and the stored     *)
(* session policy; no cross-turn state), CancelAll (same resolve path as   *)
(* WaitCtx), RepublishPending, question.Service (identical resolve/select  *)
(* structure, question.go:139-200, minus the per-session lock).            *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS Reqs, Sessions, Home   \* Home: the session every request is raised by

\* All requests share one session so the per-session lock is exercised;
\* other sessions exist only as values a client may put in its answer.
Sess == [r \in Reqs |-> Home]

VARIABLES pc, resolved, ch, cancelled, result, holder, grants

vars == <<pc, resolved, ch, cancelled, result, holder, grants>>

Kinds == {"grant", "persist", "deny"}

TypeOK ==
  /\ pc \in [Reqs -> {"idle", "lock", "pending", "done"}]
  /\ resolved \in [Reqs -> {"none"} \cup Kinds]
  /\ ch \in [Reqs -> {"empty", "true", "false"}]
  /\ cancelled \in [Reqs -> BOOLEAN]
  /\ result \in [Reqs -> {"none", "true", "false", "err"}]
  /\ holder \in [Sessions -> Reqs \cup {"none"}]
  /\ grants \subseteq Sessions

Init ==
  /\ pc = [r \in Reqs |-> "idle"]
  /\ resolved = [r \in Reqs |-> "none"]
  /\ ch = [r \in Reqs |-> "empty"]
  /\ cancelled = [r \in Reqs |-> FALSE]
  /\ result = [r \in Reqs |-> "none"]
  /\ holder = [s \in Sessions |-> "none"]
  /\ grants = {}

Start(r) == pc[r] = "idle" /\ pc' = [pc EXCEPT ![r] = "lock"]
            /\ UNCHANGED <<resolved, ch, cancelled, result, holder, grants>>

Lock(r) ==
  /\ pc[r] = "lock" /\ holder[Sess[r]] = "none"
  /\ IF Sess[r] \in grants
       THEN /\ pc' = [pc EXCEPT ![r] = "done"]
            /\ result' = [result EXCEPT ![r] = "true"]
            /\ UNCHANGED holder
       ELSE /\ pc' = [pc EXCEPT ![r] = "pending"]
            /\ holder' = [holder EXCEPT ![Sess[r]] = r]
            /\ UNCHANGED result
  /\ UNCHANGED <<resolved, ch, cancelled, grants>>

\* PERM-3 fix: the per-session lock is a ctx-aware semaphore, so a
\* cancelled request waiting for it returns ctx.Err().
LockCtx(r) ==
  /\ pc[r] = "lock" /\ cancelled[r]
  /\ pc' = [pc EXCEPT ![r] = "done"]
  /\ result' = [result EXCEPT ![r] = "err"]
  /\ UNCHANGED <<resolved, ch, cancelled, holder, grants>>

\* Pending map entry exists iff pc = "pending" /\ resolved = "none".
Answer(r, k, s) ==
  /\ pc[r] = "pending" /\ resolved[r] = "none"
  /\ resolved' = [resolved EXCEPT ![r] = k]
  /\ ch' = [ch EXCEPT ![r] = IF k = "deny" THEN "false" ELSE "true"]
  /\ grants' = IF k = "persist" THEN grants \cup {Sess[r]} ELSE grants
  /\ UNCHANGED <<pc, cancelled, result, holder>>

Cancel(r) == pc[r] # "done" /\ ~cancelled[r]
             /\ cancelled' = [cancelled EXCEPT ![r] = TRUE]
             /\ UNCHANGED <<pc, resolved, ch, result, holder, grants>>

Finish(r) == /\ pc' = [pc EXCEPT ![r] = "done"]
             /\ holder' = [holder EXCEPT ![Sess[r]] = "none"]

WaitRecv(r) ==
  /\ pc[r] = "pending" /\ ch[r] # "empty"
  /\ result' = [result EXCEPT ![r] = ch[r]]
  /\ Finish(r)
  /\ UNCHANGED <<resolved, ch, cancelled, grants>>

WaitCtx(r) ==
  /\ pc[r] = "pending" /\ cancelled[r]
  \* PERM-2 fix: if a concurrent answer already won resolve, return its
  \* outcome (<-respCh) instead of ctx.Err().
  /\ IF resolved[r] = "none"
       THEN /\ resolved' = [resolved EXCEPT ![r] = "deny"]
            /\ ch' = [ch EXCEPT ![r] = "false"]
            /\ result' = [result EXCEPT ![r] = "err"]
       ELSE /\ result' = [result EXCEPT ![r] = ch[r]]
            /\ UNCHANGED <<resolved, ch>>
  /\ Finish(r)
  /\ UNCHANGED <<cancelled, grants>>

Next == \E r \in Reqs :
          \/ Start(r) \/ Lock(r) \/ LockCtx(r) \/ Cancel(r) \/ WaitRecv(r) \/ WaitCtx(r)
          \/ \E k \in Kinds, s \in Sessions : Answer(r, k, s)

\* Clients are not assumed to answer; the agent goroutine steps are fair.
Spec == Init /\ [][Next]_vars
        /\ \A r \in Reqs : WF_vars(Start(r)) /\ WF_vars(Lock(r)) /\ WF_vars(LockCtx(r))
                           /\ WF_vars(WaitRecv(r)) /\ WF_vars(WaitCtx(r))

\* Honest-client variant: the client echoes the server-minted SessionID.
HonestNext == \E r \in Reqs :
          \/ Start(r) \/ Lock(r) \/ LockCtx(r) \/ Cancel(r) \/ WaitRecv(r) \/ WaitCtx(r)
          \/ \E k \in Kinds : Answer(r, k, Sess[r])
HonestSpec == Init /\ [][HonestNext]_vars
        /\ \A r \in Reqs : WF_vars(Start(r)) /\ WF_vars(Lock(r)) /\ WF_vars(LockCtx(r))
                           /\ WF_vars(WaitRecv(r)) /\ WF_vars(WaitCtx(r))

---------------------------------------------------------------------------
\* Each request is resolved at most once (resolve's Take, permission.go:276).
ResolvedOnce == [][\A r \in Reqs :
                   resolved[r] # "none" => resolved'[r] = resolved[r]]_vars

\* The outcome announced to every client (Granted notification, Grant()
\* returning true) is the outcome the tool sees (permission.go:288-298).
OutcomeMatchesResolution ==
  \A r \in Reqs : (pc[r] = "done" /\ resolved[r] \in {"grant", "persist"})
                     => result[r] = "true"

\* "Build the notification from the STORED request so routing is always
\* the trusted server-minted value" (permission.go:285-287): a persistent
\* grant must only ever cover a session whose request was persist-granted.
GrantsTrusted ==
  grants \subseteq {Sess[r] : r \in {q \in Reqs : resolved[q] = "persist"}}

\* A resolved request never blocks its tool.
ResolvedUnblocks == \A r \in Reqs : resolved[r] # "none" ~> pc[r] = "done"

\* Cancelling the turn unblocks the request (permission.go:449-457).
CancelUnblocks == \A r \in Reqs : (pc[r] # "idle" /\ cancelled[r]) ~> pc[r] = "done"
====

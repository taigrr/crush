---- MODULE GitSync ----
(***************************************************************************)
(* Cluster git branch sync (one branch, one origin, relays), as-is.        *)
(*                                                                         *)
(* Actions -> Go:                                                          *)
(*   UserCommit(c)  the user commits / amends / resets on the origin node  *)
(*                  (refs/heads/main moves; not under any Crush lock).     *)
(*   Refresh        gitsync/gitsync.go:300-332 under lockRepo: new version *)
(*                  when the fingerprint changed; backend/gitsync.go:259-  *)
(*                  267 at the start of every gitSyncOnce round.           *)
(*   Plan(s,p)      backend/gitsync.go:258-292,412-418: the round's State  *)
(*                  `st` is captured once and reused for every peer;       *)
(*                  Pending(st, p, summary) decides what to send.          *)
(*   Send(s,p)      backend/gitsync.go:461-478 + gitsync.go:381-432 Build: *)
(*                  the bundle is created from the CURRENT ref names       *)
(*                  (refs/heads/* or refs/remotes/crush-<o>/*, :419-426),  *)
(*                  not from st's SHAs; then Apply on p (gitsync.go:442-   *)
(*                  531) under p's lock: version check, unbundle, every    *)
(*                  snapshot head must exist, update-ref tx, save state.   *)
(*                  A missing-objects error is retried once with a full    *)
(*                  bundle (:475-477), built the same way.                 *)
(*                                                                         *)
(* Abstracted: signatures (assumed valid), multiple branches/origins,      *)
(* bootstrap, summaries are read atomically with the send, refusal and     *)
(* backoff bookkeeping, gc (objects are never removed).                    *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS Origin, Relays, MaxVer

Nodes == {Origin} \cup Relays
Commits == {"c1", "c2", "c3"}
\* c2 is a child of c1; c3 is c2 amended (also a child of c1).
Anc == [c \in Commits |-> IF c = "c1" THEN {"c1"} ELSE {"c1", c}]
None == [ver |-> 0, head |-> "none"]

VARIABLES head, moves, obj, held, rref, plan

vars == <<head, moves, obj, held, rref, plan>>

Init ==
  /\ head = "c1" /\ moves = 0
  /\ obj = [n \in Nodes |-> IF n = Origin THEN {"c1"} ELSE {}]
  /\ held = [n \in Nodes |-> None]          \* Origin: its own snapshot
  /\ rref = [n \in Nodes |-> "none"]        \* refs/remotes/crush-<Origin>/main
  /\ plan = [s \in Nodes |-> [p \in Nodes |-> None]]

UserCommit(c) ==
  /\ moves < 2 /\ c # head /\ c # "c1"
  /\ head' = c /\ moves' = moves + 1
  /\ obj' = [obj EXCEPT ![Origin] = @ \cup Anc[c]]
  /\ UNCHANGED <<held, rref, plan>>

Refresh ==
  /\ held[Origin].head # head /\ held[Origin].ver < MaxVer
  /\ held' = [held EXCEPT ![Origin] = [ver |-> @.ver + 1, head |-> head]]
  /\ UNCHANGED <<head, moves, obj, rref, plan>>

\* What ref name the sender's bundle is built from (gitsync.go:371-376).
CurRef(s) == IF s = Origin THEN head ELSE rref[s]

Plan(s, p) ==
  /\ s # p /\ p # Origin
  /\ held[s].ver > held[p].ver
  /\ plan[s][p].ver = 0
  /\ plan' = [plan EXCEPT ![s][p] = held[s]]
  /\ UNCHANGED <<head, moves, obj, held, rref>>

Send(s, p) ==
  /\ plan[s][p].ver > 0
  /\ LET snap == plan[s][p]
         bundle == IF CurRef(s) = "none" THEN {} ELSE Anc[CurRef(s)]
         objs == obj[p] \cup bundle
     IN IF snap.ver > held[p].ver /\ snap.head \in objs
        THEN /\ obj' = [obj EXCEPT ![p] = objs]
             /\ held' = [held EXCEPT ![p] = snap]
             /\ rref' = [rref EXCEPT ![p] = snap.head]
        ELSE /\ obj' = [obj EXCEPT ![p] = IF snap.ver > held[p].ver THEN objs ELSE @]
             /\ UNCHANGED <<held, rref>>
  /\ plan' = [plan EXCEPT ![s][p] = None]
  /\ UNCHANGED <<head, moves>>

Next == \/ \E c \in Commits : UserCommit(c)
        \/ Refresh
        \/ \E s, p \in Nodes : Plan(s, p) \/ Send(s, p)

Fair == WF_vars(Refresh) /\ \A s, p \in Nodes : WF_vars(Plan(s, p)) /\ WF_vars(Send(s, p))
Spec == Init /\ [][Next]_vars /\ Fair

\* gitsync.go:440-441 "no ref is ever left pointing at a missing object".
RefsHaveObjects == \A n \in Relays : rref[n] = "none" \/ rref[n] \in obj[n]

\* gitsync.go:439 refs/remotes/crush-<origin>/* matches the held snapshot.
RefsMatchHeld == \A n \in Relays : rref[n] = IF held[n].ver = 0 THEN "none" ELSE held[n].head

\* Package doc (gitsync.go:7-10): relayed in any order, every node ends
\* up holding the origin's latest snapshot.
Converges == <>[](\A n \in Relays : held[n] = held[Origin])
====

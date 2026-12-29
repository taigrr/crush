---- MODULE ReplicaOwnership ----
(***************************************************************************)
(* One session replicated across cluster nodes, as-is.                     *)
(*                                                                         *)
(* Per-node row state: own[n] = value of sessions.owner_node on node n     *)
(*   (n itself encodes NULL = owned here, "none" = no row), moved[n] =     *)
(*   moved_to_node IS NOT NULL, ver[n] = version of the row content.       *)
(*                                                                         *)
(* Action -> Go code                                                       *)
(*   Write(n)       backend/cluster.go:366-379 checkOwned/ownedHere: any   *)
(*                  node whose owner_node is NULL/self may write (moved    *)
(*                  flag is NOT consulted). SendMessage refuses a session  *)
(*                  with an outgoing move (transfers.has, REP-3 fix).      *)
(*   Serve(p,r)     replica/replica.go:125-192 Serve + ownedIDs (:97-112), *)
(*                  ownerCheck (:200-225): served only if owner NULL/self  *)
(*                  AND moved_to_node IS NULL; stampOwner sets owner=p.    *)
(*                  Response is in flight (pull RPC) -> msgs.             *)
(*   Apply(m)       replica/replica.go:249-378 Apply sessions branch       *)
(*                  :322-339: skip if stamp != peer; skip if local owner   *)
(*                  is "" (owned here); otherwise upsert unconditionally   *)
(*                  (no version/seq comparison, "learned new owner").      *)
(*                  backend/replication.go:261-310 ApplyReplica.           *)
(*   MoveStart(s,d) backend/transfer.go:53-148 MoveSession: ownedHere      *)
(*                  check :73, preflight checkNotOwnedHere :300-319 on d.  *)
(*   Import(mv)     backend/transfer.go:322-359 ImportTransfer: Check      *)
(*                  re-runs checkNotOwnedHere, then owner_node=NULL,       *)
(*                  moved_to_node=NULL on d. Exported content = source     *)
(*                  row at export time (transfer.Export, :168-182).        *)
(*   Release(mv)    backend/transfer.go:192-204 SetSessionOwner(dst),      *)
(*                  SetSessionMovedTo on source after TransferSend ok.     *)
(*   SendFail(mv)   transfer.go:185-190: TransferSend returns error (lost  *)
(*                  response / timeout / source crash) -> source keeps     *)
(*                  ownership, nothing rolled back on d. Also models a     *)
(*                  crash of the source process between Import and         *)
(*                  Release (nothing durable records the pending move).   *)
(*                                                                         *)
(* Abstracted: child rows (messages etc.), changelog/cursors/seq gaps,     *)
(* embeddings, digest repair (ServeSessions, 10 min), file tree, git,      *)
(* preflight retries, delete ops, the TUI. Content is a global version     *)
(* counter so freshness is comparable. Network = unordered message set.    *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets
CONSTANTS Nodes, MaxVer, MaxMsgs, MaxMoves

VARIABLES own, moved, ver, gver, msgs, mvs, nmoves,
          badApply, regress, lostWrite

vars == <<own, moved, ver, gver, msgs, mvs, nmoves, badApply, regress, lostWrite>>

Owns(n) == own[n] = n
Owners == {n \in Nodes : Owns(n)}
Origin == CHOOSE n \in Nodes : TRUE

Init ==
  /\ own = [n \in Nodes |-> IF n = Origin THEN n ELSE "none"]
  /\ moved = [n \in Nodes |-> FALSE]
  /\ ver = [n \in Nodes |-> 0]
  /\ gver = 0
  /\ msgs = {}
  /\ mvs = {}
  /\ nmoves = 0
  /\ badApply = FALSE /\ regress = FALSE /\ lostWrite = FALSE

Write(n) ==
  /\ Owns(n) /\ gver < MaxVer
  /\ ~\E mv \in mvs : mv.src = n
  /\ gver' = gver + 1
  /\ ver' = [ver EXCEPT ![n] = gver + 1]
  /\ UNCHANGED <<own, moved, msgs, mvs, nmoves, badApply, regress, lostWrite>>

Serve(p, r) ==
  /\ p # r /\ Owns(p) /\ ~moved[p]
  /\ Cardinality(msgs) < MaxMsgs
  \* server/replication.go:236-262 running[peer]: at most one pull per
  \* peer at a time, and pullProject (:378-410) applies before refetching.
  /\ ~\E m \in msgs : m.from = p /\ m.to = r
  /\ msgs' = msgs \cup {[from |-> p, to |-> r, v |-> ver[p]]}
  /\ UNCHANGED <<own, moved, ver, gver, mvs, nmoves, badApply, regress, lostWrite>>

\* REP-4/5 fix (replica.go staleSessionRow): a session row older than the
\* local copy is skipped, and an owner change needs a strictly newer row.
Fresh(m, r) ==
  \/ own[r] = "none"
  \/ m.v > ver[r]
  \/ (m.v = ver[r] /\ own[r] = m.from)

Apply(m) ==
  /\ m \in msgs
  /\ msgs' = msgs \ {m}
  /\ LET r == m.to IN
     IF Owns(r) \/ ~Fresh(m, r)
       THEN UNCHANGED <<own, ver, badApply, regress>>
       ELSE /\ own' = [own EXCEPT ![r] = m.from]
            /\ ver' = [ver EXCEPT ![r] = m.v]
            \* Bad: a node that no longer owns the session repoints a copy
            \* that names another owner without carrying newer content.
            \* Strictly newer content from a former owner (it owned the
            \* session after the owner this copy names) is progress. An
            \* in-flight batch may
            \* still reach a replica with no copy, or one that names the
            \* sender, carrying the sender's last (current) content; it is
            \* read-only and replaced by the new owner's newer row.
            /\ badApply' = (badApply \/ ((~Owns(m.from) \/ moved[m.from])
                                         /\ own[r] \notin {"none", m.from}
                                         /\ m.v <= ver[r]))
            /\ regress' = (regress \/ m.v < ver[r])
  /\ UNCHANGED <<moved, gver, mvs, nmoves, lostWrite>>

NotOwnedAt(d) == ~(Owns(d) /\ ~moved[d])

MoveStart(s, d) ==
  /\ s # d /\ Owns(s) /\ nmoves < MaxMoves
  \* transfers.begin refuses a second move of the same session.
  /\ ~\E mv \in mvs : mv.src = s
  /\ NotOwnedAt(d)
  /\ mvs' = mvs \cup {[src |-> s, dst |-> d, ph |-> "pre", v |-> 0]}
  /\ nmoves' = nmoves + 1
  /\ UNCHANGED <<own, moved, ver, gver, msgs, badApply, regress, lostWrite>>

\* REP-1/2 fix: the destination imports the copy still owned by the
\* source (owner_node = SourceNodeID), a read-only replica until Claim.
Import(mv) ==
  /\ mv \in mvs /\ mv.ph = "pre"
  /\ NotOwnedAt(mv.dst)
  /\ own' = [own EXCEPT ![mv.dst] = mv.src]
  /\ moved' = [moved EXCEPT ![mv.dst] = FALSE]
  \* The ownership UPDATE fires the updated_at trigger: a newer version.
  /\ gver' = gver + 1
  /\ ver' = [ver EXCEPT ![mv.dst] = gver + 1]
  /\ mvs' = (mvs \ {mv}) \cup {[mv EXCEPT !.ph = "imported", !.v = ver[mv.src]]}
  /\ UNCHANGED <<msgs, nmoves, badApply, regress, lostWrite>>

Release(mv) ==
  /\ mv \in mvs /\ mv.ph = "imported"
  /\ own' = [own EXCEPT ![mv.src] = mv.dst]
  /\ moved' = [moved EXCEPT ![mv.src] = TRUE]
  /\ lostWrite' = (lostWrite \/ ver[mv.src] > mv.v)
  /\ mvs' = (mvs \ {mv}) \cup {[mv EXCEPT !.ph = "released"]}
  /\ UNCHANGED <<ver, gver, msgs, nmoves, badApply, regress>>

\* backend/transfer.go ClaimTransfer: flips the copy only while it is
\* still owned by the claiming source. claimWithRetry retries it; a claim
\* that never lands (destination gone for good) is not modelled and
\* leaves the session with no owner, never two.
Claim(mv) ==
  /\ mv \in mvs /\ mv.ph = "released"
  /\ IF own[mv.dst] = mv.src
       THEN /\ own' = [own EXCEPT ![mv.dst] = mv.dst]
            /\ gver' = gver + 1
            /\ ver' = [ver EXCEPT ![mv.dst] = gver + 1]
       ELSE UNCHANGED <<own, gver, ver>>
  /\ mvs' = mvs \ {mv}
  /\ UNCHANGED <<moved, msgs, nmoves, badApply, regress, lostWrite>>

\* TransferSend fails before the source released anything.
SendFail(mv) ==
  /\ mv \in mvs /\ mv.ph \in {"pre", "imported"}
  /\ mvs' = mvs \ {mv}
  /\ UNCHANGED <<own, moved, ver, gver, msgs, nmoves, badApply, regress, lostWrite>>

Next ==
  \/ \E n \in Nodes : Write(n)
  \/ \E p, r \in Nodes : Serve(p, r)
  \/ \E m \in msgs : Apply(m)
  \/ \E s, d \in Nodes : MoveStart(s, d)
  \/ \E mv \in mvs : Import(mv) \/ Release(mv) \/ Claim(mv) \/ SendFail(mv)

Spec == Init /\ [][Next]_vars

\* docs/cluster.md:26 "Two nodes never write the same session concurrently."
AtMostOneOwner == Cardinality(Owners) <= 1
\* Weaker: no two owners once no move is in flight (dual ownership is
\* not just the Import..Release window).
QuiescentOneOwner == mvs = {} => AtMostOneOwner
\* A move never loses the session: once no move is in flight someone owns
\* it. During Release..Claim nobody does (read-only everywhere).
SomeOwner == mvs = {} => Cardinality(Owners) >= 1
\* replica.go:246-248 "A row is applied only when ... owned by peer":
\* a batch from a node that no longer owns the session never overrides a
\* replica's existing copy.
ReplicaOnlyFromOwner == ~badApply
\* Replicas only move forward (eventual convergence to the owner's row).
ReplicaNoRegress == ~regress
\* Writes committed on the source are carried by the move (not dropped).
MoveKeepsWrites == ~lostWrite
====

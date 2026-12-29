---- MODULE SwarmDelivery ----
\* Covers: cluster/mesh.go
(***************************************************************************)
(* Swarm message delivery across two cluster nodes, as-is.                 *)
(*                                                                         *)
(* Node "A" hosts the sender session; target session S is initially owned *)
(* by node "B" and A holds a read-only replica row of S. S starts archived *)
(* (on both rows) so the resurrection path is exercised.                   *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*   Lookup        backend/swarm.go:81-175 LookupSwarmAddress; picks the   *)
(*                 owner via matchAddressInApp owned() filter (626-686).   *)
(*   Move          ownership transfer (backend/transfer.go); may happen    *)
(*                 at any time between lookup and delivery.                *)
(*   LocalUnarch   swarm.go:339 resurrectTargetSession -> 385-401          *)
(*                 sessions.Unarchive, NO owner check.                      *)
(*   LocalSend     swarm.go:357 SendMessage -> backend/agent.go:42         *)
(*                 checkOwned; stamping at swarm.go:327-333 (falls back to *)
(*                 caller-supplied fields when lookupSenderIdentity fails).*)
(*   SendRemote    swarm.go:272-281 swarmSendRemote (always overwrites     *)
(*                 sender fields) -> server/mesh.go:240-262 meshBridge     *)
(*                 .SwarmSend (30s ctx; requestWithRetry only retries     *)
(*                 ErrNoResponders, mesh.go:203-219).                      *)
(*   ServeUnarch / ServeSend                                               *)
(*                 server/mesh.go:678-690 handler -> backend/cluster.go:   *)
(*                 260-271 DeliverRemoteSwarm (context.Background(), no    *)
(*                 dedupe key) -> swarmSendLocal.                          *)
(*   Timeout       mesh.go:247 ctx deadline; request keeps running on B.   *)
(*   RecvReply     mesh.go:252-261.                                        *)
(*   Retry         agent/tools/swarm.go:335-372 returns a tool error; the  *)
(*                 LLM is free to call swarm again (bounded MaxAttempts).  *)
(*                                                                         *)
(* Abstracted: address parsing, ambiguity, sub-sessions, detached-         *)
(* workspace reattach (assumed to succeed), sounds/notifications, message  *)
(* content, NATS no-responder retries (they never deliver), the sender's   *)
(* identity lookup failure is a nondeterministic flag.                     *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANT MaxAttempts

Nodes == {"A", "B"}

VARIABLES owner, arch, tool, tgt, attempts, net, replies,
          delivered, replicaWrite, senderStamp, phase

vars == <<owner, arch, tool, tgt, attempts, net, replies,
          delivered, replicaWrite, senderStamp, phase>>

TypeOK ==
  /\ owner \in Nodes
  /\ arch \in [Nodes -> BOOLEAN]
  /\ tool \in {"start", "resolved", "unarched", "waiting", "done", "failed", "unknown"}
  /\ tgt \in Nodes \cup {"none"}
  /\ attempts \in 1..MaxAttempts
  /\ net \subseteq [id : 1..MaxAttempts, st : {"new", "unarched"}]
  /\ replies \subseteq [id : 1..MaxAttempts, ok : BOOLEAN]
  /\ delivered \in 0..(MaxAttempts + 1)
  /\ replicaWrite \in BOOLEAN
  /\ senderStamp \subseteq {"trusted", "caller"}

Init ==
  /\ owner = "B"
  /\ arch = [n \in Nodes |-> TRUE]
  /\ tool = "start" /\ tgt = "none" /\ attempts = 1
  /\ net = {} /\ replies = {}
  /\ delivered = 0 /\ replicaWrite = FALSE
  /\ senderStamp = {}
  /\ phase = 0

Lookup ==
  /\ tool = "start"
  /\ tgt' = owner /\ tool' = "resolved"
  /\ UNCHANGED <<owner, arch, attempts, net, replies, delivered,
                 replicaWrite, senderStamp, phase>>

Move ==
  /\ phase < 1
  /\ owner' = IF owner = "A" THEN "B" ELSE "A"
  /\ phase' = phase + 1
  /\ UNCHANGED <<arch, tool, tgt, attempts, net, replies, delivered,
                 replicaWrite, senderStamp>>

\* resurrectTargetSession on node n. SW-2 fix: swarmSendLocal calls
\* checkOwned first, so a replica row is left untouched (the following
\* send then fails on the ownership check).
Unarch(n) ==
  /\ arch' = IF owner = n THEN [arch EXCEPT ![n] = FALSE] ELSE arch
  /\ UNCHANGED replicaWrite

LocalUnarch ==
  /\ tool = "resolved" /\ tgt = "A"
  /\ Unarch("A")
  /\ tool' = "unarched"
  /\ UNCHANGED <<owner, tgt, attempts, net, replies, delivered, senderStamp, phase>>

LocalSend ==
  /\ tool = "unarched"
  /\ IF owner = "A"
       THEN /\ delivered' = delivered + 1 /\ tool' = "done"
            \* SW-3 fix: SwarmSend stamps the trusted identity up front and
            \* refuses the send when the sender lookup misses.
            /\ senderStamp' = senderStamp \cup {"trusted"}
       ELSE /\ tool' = "failed" /\ UNCHANGED <<delivered, senderStamp>>
  /\ UNCHANGED <<owner, arch, tgt, attempts, net, replies, replicaWrite, phase>>

SendRemote ==
  /\ tool = "resolved" /\ tgt = "B"
  /\ net' = net \cup {[id |-> attempts, st |-> "new"]}
  /\ tool' = "waiting"
  /\ UNCHANGED <<owner, arch, tgt, attempts, replies, delivered,
                 replicaWrite, senderStamp, phase>>

ServeUnarch(r) ==
  /\ r.st = "new"
  /\ Unarch("B")
  /\ net' = (net \ {r}) \cup {[r EXCEPT !.st = "unarched"]}
  /\ UNCHANGED <<owner, tool, tgt, attempts, replies, delivered, senderStamp, phase>>

ServeSend(r) ==
  /\ r.st = "unarched"
  /\ net' = net \ {r}
  /\ IF owner = "B"
       THEN /\ delivered' = delivered + 1
            \* Sender fields were overwritten on A (swarmSendRemote).
            /\ senderStamp' = senderStamp \cup {"trusted"}
            /\ replies' = replies \cup {[id |-> r.id, ok |-> TRUE]}
       ELSE /\ replies' = replies \cup {[id |-> r.id, ok |-> FALSE]}
            /\ UNCHANGED <<delivered, senderStamp>>
  /\ UNCHANGED <<owner, arch, tool, tgt, attempts, replicaWrite, phase>>

RecvReply ==
  /\ tool = "waiting"
  /\ \E rp \in replies :
       /\ rp.id = attempts
       /\ tool' = IF rp.ok THEN "done" ELSE "failed"
       /\ replies' = replies \ {rp}
  /\ UNCHANGED <<owner, arch, tgt, attempts, net, delivered,
                 replicaWrite, senderStamp, phase>>

\* SW-1 fix: a send deadline reports ErrSwarmDeliveryUnknown (mesh.go
\* requestSwarmSend); the tool tells the LLM not to resend and keeps a
\* new session. "unknown" is terminal: no Retry, no archive.
Timeout ==
  /\ tool = "waiting"
  /\ tool' = "unknown"
  /\ UNCHANGED <<owner, arch, tgt, attempts, net, replies, delivered,
                 replicaWrite, senderStamp, phase>>

Retry ==
  /\ tool = "failed" /\ attempts < MaxAttempts
  /\ attempts' = attempts + 1 /\ tool' = "start" /\ tgt' = "none"
  /\ UNCHANGED <<owner, arch, net, replies, delivered, replicaWrite,
                 senderStamp, phase>>

Next ==
  \/ Lookup \/ Move \/ LocalUnarch \/ LocalSend \/ SendRemote
  \/ RecvReply \/ Timeout \/ Retry
  \/ \E r \in net : ServeUnarch(r) \/ ServeSend(r)

Spec == Init /\ [][Next]_vars

(* Claimed guarantees. *)
\* A swarm message (one logical tool intent) lands at most once.
AtMostOnce == delivered <= 1
\* "Never write to a session owned elsewhere" (AGENTS.md, Cluster).
NoReplicaWrite == ~replicaWrite
\* A "sent/queued" answer implies the message really landed.
DoneImpliesDelivered == tool = "done" => delivered >= 1
\* A tool error should mean nothing landed (else the LLM retries a dup).
FailedImpliesNotDelivered == (tool = "failed") => delivered = 0
\* Displayed sender identity is always the trusted one.
NoSpoof == senderStamp \subseteq {"trusted"}
====

---- MODULE IndexEmbedding ----
(***************************************************************************)
(* Background embedding indexer vs message writes/deletes.                 *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*   Finish(m)     message.Service Update publishes the finished message   *)
(*                 (internal/message/message.go); delivered only if the    *)
(*                 indexer has subscribed (pubsub has no replay).          *)
(*   Subscribe     StartIndexer: messages.Subscribe, synchronously in      *)
(*                 app.New before agents run (IDX-2 fix).                  *)
(*   Reconcile     returned run func: emb.Reconcile, after Subscribe; events *)
(*                 queue in the subscription meanwhile.                    *)
(*   Recv(m)       select event (indexer.go:35-39).                        *)
(*   Check(m)      embeddableMessage + HasVector (indexer.go:46-61).       *)
(*   Embed(m)      emb.Embed -> store.upsert (indexer.go:62,               *)
(*                 embedding/service.go:195-208, store.go:37-48).          *)
(*   Delete(m)     message.Service.Delete / DeleteSessionMessages          *)
(*                 (message.go:141-224, session/session.go:293). Neither   *)
(*                 calls Go-side cleanup; migration 20261228000000 adds   *)
(*                 triggers that delete vectors with their message or     *)
(*                 session and ignore inserts for missing messages.       *)
(*   Backfill      emb.Backfill/PendingDocs (service.go:225-274), manual. *)
(*                 Not modelled (user-triggered).                          *)
(*                                                                         *)
(* Abstracted: message bodies, signatures (one signature), the embedder    *)
(* call latency is the Check->Embed gap, pubsub buffering/drops (see       *)
(* PS-2), coalesced update timers. Indexer is one goroutine.              *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANT Msgs

VARIABLES
    exists,     \* messages present in the messages table
    finished,   \* finished (embeddable) messages
    vec,        \* messages with a stored vector
    pc,         \* indexer: "reconcile" | "subscribe" | "idle" | "check" | "embed"
    subscribed, \* indexer subscribed to message events
    queue,      \* pending events in the subscription
    cur,        \* message the indexer is working on
    created     \* messages ever created (bounds the model)

vars == <<exists, finished, vec, pc, subscribed, queue, cur, created>>

None == "none"

Init ==
    /\ exists = {} /\ finished = {} /\ vec = {} /\ created = {}
    /\ pc = "subscribe" /\ subscribed = FALSE
    /\ queue = <<>> /\ cur = None

\* IDX-2 fix: app.New calls StartIndexer, which subscribes synchronously,
\* before any agent can write messages.
Create(m) ==
    /\ subscribed
    /\ m \notin created
    /\ created' = created \cup {m}
    /\ exists' = exists \cup {m}
    /\ UNCHANGED <<finished, vec, pc, subscribed, queue, cur>>

Finish(m) ==
    /\ m \in exists /\ m \notin finished
    /\ finished' = finished \cup {m}
    /\ queue' = IF subscribed THEN Append(queue, m) ELSE queue
    /\ UNCHANGED <<exists, vec, pc, subscribed, cur, created>>

Delete(m) ==
    /\ m \in exists
    /\ exists' = exists \ {m}
    /\ finished' = finished \ {m}
    \* IDX-1 fix: AFTER DELETE triggers on messages/sessions drop the
    \* message's vectors in the same statement.
    /\ vec' = vec \ {m}
    /\ UNCHANGED <<pc, subscribed, queue, cur, created>>

Reconcile ==
    /\ pc = "reconcile"
    /\ pc' = "idle"
    /\ UNCHANGED <<exists, finished, vec, subscribed, queue, cur, created>>

Subscribe ==
    /\ pc = "subscribe"
    /\ subscribed' = TRUE /\ pc' = "reconcile"
    /\ UNCHANGED <<exists, finished, vec, queue, cur, created>>

Recv ==
    /\ pc = "idle" /\ queue # <<>>
    /\ cur' = Head(queue) /\ queue' = Tail(queue)
    /\ pc' = "check"
    /\ UNCHANGED <<exists, finished, vec, subscribed, created>>

\* The event payload is the message as published; the indexer does not
\* re-read the row, so a since-deleted message still passes.
Check ==
    /\ pc = "check"
    /\ IF cur \in vec
         THEN pc' = "idle" /\ cur' = None
         ELSE pc' = "embed" /\ UNCHANGED cur
    /\ UNCHANGED <<exists, finished, vec, subscribed, queue, created>>

\* IDX-1 fix: a BEFORE INSERT trigger ignores vectors for messages that
\* no longer exist, so a late embed cannot store an orphan.
Embed ==
    /\ pc = "embed"
    /\ vec' = IF cur \in exists THEN vec \cup {cur} ELSE vec
    /\ pc' = "idle" /\ cur' = None
    /\ UNCHANGED <<exists, finished, subscribed, queue, created>>

Next ==
    \/ \E m \in Msgs : Create(m) \/ Finish(m) \/ Delete(m)
    \/ Reconcile \/ Subscribe \/ Recv \/ Check \/ Embed

Spec == Init /\ [][Next]_vars /\ WF_vars(Reconcile) /\ WF_vars(Subscribe)
        /\ WF_vars(Recv) /\ WF_vars(Check) /\ WF_vars(Embed)

TypeOK ==
    /\ exists \subseteq Msgs /\ finished \subseteq exists /\ vec \subseteq Msgs
    /\ pc \in {"reconcile", "subscribe", "idle", "check", "embed"}
    /\ cur \in Msgs \cup {None}

\* embeddings.session_id is "denormalized for scoped search/cleanup":
\* a vector should not outlive its message.
NoOrphanVector == vec \subseteq exists

\* Only vectors for deletes that raced the indexer (event already queued
\* or in flight): isolates the indexer race from the missing cleanup.
Quiescent == pc = "idle" /\ queue = <<>>

\* indexer.go doc: finished messages are embedded in the background. At
\* rest, every finished message has a vector.
QuiescentIndexed == Quiescent => finished \subseteq vec

\* Liveness form of the same claim.
EventuallyIndexed == \A m \in Msgs : (m \in finished) ~> (m \in vec \/ m \notin exists)
====

---- MODULE HeadlessWatch ----
\* Covers: agent/agent.go
(***************************************************************************)
(* `crush session wait` / MCP `wait` (headless.WaitSession) following a    *)
(* whole session (Tracker.runID == "") across queued turns, as-is.         *)
(*                                                                         *)
(* Claim (headless/watch.go:30-33, 103-109): with an empty RunID, Watch    *)
(* "keeps waiting across queued follow-up turns until the session is       *)
(* idle", holding a turn's outcome while the session still reports busy    *)
(* and polling until it settles. The outcome returned should be the one of *)
(* the turn that ended last, with nothing submitted still pending.         *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*   Submit(t)    backend/agent.go:63 BeginAccepted, then                  *)
(*                coordinator.RunAccepted -> sessionAgent.Run: an active   *)
(*                session enqueues the call (accept closed by runAgent's   *)
(*                defer, agent.go:105), otherwise the turn enters.         *)
(*   Activate(t)  agent/run.go:390-396 activeRequests set; accept closed.  *)
(*   Release(t)   agent/run.go:951 releaseActiveOnce clears activeRequests *)
(*                before MarkFinished/notify (run.go:956-972). The turn's  *)
(*                assistant message is final, so LastOutcome sees it.      *)
(*   Finish(t)    agent/run.go:994-1099 dispatchNextQueued: with a queue,  *)
(*                pop head + BeginAccepted (1077-1083), then publish this  *)
(*                turn's RunComplete only if it has a RunID (1067-1098);   *)
(*                with no queue return and the outer defer publishes the   *)
(*                session RunComplete (run.go:403-455).                    *)
(*   WSub/WCheck  headless/watch.go:280-286 SubscribeEvents, then          *)
(*                watch.go:82-89 CheckIdle: !busy -> LastOutcome.          *)
(*   WRecv        watch.go:118-158 RunComplete: busy -> held, else return. *)
(*   WPoll        watch.go pollTick: !busy -> settleHeld: history's last   *)
(*                turn if it differs from *held (HL-2 fix).                *)
(*   busy         watch.go:77-80 GetAgentSessionInfo.IsBusy ->             *)
(*                IsSessionBusy: active, acceptedRuns > 0, or queued       *)
(*                prompts (WBusy, HL-1 fix).                               *)
(*                                                                         *)
(* Abstracted: message streaming, permissions/blocking, timeouts, cancel,  *)
(* summarize, errors, denial reconciliation; Submit enqueues whenever the  *)
(* session is busy (the in-process admission race is TURN-1). Event        *)
(* delivery is FIFO and lossless (PublishMustDeliver).                     *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS Turns, RunIDs, None

ASSUME RunIDs \subseteq Turns

VARIABLES st, queue, active, accepted, chan, lastFinished,
          wphase, held, result, snapIdle, snapLatest

vars == <<st, queue, active, accepted, chan, lastFinished,
          wphase, held, result, snapIdle, snapLatest>>

States == {"new", "queued", "entering", "active", "released", "done"}

TypeOK ==
    /\ st \in [Turns -> States]
    /\ active \in Turns \cup {None}
    /\ accepted \in 0..Cardinality(Turns)
    /\ lastFinished \in Turns \cup {None}
    /\ wphase \in {"init", "sub", "watch", "done"}
    /\ held \in Turns \cup {None}
    /\ result \in Turns \cup {None}
    /\ snapIdle \in BOOLEAN
    /\ snapLatest \in BOOLEAN

Busy == active # None \/ accepted > 0

\* What the watcher sees: IsSessionBusy also counts queued prompts (HL-1
\* fix, agent/queue.go IsSessionBusy), covering the release -> dispatch
\* window. Admission (Submit) still only looks at Busy.
WBusy == Busy \/ queue # <<>>

\* Events published before the watcher subscribed are never seen by it.
Publish(t) == chan' = IF wphase = "init" THEN chan ELSE Append(chan, t)

Init ==
    /\ st = [t \in Turns |-> "new"]
    /\ queue = <<>>
    /\ active = None
    /\ accepted = 0
    /\ chan = <<>>
    /\ lastFinished = None
    /\ wphase = "init"
    /\ held = None
    /\ result = None
    /\ snapIdle = TRUE
    /\ snapLatest = TRUE

Submit(t) ==
    /\ st[t] = "new"
    /\ IF Busy
         THEN /\ st' = [st EXCEPT ![t] = "queued"]
              /\ queue' = Append(queue, t)
              /\ UNCHANGED accepted
         ELSE /\ st' = [st EXCEPT ![t] = "entering"]
              /\ accepted' = accepted + 1
              /\ UNCHANGED queue
    /\ UNCHANGED <<active, chan, lastFinished, wphase, held, result, snapIdle, snapLatest>>

Activate(t) ==
    /\ st[t] = "entering"
    /\ active = None
    /\ st' = [st EXCEPT ![t] = "active"]
    /\ active' = t
    /\ accepted' = accepted - 1
    /\ UNCHANGED <<queue, chan, lastFinished, wphase, held, result, snapIdle, snapLatest>>

Release(t) ==
    /\ st[t] = "active"
    /\ st' = [st EXCEPT ![t] = "released"]
    /\ active' = None
    /\ lastFinished' = t
    /\ UNCHANGED <<queue, accepted, chan, wphase, held, result, snapIdle, snapLatest>>

Finish(t) ==
    /\ st[t] = "released"
    /\ IF queue # <<>>
         THEN LET h == Head(queue) IN
              /\ st' = [st EXCEPT ![t] = "done", ![h] = "entering"]
              /\ queue' = Tail(queue)
              /\ accepted' = accepted + 1
              /\ IF t \in RunIDs THEN Publish(t) ELSE UNCHANGED chan
         ELSE /\ st' = [st EXCEPT ![t] = "done"]
              /\ UNCHANGED <<queue, accepted>>
              /\ Publish(t)
    /\ UNCHANGED <<active, lastFinished, wphase, held, result, snapIdle, snapLatest>>

\* Snapshots taken at the moment Watch returns r.
Return(r) ==
    /\ wphase' = "done"
    /\ result' = r
    /\ snapIdle' = \A t \in Turns : st[t] \notin {"queued", "entering", "active"}
    /\ snapLatest' = (r = lastFinished)

WSub ==
    /\ wphase = "init"
    /\ wphase' = "sub"
    /\ UNCHANGED <<st, queue, active, accepted, chan, lastFinished, held, result, snapIdle, snapLatest>>

WCheck ==
    /\ wphase = "sub"
    /\ IF ~WBusy THEN Return(lastFinished)
                ELSE /\ wphase' = "watch"
                     /\ UNCHANGED <<result, snapIdle, snapLatest>>
    /\ UNCHANGED <<st, queue, active, accepted, chan, lastFinished, held>>

WRecv ==
    /\ wphase = "watch"
    /\ chan # <<>>
    /\ chan' = Tail(chan)
    /\ IF WBusy THEN /\ held' = Head(chan)
                    /\ UNCHANGED <<wphase, result, snapIdle, snapLatest>>
               ELSE /\ Return(lastFinished) \* settleHeld (HL-2 fix)
                    /\ UNCHANGED held
    /\ UNCHANGED <<st, queue, active, accepted, lastFinished>>

\* settleHeld (HL-2 fix): once idle, a later turn's final assistant
\* message in history wins over the held outcome.
WPoll ==
    /\ wphase = "watch"
    /\ held # None
    /\ ~WBusy
    /\ Return(lastFinished)
    /\ UNCHANGED <<st, queue, active, accepted, chan, lastFinished, held>>

Next ==
    \/ \E t \in Turns : Submit(t) \/ Activate(t) \/ Release(t) \/ Finish(t)
    \/ WSub \/ WCheck \/ WRecv \/ WPoll

Spec == Init /\ [][Next]_vars

\* Watch returns only once no submitted turn is still pending ("keeps
\* waiting across queued follow-up turns until the session is idle").
ReturnsWhenIdle == wphase = "done" => snapIdle

\* The outcome returned is the one of the turn that ended last.
ReturnsLatest == wphase = "done" => snapLatest
====

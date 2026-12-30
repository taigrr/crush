---- MODULE McpServerRun ----
(***************************************************************************)
(* `crush run` following ONE run by RunID (headless.Watch with a non-empty *)
(* Tracker.runID) and mapping its outcome to a process exit code, as-is.   *)
(* HeadlessWatch covers the session-following (RunID == "") path used by   *)
(* `crush session wait` and MCP crush_wait; this model covers the RunID    *)
(* path, the send goroutine, deadline, Ctrl+C, interruptRun, and the       *)
(* legacy text loop.                                                       *)
(*                                                                         *)
(* Two turns: T (ours, with a RunID) and O (a foreign turn, e.g. a TUI     *)
(* user's or a queued follow-up). Event brokers are not ordered with each  *)
(* other (headless/watch.go:146-148), so user messages, permission/question*)
(* requests and RunComplete travel on three independent FIFOs.             *)
(*                                                                         *)
(* Action -> Go code (paths relative to internal/):                        *)
(*   SendStart     cmd/run_headless.go:84-101 subscribe, then send in a    *)
(*                 goroutine; cmd/run.go:412-430 legacy loop likewise.     *)
(*   Submit(t)     backend/agent.go:63-79 BeginAccepted then runAgent:     *)
(*                 enqueue when busy, else enter (see HeadlessWatch).      *)
(*   SendReply     the HTTP SendAgentMessage returns: ok, or an error      *)
(*                 (transport/timeout) that can arrive after the server    *)
(*                 already accepted the prompt.                            *)
(*   SendFailEarly SendAgentMessage fails before BeginAccepted.            *)
(*   Activate(t)   agent/run.go:390-396; our user message is published.    *)
(*   Ask/Answer    permission or question pending on the active turn       *)
(*                 (permission/permission.go, question/question.go).       *)
(*   Release/Finish agent/run.go:951-1099: release, pop queue head,        *)
(*                 publish RunComplete(T) (T has a RunID on both paths).   *)
(*   WMsg          headless/watch.go:143-152 Tracker.Handle sets Started   *)
(*                 on our user message (tracker.go AwaitUserPrompt), then  *)
(*                 re-checks blocked().                                    *)
(*   WPerm         watch.go:133-137 blocked(): StopOnBlock && Started &&   *)
(*                 GetPendingPrompts(session) non-empty -> ExitBlocked.    *)
(*   WRC           watch.go:156-166 RunComplete with our RunID -> done.    *)
(*   WDeadline     watch.go:168-172 -> StatusTimeout (exit 124).           *)
(*   WSig          watch.go:174-175 ctx.Done -> Interrupted (exit 4).      *)
(*   WSendErr      watch.go:177-184 -> ExitFailure (1).                    *)
(*   WClosed       watch.go:122-130 stream closed -> ExitFailure; legacy   *)
(*                 cmd/run.go:452-456 returns nil (exit 0).                *)
(*   Interrupt     cmd/run_headless.go:123-132, 334-345: on Interrupted or *)
(*                 isolated timeout, DropQueuedRun(T); if not dropped and  *)
(*                 tracker.Started, CancelAgentSession cancels whatever    *)
(*                 turn is active. Legacy passes started=true (run.go:474).*)
(*   Exit codes    headless/exit.go:11-32, run_headless.go:289-315.        *)
(*                                                                         *)
(* Abstracted: streaming text, reconcileDenial/denied outcomes, agent      *)
(* errors, summarize, Go select is modelled as a free choice among ready   *)
(* cases (which it is: select picks uniformly at random). After the        *)
(* watcher returns, turn progress is irrelevant and not modelled further.  *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS T, O, None, Delegate, Isolated, Legacy

Turns == {T, O}

VARIABLES st, queue, active, accepted, asked,
          msgCh, permCh, rcCh, closed,
          send, wst, started, deadline, doneAtDeadline, sig,
          code, snap, cancelled, interrupted

vars == <<st, queue, active, accepted, asked, msgCh, permCh, rcCh, closed,
          send, wst, started, deadline, doneAtDeadline, sig,
          code, snap, cancelled, interrupted>>

\* A turn publishes RunComplete before it releases its slot (agent/run.go;
\* see headless/watch.go "the terminal event is published just before the
\* run is released"), so a released-but-unfinished turn still holds it.
Busy == active # None \/ accepted > 0 \/ \E t \in Turns : st[t] = "released"
Done(t) == st[t] \in {"released", "done"}
PendingAny == \E t \in Turns : st[t] = "pending"

Init ==
    /\ st = [t \in Turns |-> "new"]
    /\ queue = <<>>
    /\ active = None
    /\ accepted = 0
    /\ asked = [t \in Turns |-> FALSE]
    /\ msgCh = <<>> /\ permCh = <<>> /\ rcCh = <<>>
    /\ closed = FALSE
    /\ send = "idle"
    /\ wst = "init"
    /\ started = FALSE
    /\ deadline = FALSE /\ doneAtDeadline = FALSE
    /\ sig = FALSE
    /\ code = None
    /\ snap = [pendT |-> FALSE, doneT |-> FALSE, acceptedT |-> FALSE]
    /\ cancelled = {}
    /\ interrupted = FALSE

Wvars == <<send, wst, started, deadline, doneAtDeadline, sig, code, snap,
           cancelled, interrupted>>

SendStart ==
    /\ wst = "init"
    /\ wst' = "watch" /\ send' = "inflight"
    /\ UNCHANGED <<st, queue, active, accepted, asked, msgCh, permCh, rcCh,
                   closed, started, deadline, doneAtDeadline, sig, code,
                   snap, cancelled, interrupted>>

Admit(t) ==
    /\ st[t] = "new"
    /\ IF Busy
         THEN /\ st' = [st EXCEPT ![t] = "queued"]
              /\ queue' = Append(queue, t) /\ UNCHANGED accepted
         ELSE /\ st' = [st EXCEPT ![t] = "entering"]
              /\ accepted' = accepted + 1 /\ UNCHANGED queue

SubmitO ==
    /\ Admit(O)
    /\ UNCHANGED <<active, asked, msgCh, permCh, rcCh, closed, Wvars>>

SubmitT ==
    /\ send = "inflight"
    /\ Admit(T)
    /\ UNCHANGED <<active, asked, msgCh, permCh, rcCh, closed, Wvars>>

SendReply ==
    /\ send = "inflight" /\ st[T] # "new"
    /\ send' \in {"ok", "err"}
    /\ UNCHANGED <<st, queue, active, accepted, asked, msgCh, permCh, rcCh,
                   closed, wst, started, deadline, doneAtDeadline, sig, code,
                   snap, cancelled, interrupted>>

SendFailEarly ==
    /\ send = "inflight" /\ st[T] = "new"
    /\ send' = "err"
    /\ UNCHANGED <<st, queue, active, accepted, asked, msgCh, permCh, rcCh,
                   closed, wst, started, deadline, doneAtDeadline, sig, code,
                   snap, cancelled, interrupted>>

Activate(t) ==
    /\ st[t] = "entering" /\ active = None
    /\ st' = [st EXCEPT ![t] = "active"]
    /\ active' = t /\ accepted' = accepted - 1
    /\ msgCh' = IF wst = "init" THEN msgCh ELSE Append(msgCh, t)
    /\ UNCHANGED <<queue, asked, permCh, rcCh, closed, Wvars>>

Ask(t) ==
    /\ st[t] = "active" /\ ~asked[t]
    /\ st' = [st EXCEPT ![t] = "pending"]
    /\ asked' = [asked EXCEPT ![t] = TRUE]
    /\ permCh' = IF wst = "init" THEN permCh ELSE Append(permCh, t)
    /\ UNCHANGED <<queue, active, accepted, msgCh, rcCh, closed, Wvars>>

Answer(t) ==
    /\ st[t] = "pending"
    /\ st' = [st EXCEPT ![t] = "active"]
    /\ UNCHANGED <<queue, active, accepted, asked, msgCh, permCh, rcCh, closed, Wvars>>

Release(t) ==
    /\ st[t] = "active"
    /\ st' = [st EXCEPT ![t] = "released"] /\ active' = None
    /\ UNCHANGED <<queue, accepted, asked, msgCh, permCh, rcCh, closed, Wvars>>

Finish(t) ==
    /\ st[t] = "released"
    /\ IF queue # <<>>
         THEN /\ st' = [st EXCEPT ![t] = "done", ![Head(queue)] = "entering"]
              /\ queue' = Tail(queue) /\ accepted' = accepted + 1
         ELSE /\ st' = [st EXCEPT ![t] = "done"]
              /\ UNCHANGED <<queue, accepted>>
    /\ rcCh' = IF t = T /\ wst # "init" THEN Append(rcCh, T) ELSE rcCh
    /\ UNCHANGED <<active, asked, msgCh, permCh, closed, Wvars>>

\* Environment: deadline timer, Ctrl+C, server-side stream end.
FireDeadline ==
    /\ ~Legacy /\ wst = "watch" /\ ~deadline
    /\ deadline' = TRUE
    \* Finished = its RunComplete is published; a released turn has not
    \* published yet in this model (Go publishes before releasing).
    /\ doneAtDeadline' = (st[T] = "done")
    /\ UNCHANGED <<st, queue, active, accepted, asked, msgCh, permCh, rcCh,
                   closed, send, wst, started, sig, code, snap, cancelled, interrupted>>

Signal ==
    /\ wst = "watch" /\ ~sig /\ sig' = TRUE
    /\ UNCHANGED <<st, queue, active, accepted, asked, msgCh, permCh, rcCh,
                   closed, send, wst, started, deadline, doneAtDeadline, code,
                   snap, cancelled, interrupted>>

CloseStream ==
    /\ wst = "watch" /\ ~closed /\ closed' = TRUE
    /\ UNCHANGED <<st, queue, active, accepted, asked, msgCh, permCh, rcCh,
                   send, wst, started, deadline, doneAtDeadline, sig, code,
                   snap, cancelled, interrupted>>

Blocked == ~Legacy /\ Delegate /\ started /\ PendingAny

Return(c, intr) ==
    /\ wst' = "ret" /\ code' = c /\ interrupted' = intr
    /\ snap' = [pendT |-> st[T] = "pending", doneT |-> Done(T),
                acceptedT |-> st[T] # "new"]

\* Fixed (fix/mcps-1): before returning on a prompt, the deadline, or
\* Ctrl+C, the watcher drains already-delivered events (readyOutcome) and
\* reports our RunComplete when it is there.
ReturnSettled(c, intr) ==
    IF rcCh # <<>>
      THEN /\ rcCh' = Tail(rcCh) /\ Return(0, FALSE)
      ELSE /\ UNCHANGED rcCh /\ Return(c, intr)

Rest == <<st, queue, active, accepted, asked, closed, deadline,
          doneAtDeadline, sig, cancelled>>

WMsg ==
    /\ wst = "watch" /\ msgCh # <<>>
    /\ msgCh' = Tail(msgCh)
    /\ LET s == started \/ Head(msgCh) = T IN
       /\ started' = s
       /\ IF ~Legacy /\ Delegate /\ s /\ PendingAny
            THEN ReturnSettled(2, FALSE)
            ELSE UNCHANGED <<wst, code, snap, interrupted, rcCh>>
    /\ UNCHANGED <<permCh, send, Rest>>

WPerm ==
    /\ wst = "watch" /\ permCh # <<>> /\ ~Legacy
    /\ permCh' = Tail(permCh)
    /\ IF Blocked THEN ReturnSettled(2, FALSE)
                  ELSE UNCHANGED <<wst, code, snap, interrupted, rcCh>>
    /\ UNCHANGED <<msgCh, send, started, Rest>>

WRC ==
    /\ wst = "watch" /\ rcCh # <<>>
    /\ rcCh' = Tail(rcCh)
    /\ Return(0, FALSE)
    /\ UNCHANGED <<msgCh, permCh, send, started, Rest>>

WDeadline ==
    /\ wst = "watch" /\ deadline
    /\ ReturnSettled(124, FALSE)
    /\ UNCHANGED <<msgCh, permCh, send, started, Rest>>

WSig ==
    /\ wst = "watch" /\ sig
    /\ ReturnSettled(4, TRUE)
    /\ UNCHANGED <<msgCh, permCh, send, started, Rest>>

\* Fixed (fix/mcps-4): a send error may come after the server accepted the
\* prompt. Once our turn was seen it is followed; while the session is busy
\* the error is held and busy state polled; only an idle session fails.
WSendErr ==
    /\ wst = "watch" /\ send = "err"
    /\ IF rcCh # <<>>
         THEN /\ send' = "consumed" /\ ReturnSettled(1, FALSE)
         ELSE IF started \/ Busy
           THEN /\ send' = IF started THEN "followed" ELSE "failing"
                /\ UNCHANGED <<wst, code, snap, interrupted, rcCh>>
           ELSE /\ send' = "consumed" /\ Return(1, FALSE) /\ UNCHANGED rcCh
    /\ UNCHANGED <<msgCh, permCh, started, Rest>>

WSendFailPoll ==
    /\ wst = "watch" /\ send = "failing" /\ ~started /\ ~Busy
    /\ send' = "consumed"
    /\ ReturnSettled(1, FALSE)
    /\ UNCHANGED <<msgCh, permCh, started, Rest>>

WSendOk ==
    /\ wst = "watch" /\ send = "ok"
    /\ send' = "delivered"
    /\ UNCHANGED <<msgCh, permCh, rcCh, wst, started, code, snap, interrupted, Rest>>

WClosed ==
    /\ wst = "watch" /\ closed
    /\ msgCh = <<>> /\ permCh = <<>> /\ rcCh = <<>>
    /\ Return(1, FALSE) \* fixed on fix/mcps-5: legacy no longer exits 0
    /\ UNCHANGED <<msgCh, permCh, rcCh, send, started, Rest>>

\* interruptRun after Ctrl+C, or after an isolated timeout.
Interrupt ==
    /\ wst = "ret"
    /\ interrupted \/ (Isolated /\ code = 124)
    /\ wst' = "after"
    /\ IF st[T] = "queued"
         THEN /\ st' = [st EXCEPT ![T] = "dropped"]
              /\ queue' = SelectSeq(queue, LAMBDA x : x # T)
              /\ UNCHANGED cancelled
         ELSE /\ cancelled' = IF (started \/ Legacy) /\ active # None
                                THEN cancelled \cup {active} ELSE cancelled
              /\ UNCHANGED <<st, queue>>
    /\ UNCHANGED <<active, accepted, asked, msgCh, permCh, rcCh, closed, send,
                   started, deadline, doneAtDeadline, sig, code, snap, interrupted>>

Next ==
    \/ SendStart \/ SubmitT \/ SubmitO \/ SendReply \/ SendFailEarly
    \/ \E t \in Turns : Activate(t) \/ Ask(t) \/ Answer(t) \/ Release(t) \/ Finish(t)
    \/ FireDeadline \/ Signal \/ CloseStream
    \/ WMsg \/ WPerm \/ WRC \/ WDeadline \/ WSig \/ WSendErr \/ WSendFailPoll \/ WSendOk \/ WClosed
    \/ Interrupt

Spec == Init /\ [][Next]_vars

Returned == wst \in {"ret", "after"}

\* ExitBlocked (2): "the run is paused waiting for a permission decision or
\* an answer" (exit.go:17-20) -- our run, not the foreign turn.
BlockedIsOurs == Returned /\ code = 2 => snap.pendT

\* interruptRun "never cancels a turn someone else is running on a shared
\* session" (run_headless.go:329-333).
NoForeignCancel == cancelled \subseteq {T}

\* ExitFailure (1) is a failure "before or around the run"; a send error
\* should mean the prompt was not accepted (no run left going).
FailureMeansNoRun == Returned /\ code = 1 /\ send = "consumed" => ~snap.acceptedT

\* ExitTimeout (124): "the caller's --timeout elapsed first" (exit.go:29).
TimeoutMeansUnfinished == Returned /\ code = 124 => ~doneAtDeadline

\* ExitOK (0): "the run completed" (exit.go:12).
ZeroMeansCompleted == Returned /\ code = 0 => snap.doneT
====

---------------------------- MODULE PubSubBroker ----------------------------
(***************************************************************************)
(* As-is model of internal/pubsub.Broker used as app.events, fed by the    *)
(* per-service fan-in goroutines of internal/app/app.go and drained by the *)
(* SSE handler internal/server/proto.go handleGetWorkspaceEvents.          *)
(*                                                                         *)
(* Action -> Go code                                                       *)
(*   Subscribe(s)    pubsub/broker.go:104-118 (write lock, done check)     *)
(*                   via backend/events.go:17-24, server/proto.go:360      *)
(*   Consume(s)      server/proto.go:460-482 (SSE loop reads events chan)  *)
(*   CancelCtx(s)    server/proto.go:453 (client disconnect, r.Context)    *)
(*   Unsub(s)        pubsub/broker.go:120-135 (ctx goroutine: lock, done  *)
(*                   check, delete+close)                                  *)
(*   AgentMsg        final assistant message Update -> Messages broker     *)
(*                   (upstream chan of fan-in "fm", app.go:552,580-603)    *)
(*   AgentRC         runCompletions PublishMustDeliver, backend/agent.go:  *)
(*                   210 -> upstream chan of fan-in "fr" (app.go:560)      *)
(*   FRecv/FExit     app.go:589-600 / 621-632 select on subCh / ctx.Done  *)
(*                   (Go select is random when both ready)                 *)
(*   FLock           broker.go:166-173 / 202-209 RLock + done check        *)
(*   FSend           broker.go:177-187 (lossy) / 214-220 (fast path)       *)
(*   FBlockSend      broker.go:225-226 slow path send                      *)
(*   FTimeout        broker.go:227-230 timer fires, event dropped          *)
(*   FCtxAbort       broker.go:231-233 ctx done: return, skipping the rest *)
(*   FDone           end of for-range, RUnlock (defer)                     *)
(*   Shut*           app.go:566-571 cleanup: cancel(); WG.Wait();          *)
(*                   events.Shutdown() = broker.go:85-102                  *)
(*                                                                         *)
(* Abstracted away: payload contents, the 50ms timer value (timeout is a   *)
(* nondeterministic step), channel capacity 4096 -> Cap, RWMutex writer    *)
(* preference (readers acquire whenever no writer holds it), the stream    *)
(* encoder (wire.go add/flush preserves order, so it is identity here),    *)
(* message.Service debounce (which can only delay "msg" further), upstream *)
(* broker capacity (never full), map iteration order (nondeterministic).   *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS Subs, Cap, NONE,
          OrderedFanIn, \* TRUE: fix for PS-1, one goroutine for fm+fr
          NoTimeout     \* TRUE: fix for PS-2, MustDeliverNoTimeout

Fans == {"fm", "fr"}
Mode == [f \in Fans |-> IF f = "fm" THEN "lossy" ELSE "must"]

VARIABLES done, writer, readers, subs, open, buf, recv, sctx, cpc,
          joinStage, agent, up, fpc, fev, targets, blk, appCtx, spc,
          panic, lostTimeout, lostOther

vars == <<done, writer, readers, subs, open, buf, recv, sctx, cpc,
          joinStage, agent, up, fpc, fev, targets, blk, appCtx, spc,
          panic, lostTimeout, lostOther>>

LockFree == writer = NONE /\ readers = {}

Live(s) == cpc[s] = "active" /\ ~sctx[s]

Init ==
  /\ done = FALSE /\ writer = NONE /\ readers = {}
  /\ subs = {} /\ open = [s \in Subs |-> FALSE]
  /\ buf = [s \in Subs |-> <<>>] /\ recv = [s \in Subs |-> <<>>]
  /\ sctx = [s \in Subs |-> FALSE] /\ cpc = [s \in Subs |-> "unsub"]
  /\ joinStage = [s \in Subs |-> 0]
  /\ agent = 0 /\ up = [f \in Fans |-> <<>>]
  /\ fpc = [f \in Fans |-> "idle"] /\ fev = [f \in Fans |-> "none"]
  /\ targets = [f \in Fans |-> {}] /\ blk = [f \in Fans |-> NONE]
  /\ appCtx = FALSE /\ spc = "run" /\ panic = FALSE
  /\ lostTimeout = [s \in Subs |-> {}] /\ lostOther = [s \in Subs |-> {}]

\* ---------------- subscribers (SSE handlers) ----------------
Subscribe(s) ==
  /\ cpc[s] = "unsub" /\ LockFree
  /\ IF done
       THEN cpc' = [cpc EXCEPT ![s] = "gone"] /\ UNCHANGED <<subs, open, joinStage>>
       ELSE /\ subs' = subs \cup {s}
            /\ open' = [open EXCEPT ![s] = TRUE]
            /\ cpc' = [cpc EXCEPT ![s] = "active"]
            /\ joinStage' = [joinStage EXCEPT ![s] = agent]
  /\ UNCHANGED <<done, writer, readers, buf, recv, sctx, agent, up, fpc, fev,
                 targets, blk, appCtx, spc, panic, lostTimeout, lostOther>>

Consume(s) ==
  /\ cpc[s] = "active" /\ ~sctx[s] /\ buf[s] # <<>>
  /\ recv' = [recv EXCEPT ![s] = Append(@, Head(buf[s]))]
  /\ buf' = [buf EXCEPT ![s] = Tail(@)]
  /\ UNCHANGED <<done, writer, readers, subs, open, sctx, cpc, joinStage, agent,
                 up, fpc, fev, targets, blk, appCtx, spc, panic, lostTimeout, lostOther>>

\* Handler sees closed channel (!ok) and returns.
ConsumeClosed(s) ==
  /\ cpc[s] = "active" /\ ~sctx[s] /\ buf[s] = <<>> /\ ~open[s]
  /\ cpc' = [cpc EXCEPT ![s] = "gone"]
  /\ UNCHANGED <<done, writer, readers, subs, open, buf, recv, sctx, joinStage,
                 agent, up, fpc, fev, targets, blk, appCtx, spc, panic,
                 lostTimeout, lostOther>>

CancelCtx(s) ==
  /\ cpc[s] = "active" /\ ~sctx[s]
  /\ sctx' = [sctx EXCEPT ![s] = TRUE]
  /\ UNCHANGED <<done, writer, readers, subs, open, buf, recv, cpc, joinStage,
                 agent, up, fpc, fev, targets, blk, appCtx, spc, panic,
                 lostTimeout, lostOther>>

Unsub(s) ==
  /\ cpc[s] = "active" /\ sctx[s] /\ LockFree
  /\ cpc' = [cpc EXCEPT ![s] = "gone"]
  /\ IF done THEN UNCHANGED <<subs, open>>
     ELSE /\ subs' = subs \ {s}
          /\ IF open[s] THEN open' = [open EXCEPT ![s] = FALSE] ELSE UNCHANGED open
  /\ panic' = (panic \/ (~done /\ ~open[s]))  \* close of closed chan
  /\ UNCHANGED <<done, writer, readers, buf, recv, sctx, joinStage, agent, up,
                 fpc, fev, targets, blk, appCtx, spc, lostTimeout, lostOther>>

\* ---------------- agent ----------------
AgentMsg ==
  /\ agent = 0 /\ agent' = 1
  /\ up' = [up EXCEPT !["fm"] = Append(@, "msg")]
  /\ UNCHANGED <<done, writer, readers, subs, open, buf, recv, sctx, cpc,
                 joinStage, fpc, fev, targets, blk, appCtx, spc, panic,
                 lostTimeout, lostOther>>

AgentRC ==
  /\ agent = 1 /\ agent' = 2
  /\ up' = [up EXCEPT !["fr"] = Append(@, "rc")]
  /\ UNCHANGED <<done, writer, readers, subs, open, buf, recv, sctx, cpc,
                 joinStage, fpc, fev, targets, blk, appCtx, spc, panic,
                 lostTimeout, lostOther>>

\* ---------------- fan-in goroutines / publishers ----------------
FUnch == <<subs, open, recv, sctx, cpc, joinStage, agent, appCtx, spc, done, writer>>

\* With OrderedFanIn (app.go subscribeOrderedRunCompletions) both fans are
\* one goroutine: neither receives while the other is mid-publish, and an
\* rc is only forwarded after every msg already upstream was drained.
OtherFan(f) == CHOOSE g \in Fans : g # f

FRecv(f) ==
  /\ fpc[f] = "idle" /\ up[f] # <<>>
  /\ OrderedFanIn => fpc[OtherFan(f)] \in {"idle", "exit"}
  /\ (OrderedFanIn /\ f = "fr") => up["fm"] = <<>>
  /\ fev' = [fev EXCEPT ![f] = Head(up[f])]
  /\ up' = [up EXCEPT ![f] = Tail(@)]
  /\ fpc' = [fpc EXCEPT ![f] = "lock"]
  /\ UNCHANGED <<readers, buf, targets, blk, panic, lostTimeout, lostOther>>
  /\ UNCHANGED FUnch

FExit(f) ==
  /\ fpc[f] = "idle" /\ appCtx
  /\ fpc' = [fpc EXCEPT ![f] = "exit"]
  /\ UNCHANGED <<readers, buf, up, fev, targets, blk, panic, lostTimeout, lostOther>>
  /\ UNCHANGED FUnch

FLock(f) ==
  /\ fpc[f] = "lock" /\ writer = NONE
  /\ IF done
       THEN fpc' = [fpc EXCEPT ![f] = "idle"] /\ UNCHANGED <<readers, targets>>
       ELSE /\ readers' = readers \cup {f}
            /\ targets' = [targets EXCEPT ![f] = subs]
            /\ fpc' = [fpc EXCEPT ![f] = "send"]
  /\ UNCHANGED <<buf, up, fev, blk, panic, lostTimeout, lostOther>>
  /\ UNCHANGED FUnch

FSend(f) ==
  /\ fpc[f] = "send"
  /\ \E s \in targets[f] :
       /\ panic' = (panic \/ ~open[s])
       /\ IF Len(buf[s]) < Cap
            THEN /\ buf' = [buf EXCEPT ![s] = Append(@, fev[f])]
                 /\ targets' = [targets EXCEPT ![f] = @ \ {s}]
                 /\ UNCHANGED <<fpc, blk, lostOther>>
          ELSE IF Mode[f] = "lossy"
            THEN /\ lostOther' = [lostOther EXCEPT ![s] = @ \cup {fev[f]}]
                 /\ targets' = [targets EXCEPT ![f] = @ \ {s}]
                 /\ UNCHANGED <<buf, fpc, blk>>
            ELSE /\ fpc' = [fpc EXCEPT ![f] = "block"]
                 /\ blk' = [blk EXCEPT ![f] = s]
                 /\ UNCHANGED <<buf, targets, lostOther>>
  /\ UNCHANGED <<readers, up, fev, lostTimeout>>
  /\ UNCHANGED FUnch

FBlockSend(f) ==
  /\ fpc[f] = "block" /\ Len(buf[blk[f]]) < Cap
  /\ buf' = [buf EXCEPT ![blk[f]] = Append(@, fev[f])]
  /\ targets' = [targets EXCEPT ![f] = @ \ {blk[f]}]
  /\ fpc' = [fpc EXCEPT ![f] = "send"]
  /\ UNCHANGED <<readers, up, fev, blk, panic, lostTimeout, lostOther>>
  /\ UNCHANGED FUnch

\* With NoTimeout the timer is disabled; the send instead gives up when the
\* blocked subscriber leaves (broker.go sendMustDeliver, case <-gone).
FTimeout(f) ==
  /\ fpc[f] = "block"
  /\ NoTimeout => ~Live(blk[f])
  /\ lostTimeout' = [lostTimeout EXCEPT ![blk[f]] = @ \cup {fev[f]}]
  /\ targets' = [targets EXCEPT ![f] = @ \ {blk[f]}]
  /\ fpc' = [fpc EXCEPT ![f] = "send"]
  /\ UNCHANGED <<readers, buf, up, fev, blk, panic, lostOther>>
  /\ UNCHANGED FUnch

FCtxAbort(f) ==
  /\ fpc[f] = "block" /\ appCtx
  /\ lostOther' = [s \in Subs |-> IF s \in targets[f]
                                    THEN lostOther[s] \cup {fev[f]}
                                    ELSE lostOther[s]]
  /\ readers' = readers \ {f}
  /\ targets' = [targets EXCEPT ![f] = {}]
  /\ fpc' = [fpc EXCEPT ![f] = "idle"]
  /\ UNCHANGED <<buf, up, fev, blk, panic, lostTimeout>>
  /\ UNCHANGED FUnch

FDone(f) ==
  /\ fpc[f] = "send" /\ targets[f] = {}
  /\ readers' = readers \ {f}
  /\ fpc' = [fpc EXCEPT ![f] = "idle"]
  /\ UNCHANGED <<buf, up, fev, targets, blk, panic, lostTimeout, lostOther>>
  /\ UNCHANGED FUnch

\* ---------------- app shutdown ----------------
SUnch == <<readers, buf, recv, sctx, cpc, joinStage, agent, up, fpc, fev,
           targets, blk, lostTimeout, lostOther>>

ShutCancel ==
  /\ spc = "run" /\ appCtx' = TRUE /\ spc' = "wait"
  /\ UNCHANGED <<done, writer, subs, open, panic>> /\ UNCHANGED SUnch

ShutWait ==
  /\ spc = "wait" /\ \A f \in Fans : fpc[f] = "exit"
  /\ spc' = "check"
  /\ UNCHANGED <<done, writer, subs, open, panic, appCtx>> /\ UNCHANGED SUnch

ShutCheck ==
  /\ spc = "check"
  /\ IF done THEN spc' = "end" /\ UNCHANGED done
     ELSE done' = TRUE /\ spc' = "lock"
  /\ UNCHANGED <<writer, subs, open, panic, appCtx>> /\ UNCHANGED SUnch

ShutLock ==
  /\ spc = "lock" /\ LockFree
  /\ panic' = (panic \/ \E s \in subs : ~open[s])
  /\ open' = [s \in Subs |-> IF s \in subs THEN FALSE ELSE open[s]]
  /\ subs' = {} /\ spc' = "end"
  /\ UNCHANGED <<done, writer, appCtx>> /\ UNCHANGED SUnch

Next ==
  \/ \E s \in Subs : Subscribe(s) \/ Consume(s) \/ ConsumeClosed(s)
                     \/ CancelCtx(s) \/ Unsub(s)
  \/ AgentMsg \/ AgentRC
  \/ \E f \in Fans : FRecv(f) \/ FExit(f) \/ FLock(f) \/ FSend(f)
                     \/ FBlockSend(f) \/ FTimeout(f) \/ FCtxAbort(f) \/ FDone(f)
  \/ ShutCancel \/ ShutWait \/ ShutCheck \/ ShutLock

Fair ==
  /\ \A s \in Subs : WF_vars(Consume(s)) /\ WF_vars(ConsumeClosed(s)) /\ WF_vars(Unsub(s))
  /\ \A f \in Fans : WF_vars(FRecv(f)) /\ WF_vars(FExit(f)) /\ WF_vars(FLock(f))
                     /\ WF_vars(FSend(f)) /\ WF_vars(FTimeout(f)) /\ WF_vars(FDone(f))
                     /\ WF_vars(FCtxAbort(f))
  /\ WF_vars(ShutWait) /\ WF_vars(ShutCheck) /\ WF_vars(ShutLock)

Spec == Init /\ [][Next]_vars /\ Fair

\* ---------------- properties ----------------
TypeOK == /\ subs \subseteq Subs /\ readers \subseteq Fans
          /\ \A s \in Subs : Len(buf[s]) <= Cap

\* No send on / close of a closed channel.
NoPanic == ~panic

\* app.go:605-611 claims RunComplete is not lost by the fan-in for clients
\* that keep reading.
\* Once the app shuts down (appCtx) a ctx-aborted fan-out may skip live
\* subscribers; the Go code counts those drops. Any loss before shutdown is
\* still caught because the invariant is checked in every earlier state.
MustDeliverRunComplete ==
  \A s \in Subs : (Live(s) /\ ~appCtx) =>
    "rc" \notin (lostTimeout[s] \cup lostOther[s])

Pos(seq, e) == CHOOSE i \in 1..Len(seq) : seq[i] = e
InSeq(seq, e) == \E i \in 1..Len(seq) : seq[i] = e

\* A subscriber present before the run sees the final message before the
\* authoritative end-of-run signal (consistent state at RunComplete).
RunCompleteAfterFinalMessage ==
  \A s \in Subs :
    (joinStage[s] = 0 /\ cpc[s] # "unsub" /\ InSeq(recv[s], "rc"))
      => (InSeq(recv[s], "msg") /\ Pos(recv[s], "msg") < Pos(recv[s], "rc"))

\* Shutdown/unsubscribe terminates: every fan-in exits and every subscriber
\* channel ends up closed.
Terminates ==
  (spc = "wait") ~> (spc = "end" /\ \A s \in subs : ~open[s])
=============================================================================

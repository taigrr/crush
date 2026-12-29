---- MODULE AgentToolsBackground ----
(***************************************************************************)
(* As-is model of per-tool-call cancel and /btw background requests in    *)
(* one session's active turn, plus the bounded LSP diagnostics wait.      *)
(*                                                                         *)
(* Action -> Go code (paths relative to internal/):                        *)
(*  ToolStart(c)    agent/tool_cancel.go:247-254 userCancelableTool.Run:   *)
(*                  fresh ctx + bg chan, register :94-117 (closes bg at   *)
(*                  once when bgPending), track :49-71                     *)
(*                  agent/tools/background_request_ctx.go:17-26 carries bg *)
(*  ToolFinish(c)   tool_cancel.go:256-269 (+ unregister :118-126); a tool *)
(*                  whose bg is closed backgrounds itself after            *)
(*                  BackgroundOnRequestAfter (agent/tools/bash.go:371-394) *)
(*  EnqueueBtw(a)   agent/queue.go:105-123 enqueueCall: append + request-  *)
(*                  Background, atomic under the dispatch mutex            *)
(*                  (enqueueIfActive :134-143, run.go:186-218)             *)
(*  PromoteQueue(a) agent/queue.go:406-436 PromoteNextQueuedToBTW: queue   *)
(*                  rewritten to /btw under mu, mu released at :436        *)
(*  PromoteSignal(a) queue.go:439 requestBackground, outside mu            *)
(*  Drain           queue.go:175-198 drainQueueForStep: fold asides whose  *)
(*                  policy matches the turn; clearBackgroundRequest :196   *)
(*                  only when something was folded; runs between steps,   *)
(*                  so no tool call of the turn is executing              *)
(*  RequestBg       tool_cancel.go:151-168 (set bgPending, close all bgs)  *)
(*  CancelSnap/CancelApply  tool_cancel.go:131-144 (snapshot under mu,     *)
(*                  cancel(errToolCanceledByUser) after unlock), entered  *)
(*                  via CancelToolCalls :219-221                           *)
(*  Diag*           lsp/client.go:721-756 WaitForDiagnostics, waited on by *)
(*                  agent/tools/diagnostics.go:72-136 (wg.Wait over        *)
(*                  clients); one client modelled.                         *)
(*                                                                         *)
(* Abstracted: tool output, the 10 s threshold (a signaled call may        *)
(* background at any later point), track()/runningTools (status only),     *)
(* turn end (clearActiveRequest queue.go:621-626 clears bgPending; the     *)
(* model stays inside one active turn), RunID lifecycle, cancel marks.     *)
(* Each call id runs once (nextID is fresh per Run).                       *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS Calls, EnqAsides, PromAsides, Mismatch

Asides == EnqAsides \cup PromAsides

VARIABLES
  tstate,    \* call -> "idle" | "run" | "done"
  bgWait,    \* calls whose bg chan is in calls.backgrounds (open)
  bgClosed,  \* calls whose bg chan was closed
  bgPending, \* r.bgPending[session]
  queued,    \* unfolded /btw asides in the queue
  folded,    \* asides folded into the turn
  ppc,       \* aside -> "idle" | "promoted" | "done"
  stray,     \* history: a call was signaled while no foldable aside waits
  snap,      \* cancel snapshot (or {} when idle)
  cpc,       \* cancel: "idle" | "snapped" | "done"
  canceled,  \* calls whose ctx got errToolCanceledByUser
  dpc,       \* diagnostics waiter: "wait" | "settle" | "ret"
  ver        \* diagnostics version changed

vars == <<tstate, bgWait, bgClosed, bgPending, queued, folded, ppc, stray,
          snap, cpc, canceled, dpc, ver>>

Foldable == queued \ Mismatch

Init ==
  /\ tstate = [c \in Calls |-> "idle"]
  /\ bgWait = {} /\ bgClosed = {} /\ bgPending = FALSE
  /\ queued = {} /\ folded = {}
  /\ ppc = [a \in Asides |-> "idle"]
  /\ stray = FALSE
  /\ snap = {} /\ cpc = "idle" /\ canceled = {}
  /\ dpc = "wait" /\ ver = FALSE

DiagVars == <<dpc, ver>>
CancelVars == <<snap, cpc, canceled>>

\* requestBackground body; "signals" records stray deliveries.
DoRequest(q) ==
  /\ bgPending' = TRUE
  /\ bgClosed' = bgClosed \cup bgWait
  /\ bgWait' = {}
  /\ stray' = (stray \/ (bgWait # {} /\ (q \ Mismatch) = {}))

ToolStart(c) ==
  /\ tstate[c] = "idle"
  /\ tstate' = [tstate EXCEPT ![c] = "run"]
  /\ IF bgPending
       THEN /\ bgClosed' = bgClosed \cup {c} /\ UNCHANGED bgWait
            /\ stray' = (stray \/ Foldable = {})
       ELSE /\ bgWait' = bgWait \cup {c} /\ UNCHANGED <<bgClosed, stray>>
  /\ UNCHANGED <<bgPending, queued, folded, ppc>>
  /\ UNCHANGED CancelVars /\ UNCHANGED DiagVars

ToolFinish(c) ==
  /\ tstate[c] = "run"
  /\ tstate' = [tstate EXCEPT ![c] = "done"]
  /\ bgWait' = bgWait \ {c}
  /\ UNCHANGED <<bgClosed, bgPending, queued, folded, ppc, stray>>
  /\ UNCHANGED CancelVars /\ UNCHANGED DiagVars

EnqueueBtw(a) ==
  /\ a \in EnqAsides /\ ppc[a] = "idle"
  /\ ppc' = [ppc EXCEPT ![a] = "done"]
  /\ queued' = queued \cup {a}
  /\ DoRequest(queued')
  /\ UNCHANGED <<tstate, folded>>
  /\ UNCHANGED CancelVars /\ UNCHANGED DiagVars

PromoteQueue(a) ==
  /\ a \in PromAsides /\ ppc[a] = "idle"
  /\ ppc' = [ppc EXCEPT ![a] = "promoted"]
  /\ queued' = queued \cup {a}
  /\ UNCHANGED <<tstate, bgWait, bgClosed, bgPending, folded, stray>>
  /\ UNCHANGED CancelVars /\ UNCHANGED DiagVars

PromoteSignal(a) ==
  /\ ppc[a] = "promoted"
  /\ ppc' = [ppc EXCEPT ![a] = "done"]
  /\ DoRequest(queued)
  /\ UNCHANGED <<tstate, queued, folded>>
  /\ UNCHANGED CancelVars /\ UNCHANGED DiagVars

Drain ==
  /\ \A c \in Calls : tstate[c] # "run"
  /\ Foldable # {}
  /\ folded' = folded \cup Foldable
  /\ queued' = queued \cap Mismatch
  /\ bgPending' = FALSE
  /\ UNCHANGED <<tstate, bgWait, bgClosed, ppc, stray>>
  /\ UNCHANGED CancelVars /\ UNCHANGED DiagVars

CancelSnap ==
  /\ cpc = "idle"
  /\ snap' = {c \in Calls : tstate[c] = "run"}
  /\ cpc' = "snapped"
  /\ UNCHANGED canceled
  /\ UNCHANGED <<tstate, bgWait, bgClosed, bgPending, queued, folded, ppc, stray>>
  /\ UNCHANGED DiagVars

CancelApply ==
  /\ cpc = "snapped"
  /\ canceled' = canceled \cup {c \in snap : tstate[c] = "run"}
  /\ cpc' = "done"
  /\ UNCHANGED snap
  /\ UNCHANGED <<tstate, bgWait, bgClosed, bgPending, queued, folded, ppc, stray>>
  /\ UNCHANGED DiagVars

\* lsp/client.go:740-755 and waitForDiagnosticsToSettle(deadline.C).
DiagChange == dpc \in {"wait", "settle"} /\ ver' = TRUE /\ UNCHANGED dpc
DiagTick   == dpc = "wait" /\ ver /\ dpc' = "settle" /\ UNCHANGED ver
DiagTimer  == dpc \in {"wait", "settle"} /\ dpc' = "ret" /\ UNCHANGED ver

Others == <<tstate, bgWait, bgClosed, bgPending, queued, folded, ppc, stray,
            snap, cpc, canceled>>

Next ==
  \/ \E c \in Calls : ToolStart(c) \/ ToolFinish(c)
  \/ \E a \in Asides : EnqueueBtw(a) \/ PromoteQueue(a) \/ PromoteSignal(a)
  \/ Drain \/ CancelSnap \/ CancelApply
  \/ ((DiagChange \/ DiagTick \/ DiagTimer) /\ UNCHANGED Others)

Spec == Init /\ [][Next]_vars /\ WF_vars(DiagTimer /\ UNCHANGED Others)

TypeOK ==
  /\ tstate \in [Calls -> {"idle", "run", "done"}]
  /\ bgWait \subseteq Calls /\ bgClosed \subseteq Calls
  /\ bgPending \in BOOLEAN /\ queued \subseteq Asides /\ folded \subseteq Asides
  /\ dpc \in {"wait", "settle", "ret"}

\* A /btw background request reaches only tool calls running while a
\* foldable aside is still waiting (tool_cancel.go:146-150, queue.go:118-122).
NoStraySignal == ~stray

\* Cancelling the tool calls of a turn cancels only calls that were running
\* at the snapshot (each call has its own ctx; tool_cancel.go:214-218).
CancelOnlySnapshot == canceled \subseteq snap

\* A call's bg channel is closed at most via its own registration.
BgOwnOnly == bgClosed \subseteq {c \in Calls : tstate[c] # "idle"}

\* Diagnostics waits always return (lsp/client.go:731-744 deadline).
DiagReturns == <>(dpc = "ret")
====

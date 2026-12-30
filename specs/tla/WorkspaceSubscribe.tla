---- MODULE WorkspaceSubscribe ----
(***************************************************************************)
(* As-is model of the TUI client's workspace event subscription: the       *)
(* reconnect loop, connection state, workspace switch, reattach after the  *)
(* server forgot the workspace, Shutdown, and the polling observer used by *)
(* TestClientWorkspace_ConnectionDropIsReportedAndRetried.                 *)
(*                                                                         *)
(* Action -> Go code (paths relative to internal/):                        *)
(*  LTop        workspace/client_workspace.go:1300-1321 (stopped check,    *)
(*              subCancel=cancel, switchRequested=false under subMu)       *)
(*  LDrain      workspace/client_workspace.go:1323-1328 drain reconnectNow *)
(*  LSubscribe  workspace/client_workspace.go:1330-1331 workspaceID() +    *)
(*              subscribeEventsFn; client/proto.go:118-169 (ctx cancelled  *)
(*              or unknown id -> error; ErrNotFound for a dead id)         *)
(*  LReattach1/2 workspace/client_workspace.go:1332-1344, 1591-1618        *)
(*              (cached() read, CreateWorkspace, w.ws = created unless a  *)
(*              switch replaced w.ws meanwhile, continue)                  *)
(*  LConnected  workspace/client_workspace.go:1378-1394 setConnState       *)
(*  LStreamEnd  workspace/client_workspace.go:1396-1397 consumeEvents      *)
(*              returns when ctx is cancelled or the stream drops;         *)
(*              client/proto.go:191-228 streamEvents                       *)
(*  LPrep       workspace/client_workspace.go:1346-1349,1404, 1458-1472    *)
(*              prepReconnect (stop / switch / set Reconnecting)           *)
(*  LBackoff*   workspace/client_workspace.go:1364-1374,1423-1434,1535-1548*)
(*              waitBackoff: timer, reconnectNow pulse, stopped            *)
(*  Sw1/Sw2     workspace/client_workspace.go:1555-1586 SwitchWorkspace    *)
(*              (CreateWorkspace, w.ws = created, sameWorkspace check);    *)
(*              workspace/node_roots.go:107-124 switchNode is the same     *)
(*              shape (plus target.Store)                                  *)
(*  RS1/RS2/RS3 workspace/client_workspace.go:1627-1640 requestSwitch      *)
(*  Stop1/Stop2 workspace/client_workspace.go:1706-1719 stopSubscribeLoop  *)
(*  Drop        transport drop (httpSrv.CloseClientConnections in test)    *)
(*  Restart     server forgets every workspace id                          *)
(*  Poll        test's require.Eventually sampling ConnectionState()       *)
(*              (workspace/client_workspace.go:1504-1508)                  *)
(*                                                                         *)
(* Abstracted: backoff durations (timer is a nondeterministic step), event *)
(* contents, global attention stream (independent loop, same shape),       *)
(* ConnectionEvent sends (connState is what the test polls), node routing. *)
(* Workspace identity is a path plus a server id; CreateWorkspace returns  *)
(* the live id for the path or a fresh one (first-wins dedup).             *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS MaxDrops, AllowStop, AllowRestart, AllowSwitch, MaxIds,
          Recorded  \* TRUE: test records sent states (fixed WS-6)

Paths == {"p1", "p2"}
Ids == 1..MaxIds

VARIABLES
  lpc,          \* loop pc
  ctx,          \* unused placeholder (kept 0)
  cancelled,    \* the loop's current ctx (subCancel) is cancelled
  switchReq,    \* switchRequested
  pulse,        \* reconnectNow buffered value present
  pulseEp,      \* epoch of the switch that sent the pulse
  epoch,        \* number of requestSwitch flag-sets so far
  topEp,        \* epoch observed at this iteration's LTop
  connState,    \* "connecting" | "connected" | "reconnecting"
  ws,           \* client's cached workspace [path, id]
  live,         \* server: path -> live id or 0
  nextId,
  stopped,
  stopPc,       \* "idle" | "grabbed" | "done"
  stopCtx,
  swPc,         \* "idle" | "created" | "rs1" | "rs2" | "done"
  swId,
  swCtx,
  swEp,
  rePath, reId, \* reattach locals
  drops, restarts,
  obs,          \* test observer: "conn" | "recon" | "conn2" | "done"
  staleWake     \* history: a backoff was cut short by an old pulse

vars == <<lpc, ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
          connState, ws, live, nextId, stopped, stopPc, stopCtx, swPc, swId,
          swCtx, swEp, rePath, reId, drops, restarts, obs, staleWake>>

Create(p) == IF live[p] # 0 THEN live[p] ELSE nextId

CreateLive(p) == IF live[p] # 0 THEN live ELSE [live EXCEPT ![p] = nextId]
CreateNext(p) == IF live[p] # 0 THEN nextId ELSE nextId + 1

Init ==
  /\ lpc = "top" /\ ctx = 0 /\ cancelled = FALSE /\ switchReq = FALSE
  /\ pulse = FALSE /\ pulseEp = 0 /\ epoch = 0 /\ topEp = 0
  /\ connState = "connecting"
  /\ ws = [path |-> "p1", id |-> 1]
  /\ live = [p \in Paths |-> IF p = "p1" THEN 1 ELSE 0]
  /\ nextId = 2
  /\ stopped = FALSE /\ stopPc = "idle" /\ stopCtx = "none"
  /\ swPc = "idle" /\ swId = 0 /\ swCtx = "none" /\ swEp = 0
  /\ rePath = "p1" /\ reId = 0
  /\ drops = 0 /\ restarts = 0 /\ obs = "conn" /\ staleWake = FALSE

Loop == <<lpc, ctx, switchReq, topEp, connState>>

\* ---------------- subscribe loop ----------------
LTop ==
  /\ lpc = "top"
  /\ IF stopped
       THEN lpc' = "exit"
            /\ UNCHANGED <<switchReq, topEp, cancelled, swCtx, stopCtx, pulse>>
       ELSE \* Fresh ctx: grabbed cancel funcs now refer to a stale ctx.
            /\ cancelled' = FALSE /\ switchReq' = FALSE /\ topEp' = epoch
            \* Fixed (WS-2): the pulse is drained under subMu with the flag.
            /\ pulse' = FALSE
            /\ swCtx' = IF swCtx = "cur" THEN "stale" ELSE swCtx
            /\ stopCtx' = IF stopCtx = "cur" THEN "stale" ELSE stopCtx
            /\ lpc' = "drain"
  /\ UNCHANGED <<ctx, pulseEp, epoch, connState, ws, live, nextId,
                 stopped, stopPc, swPc, swId, swEp, rePath,
                 reId, drops, restarts, obs, staleWake>>

LDrain ==
  /\ lpc = "drain" /\ pulse' = FALSE /\ lpc' = "sub"
  /\ UNCHANGED <<ctx, cancelled, switchReq, pulseEp, epoch, topEp, connState,
                 ws, live, nextId, stopped, stopPc, stopCtx, swPc, swId, swCtx,
                 swEp, rePath, reId, drops, restarts, obs, staleWake>>

LSubscribe ==
  /\ lpc = "sub"
  /\ lpc' = IF cancelled THEN "prep"
            ELSE IF live[ws.path] # ws.id THEN "reattach1"
            ELSE "connected"
  /\ UNCHANGED <<ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, ws, live, nextId, stopped, stopPc, stopCtx, swPc,
                 swId, swCtx, swEp, rePath, reId, drops, restarts, obs,
                 staleWake>>

LReattach1 ==
  /\ lpc = "reattach1" /\ nextId <= MaxIds
  /\ rePath' = ws.path /\ reId' = Create(ws.path)
  /\ live' = CreateLive(ws.path) /\ nextId' = CreateNext(ws.path)
  /\ lpc' = "reattach2"
  /\ UNCHANGED <<ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, ws, stopped, stopPc, stopCtx, swPc, swId, swCtx,
                 swEp, drops, restarts, obs, staleWake>>

\* Id space exhausted (model bound): treat as CreateWorkspace failing,
\* client_workspace.go:1344-1346 falls through to the error path.
LReattachFail ==
  /\ lpc = "reattach1" /\ nextId > MaxIds /\ live[ws.path] = 0
  /\ lpc' = "prep"
  /\ UNCHANGED <<ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, ws, live, nextId, stopped, stopPc, stopCtx, swPc,
                 swId, swCtx, swEp, rePath, reId, drops, restarts, obs,
                 staleWake>>

\* Fixed (WS-1): reattach adopts the re-created workspace only if no
\* SwitchWorkspace replaced w.ws meanwhile. The Go code compares ids; the
\* model's only switch changes the path, so comparing paths is the same.
LReattach2 ==
  /\ lpc = "reattach2"
  /\ ws' = IF ws.path = rePath THEN [path |-> rePath, id |-> reId] ELSE ws
  /\ lpc' = "top"
  /\ UNCHANGED <<ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, live, nextId, stopped, stopPc, stopCtx, swPc, swId,
                 swCtx, swEp, rePath, reId, drops, restarts, obs, staleWake>>

\* obs also follows the ConnectionEvents the loop sends (the test's record
\* callback), see Recorded below.
LConnected ==
  /\ lpc = "connected" /\ connState' = "connected" /\ lpc' = "consume"
  /\ obs' = IF ~Recorded THEN obs
            ELSE CASE obs = "conn" -> "recon" [] obs = "conn2" -> "done" [] OTHER -> obs
  /\ UNCHANGED <<ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp, ws,
                 live, nextId, stopped, stopPc, stopCtx, swPc, swId, swCtx,
                 swEp, rePath, reId, drops, restarts, staleWake>>

\* Stream ends because ctx was cancelled (switch/stop) or it was dropped.
LStreamEnd ==
  /\ lpc = "consume" /\ cancelled /\ lpc' = "prep"
  /\ UNCHANGED <<ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, ws, live, nextId, stopped, stopPc, stopCtx, swPc,
                 swId, swCtx, swEp, rePath, reId, drops, restarts, obs,
                 staleWake>>

Drop ==
  /\ lpc = "consume" /\ drops < MaxDrops /\ ~cancelled
  /\ drops' = drops + 1 /\ lpc' = "prep"
  /\ UNCHANGED <<ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, ws, live, nextId, stopped, stopPc, stopCtx, swPc,
                 swId, swCtx, swEp, rePath, reId, restarts, obs, staleWake>>

LPrep ==
  /\ lpc = "prep"
  /\ IF stopped THEN lpc' = "exit" /\ UNCHANGED connState
     ELSE IF switchReq THEN lpc' = "top" /\ UNCHANGED connState
     ELSE /\ connState' = IF connState = "connecting" THEN "connecting"
                          ELSE "reconnecting"
          /\ lpc' = "backoff"
  /\ obs' = IF Recorded /\ ~stopped /\ ~switchReq /\ connState # "connecting" /\ obs = "recon"
            THEN "conn2" ELSE obs
  /\ UNCHANGED <<ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp, ws,
                 live, nextId, stopped, stopPc, stopCtx, swPc, swId, swCtx,
                 swEp, rePath, reId, drops, restarts, staleWake>>

LBackoffTimer ==
  /\ lpc = "backoff" /\ lpc' = "top"
  /\ UNCHANGED <<ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, ws, live, nextId, stopped, stopPc, stopCtx, swPc,
                 swId, swCtx, swEp, rePath, reId, drops, restarts, obs,
                 staleWake>>

LBackoffPulse ==
  /\ lpc = "backoff" /\ pulse /\ pulse' = FALSE /\ lpc' = "top"
  /\ staleWake' = (staleWake \/ pulseEp <= topEp)
  /\ UNCHANGED <<ctx, cancelled, switchReq, pulseEp, epoch, topEp, connState,
                 ws, live, nextId, stopped, stopPc, stopCtx, swPc, swId, swCtx,
                 swEp, rePath, reId, drops, restarts, obs>>

LBackoffStop ==
  /\ lpc = "backoff" /\ stopped /\ lpc' = "exit"
  /\ UNCHANGED <<ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, ws, live, nextId, stopped, stopPc, stopCtx, swPc,
                 swId, swCtx, swEp, rePath, reId, drops, restarts, obs,
                 staleWake>>

\* ---------------- SwitchWorkspace to p2 ----------------
Sw1 ==
  /\ AllowSwitch /\ swPc = "idle" /\ nextId <= MaxIds
  /\ swId' = Create("p2") /\ live' = CreateLive("p2")
  /\ nextId' = CreateNext("p2") /\ swPc' = "created"
  /\ UNCHANGED <<lpc, ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, ws, stopped, stopPc, stopCtx, swCtx, swEp, rePath,
                 reId, drops, restarts, obs, staleWake>>

Sw2 ==
  /\ swPc = "created"
  /\ ws' = [path |-> "p2", id |-> swId]
  /\ swPc' = IF ws.id = swId THEN "done" ELSE "rs1"
  /\ UNCHANGED <<lpc, ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, live, nextId, stopped, stopPc, stopCtx, swId, swCtx,
                 swEp, rePath, reId, drops, restarts, obs, staleWake>>

RS1 ==
  /\ swPc = "rs1" /\ switchReq' = TRUE /\ swCtx' = "cur"
  /\ epoch' = epoch + 1 /\ swEp' = epoch + 1 /\ swPc' = "rs2"
  \* Fixed (WS-2): requestSwitch pulses under subMu with the flag.
  /\ IF pulse THEN UNCHANGED <<pulse, pulseEp>>
     ELSE pulse' = TRUE /\ pulseEp' = epoch + 1
  /\ UNCHANGED <<lpc, ctx, cancelled, topEp, connState, ws,
                 live, nextId, stopped, stopPc, stopCtx, swId, rePath, reId,
                 drops, restarts, obs, staleWake>>

RS2 ==
  /\ swPc = "rs2" /\ cancelled' = (cancelled \/ swCtx = "cur") /\ swPc' = "rs3"
  /\ UNCHANGED <<lpc, ctx, switchReq, pulse, pulseEp, epoch, topEp, connState,
                 ws, live, nextId, stopped, stopPc, stopCtx, swId, swCtx, swEp,
                 rePath, reId, drops, restarts, obs, staleWake>>

RS3 ==
  /\ swPc = "rs3" /\ swPc' = "done"
  /\ UNCHANGED <<pulse, pulseEp, lpc, ctx, cancelled, switchReq, epoch, topEp, connState, ws,
                 live, nextId, stopped, stopPc, stopCtx, swId, swCtx, swEp,
                 rePath, reId, drops, restarts, obs, staleWake>>

\* ---------------- Shutdown ----------------
Stop1 ==
  /\ AllowStop /\ stopPc = "idle"
  /\ stopped' = TRUE /\ stopCtx' = "cur" /\ stopPc' = "grabbed"
  /\ UNCHANGED <<lpc, ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, ws, live, nextId, swPc, swId, swCtx, swEp, rePath,
                 reId, drops, restarts, obs, staleWake>>

Stop2 ==
  /\ stopPc = "grabbed" /\ cancelled' = (cancelled \/ stopCtx = "cur")
  /\ stopPc' = "done"
  /\ UNCHANGED <<lpc, ctx, switchReq, pulse, pulseEp, epoch, topEp, connState,
                 ws, live, nextId, stopped, stopCtx, swPc, swId, swCtx, swEp,
                 rePath, reId, drops, restarts, obs, staleWake>>

\* ---------------- environment ----------------
Restart ==
  /\ AllowRestart /\ restarts = 0 /\ restarts' = 1
  /\ live' = [p \in Paths |-> 0]
  /\ UNCHANGED <<lpc, ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, ws, nextId, stopped, stopPc, stopCtx, swPc, swId,
                 swCtx, swEp, rePath, reId, drops, obs, staleWake>>

\* require.Eventually: one sample of ConnectionState(). Always enabled, so
\* weak fairness only guarantees sampling, not sampling at a given moment.
Poll ==
  /\ obs # "done"
  /\ obs' = CASE obs = "conn" /\ connState = "connected" -> "recon"
              [] obs = "recon" /\ connState = "reconnecting" -> "conn2"
              [] obs = "conn2" /\ connState = "connected" -> "done"
              [] OTHER -> obs
  /\ UNCHANGED <<lpc, ctx, cancelled, switchReq, pulse, pulseEp, epoch, topEp,
                 connState, ws, live, nextId, stopped, stopPc, stopCtx, swPc,
                 swId, swCtx, swEp, rePath, reId, drops, restarts, staleWake>>

\* The test severs the connection only after it saw Connected.
TestDrop == obs = "recon" /\ Drop

LoopStep == LTop \/ LDrain \/ LSubscribe \/ LReattach1 \/ LReattachFail \/ LReattach2
            \/ LConnected \/ LStreamEnd \/ LPrep \/ LBackoffTimer
            \/ LBackoffPulse \/ LBackoffStop

Next ==
  \/ LoopStep \/ Drop
  \/ Sw1 \/ Sw2 \/ RS1 \/ RS2 \/ RS3 \/ Stop1 \/ Stop2 \/ Restart \/ Poll

Spec == Init /\ [][Next]_vars
        /\ WF_vars(LoopStep) /\ WF_vars(Sw1 \/ Sw2 \/ RS1 \/ RS2 \/ RS3)
        /\ WF_vars(Stop2)

\* Test harness: only the test's drop, sampled by Poll.
TestNext == LoopStep \/ TestDrop \/ Poll
TestSpec == Init /\ [][TestNext]_vars
            /\ WF_vars(LoopStep) /\ WF_vars(TestDrop) /\ WF_vars(Poll)

\* Fixed test (WS-6): the test asserts on the ConnectionEvents its send
\* callback recorded (obs advanced by LConnected/LPrep) instead of polling,
\* so no sample can miss the short Reconnecting window.
RecordedNext == LoopStep \/ TestDrop
RecordedSpec == Init /\ [][RecordedNext]_vars
                /\ WF_vars(LoopStep) /\ WF_vars(TestDrop)

TypeOK ==
  /\ connState \in {"connecting", "connected", "reconnecting"}
  /\ ws.path \in Paths

\* Comment at client_workspace.go:90-97: the pulse is drained at the top
\* of each iteration "so it only affects the sleep that follows the switch".
PulseOnlyAfterSwitch == ~staleWake

\* SwitchWorkspace: "updates the cached workspace snapshot and reconnects
\* the event subscription to the new workspace".
SwitchSticks == swPc = "done" => ws.path = "p2"

\* Once the switch and loop are quiet, the stream is on the new workspace.
SwitchEventuallyConnected ==
  <>[](swPc = "done") => <>[](ws.path = "p2")

\* Shutdown stops the loop.
StopTerminates == (stopPc = "done") ~> (lpc = "exit")

\* The integration test's expectation: after the drop it observes
\* Reconnecting and then Connected again.
TestObservesReconnect == <>(obs = "done")
====

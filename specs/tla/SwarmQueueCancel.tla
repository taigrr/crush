---- MODULE SwarmQueueCancel ----
(***************************************************************************)
(* How swarm messages land in a busy target session, and what the session *)
(* tool's cancel does to them, as-is.                                     *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*   StartTurn(p)   a turn of policy p starts on the idle target.          *)
(*   Arrive(m,pol)  backend/swarm.go:349-357 builds AgentMessage with no   *)
(*                  RunID, PermissionPolicy = swarmSendPolicy (733-738:    *)
(*                  only "deny" travels, else ""); busy target -> queued.  *)
(*                  "btw" only changes the text prefix                     *)
(*                  (agent/tools/swarm.go:378-392).                        *)
(*   Step           agent/queue.go:174-198 drainQueueForStep folds every   *)
(*                  RunID-less queued call whose policy equals the turn's. *)
(*   EndTurn        turn finishes; next queued call runs as its own turn   *)
(*                  (popQueuedCall, queue.go:281-297).                     *)
(*   Cancel         backend/session_control.go:133-135 HandleSessionControl*)
(*                  -> coordinator.Cancel -> queue.go:299-321, which       *)
(*                  "intentionally leaves any already-queued follow-up     *)
(*                  prompts in place". Same path for remote cancel via     *)
(*                  server/mesh.go:378-401 crush.session.cancel.<node>.    *)
(*                                                                         *)
(* Abstracted: accept sequences/cancel marks for not-yet-queued prompts,   *)
(* RunID-bearing prompts, tool execution, message content.                 *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANT MaxMsgs

TurnPols == {"default", "deny", "yolo"}
SwarmPols == {"default", "deny"}   \* "" maps to the default policy
Modes == {"queue", "btw"}

VARIABLES turn, queue, folded, sent, canceled, staleRan

vars == <<turn, queue, folded, sent, canceled, staleRan>>

Msg == [mode : Modes, pol : SwarmPols, preCancel : BOOLEAN]

TypeOK ==
  /\ turn \in TurnPols \cup {"none"}
  /\ queue \in Seq(Msg)
  /\ folded \subseteq [mode : Modes, pol : SwarmPols, turnPol : TurnPols]
  /\ sent \in 0..MaxMsgs
  /\ canceled \in BOOLEAN
  /\ staleRan \in BOOLEAN

Init ==
  /\ turn = "none" /\ queue = << >> /\ folded = {}
  /\ sent = 0 /\ canceled = FALSE /\ staleRan = FALSE

StartTurn(p) ==
  /\ turn = "none" /\ queue = << >> /\ ~canceled
  /\ turn' = p
  /\ UNCHANGED <<queue, folded, sent, canceled, staleRan>>

Arrive(m, pol) ==
  /\ turn # "none" /\ sent < MaxMsgs /\ ~canceled
  /\ queue' = Append(queue, [mode |-> m, pol |-> pol, preCancel |-> FALSE])
  /\ sent' = sent + 1
  /\ UNCHANGED <<turn, folded, canceled, staleRan>>

Step ==
  /\ turn # "none"
  \* SW-4 fix: isQueueModeSwarm keeps queue-mode swarm calls queued.
  /\ LET match(q) == q.pol = turn /\ q.mode = "btw"
         idx == {i \in 1..Len(queue) : match(queue[i])}
     IN /\ idx # {}
        /\ folded' = folded \cup
             {[mode |-> queue[i].mode, pol |-> queue[i].pol, turnPol |-> turn] : i \in idx}
        /\ queue' = SelectSeq(queue, LAMBDA q : ~match(q))
        /\ staleRan' = (staleRan \/ \E i \in idx : queue[i].preCancel)
  /\ UNCHANGED <<turn, sent, canceled>>

EndTurn ==
  /\ turn # "none"
  /\ IF queue = << >>
       THEN /\ turn' = "none" /\ UNCHANGED <<queue, staleRan>>
       ELSE /\ turn' = Head(queue).pol
            /\ queue' = Tail(queue)
            /\ staleRan' = (staleRan \/ Head(queue).preCancel)
  /\ UNCHANGED <<folded, sent, canceled>>

\* session tool cancel: stops the active turn only.
Cancel ==
  /\ turn # "none" /\ ~canceled
  /\ canceled' = TRUE
  /\ LET marked == [i \in 1..Len(queue) |-> [queue[i] EXCEPT !.preCancel = TRUE]]
     IN IF queue = << >>
          THEN /\ turn' = "none" /\ queue' = queue /\ UNCHANGED staleRan
          ELSE /\ turn' = Head(queue).pol
               /\ queue' = Tail(marked)
               /\ staleRan' = TRUE
  /\ UNCHANGED <<folded, sent>>

Next ==
  \/ \E p \in TurnPols : StartTurn(p)
  \/ \E m \in Modes, pol \in SwarmPols : Arrive(m, pol)
  \/ Step \/ EndTurn \/ Cancel

Spec == Init /\ [][Next]_vars

(* Claimed guarantees. *)
\* queue.go:169-172: never fold across permission policies.
FoldSamePolicy == \A f \in folded : f.pol = f.turnPol
\* swarm.md: queue mode "drains after the current turn finishes"; only
\* btw is folded into the running turn.
QueueModeNotFolded == \A f \in folded : f.mode = "btw"
\* session tool / session_control.go:68-69: cancel "aborts the session's
\* current turn and drops its queued prompts".
CancelDropsQueued == ~staleRan
====

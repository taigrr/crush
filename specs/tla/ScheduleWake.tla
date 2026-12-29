---- MODULE ScheduleWake ----
(***************************************************************************)
(* Waking a sleeping (detached) workspace for one project root from        *)
(* several concurrent callers (scheduler fire, swarm send, client attach), *)
(* idle teardown, and the startup running->interrupted sweep in app.New.   *)
(*                                                                         *)
(* Action -> Go code                                                       *)
(*   LookupMiss(c)  CreateWorkspace: pathIndex miss under b.mu, unlock     *)
(*                    internal/backend/backend.go:476-485                  *)
(*   BuildApp(c)    buildWorkspace -> db.Connect (pooled, same *sql.DB for *)
(*                    the same data dir, so a 2nd build in-process does    *)
(*                    NOT fail on the data-dir lock: db/connect.go:105-110)*)
(*                    -> app.New -> sessions.MarkInterrupted               *)
(*                    (app/app.go:117-127, db/sql/sessions.sql:163-169)    *)
(*                    backend.go:488,574-648                               *)
(*   Register(c)    re-check pathIndex under b.mu: install or adopt the    *)
(*                    winner and shut the loser down (backend.go:496-512,  *)
(*                    666-681); registerClient adds a hold (741-752)       *)
(*   Adopt(c)       pathIndex hit on the first lookup (backend.go:478-480) *)
(*   Send(c)        SendMessage -> runAgent -> sessionAgent.Run writes     *)
(*                    stop_reason=running (backend/agent.go:37-75)         *)
(*   TurnEnd        Run writes completed; runAgent defers teardownIfIdle   *)
(*                    (agent.go:109)                                       *)
(*   Release(c)     hold expiry / detach -> teardownIfIdle -> teardown,    *)
(*                    only if no clients and not busy (backend.go:825-965) *)
(*   Crash/Restart  process death; persisted stop_reason survives          *)
(* Abstracted: one session, one data dir; isolated workspaces; clients     *)
(* per caller collapse to one hold; reconnect grace timers are             *)
(* nondeterministic Release steps; swarm send retry on teardown.           *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets
CONSTANTS Callers

VARIABLES registered,  \* number of workspace instances in pathIndex (0/1)
          built,       \* number of live app.App instances for the root
          pc,          \* per-caller program counter
          holds,       \* callers holding a client claim on the registered ws
          stop,        \* persisted sessions.stop_reason
          busy,        \* a turn is running in-process
          crashedRun   \* TRUE iff a crash happened while stop = "running"

vars == <<registered, built, pc, holds, stop, busy, crashedRun>>

Init == /\ registered = 0 /\ built = 0 /\ holds = {}
        /\ pc = [c \in Callers |-> "start"]
        /\ stop = "completed" /\ busy = FALSE /\ crashedRun = FALSE

LookupMiss(c) == pc[c] = "start" /\ registered = 0
                 /\ pc' = [pc EXCEPT ![c] = "building"]
                 /\ UNCHANGED <<registered, built, holds, stop, busy, crashedRun>>

Adopt(c) == pc[c] = "start" /\ registered = 1
            /\ pc' = [pc EXCEPT ![c] = "ready"] /\ holds' = holds \cup {c}
            /\ UNCHANGED <<registered, built, stop, busy, crashedRun>>

\* app.New sweeps running -> interrupted. Fixed (SCH-3): only the first
\* app on a freshly opened pooled connection sweeps (db.ClaimStartupSweep),
\* i.e. when no other live app shares the database.
BuildApp(c) == pc[c] = "building"
               /\ built' = built + 1
               /\ stop' = (IF stop = "running" /\ built = 0
                            THEN "interrupted" ELSE stop)
               /\ pc' = [pc EXCEPT ![c] = "built"]
               /\ UNCHANGED <<registered, holds, busy, crashedRun>>

Register(c) == pc[c] = "built"
               /\ registered' = 1
               /\ built' = (IF registered = 0 THEN built ELSE built - 1)
               /\ holds' = holds \cup {c}
               /\ pc' = [pc EXCEPT ![c] = "ready"]
               /\ UNCHANGED <<stop, busy, crashedRun>>

Send(c) == pc[c] = "ready" /\ registered = 1 /\ c \in holds /\ ~busy
           /\ busy' = TRUE /\ stop' = "running"
           /\ pc' = [pc EXCEPT ![c] = "done"]
           /\ UNCHANGED <<registered, built, holds, crashedRun>>

TurnEnd == busy /\ busy' = FALSE /\ stop' = "completed"
           /\ (IF holds = {} /\ registered = 1
                 THEN registered' = 0 /\ built' = built - 1
                 ELSE UNCHANGED <<registered, built>>)
           /\ UNCHANGED <<pc, holds, crashedRun>>

Release(c) == c \in holds /\ pc[c] \in {"done", "ready"}
              /\ holds' = holds \ {c}
              /\ (IF holds' = {} /\ ~busy
                    THEN registered' = 0 /\ built' = built - 1
                    ELSE UNCHANGED <<registered, built>>)
              /\ pc' = [pc EXCEPT ![c] = "gone"]
              /\ UNCHANGED <<stop, busy, crashedRun>>

Crash == registered = 1
         /\ crashedRun' = (crashedRun \/ stop = "running")
         /\ registered' = 0 /\ built' = 0 /\ holds' = {} /\ busy' = FALSE
         /\ pc' = [c \in Callers |-> "start"]
         /\ UNCHANGED stop

Next == \/ \E c \in Callers : LookupMiss(c) \/ Adopt(c) \/ BuildApp(c)
                              \/ Register(c) \/ Send(c) \/ Release(c)
        \/ TurnEnd \/ Crash

Spec == Init /\ [][Next]_vars

TypeOK == registered \in 0..1 /\ built \in 0..Cardinality(Callers)
          /\ stop \in {"completed", "running", "interrupted"}

\* Never two workspaces registered for one root (structurally 0..1) and
\* never more live apps than one, outside transient builds.
NoDoubleWorkspace == registered <= 1

\* app.New's claim: a session is only marked interrupted when the server
\* actually stopped mid-turn.
InterruptedOnlyAfterCrash == stop = "interrupted" => crashedRun

\* A running turn is never relabelled interrupted while it is live.
LiveTurnNotInterrupted == busy => stop = "running"

\* Interrupted turns are never auto-restarted: nothing but an explicit
\* new Send moves interrupted -> running (checked as a step property).
NoAutoRestart == [][stop = "interrupted" /\ stop' = "running" =>
                    \E c \in Callers : Send(c)]_vars

====

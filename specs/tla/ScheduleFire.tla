---- MODULE ScheduleFire ----
(***************************************************************************)
(* One persisted scheduled job (loop with Every = 1 slot, MaxRuns = Max)    *)
(* fired by the single Scheduler goroutine, with process crash/restart and  *)
(* a delivery that may fail (workspace torn down under the fire).           *)
(*                                                                         *)
(* Action -> Go code                                                       *)
(*   Advance      wall clock moves one slot (time.Now), any time            *)
(*   TickFire     Scheduler.Tick sees NextRun <= now and calls s.fire       *)
(*                  internal/schedule/schedule.go:451-467,488               *)
(*                  delivery = fireSchedule internal/backend/schedule.go:157*)
(*                  ok   -> SendMessage accepted (backend/schedule.go:175)  *)
(*                  fail -> CreateWorkspace/GetWorkspace error; workspace   *)
(*                          idle-torn-down between CreateWorkspace and      *)
(*                          SendMessage (backend.go:748,825-838,910-925,    *)
(*                          agent.go:38) -- a non-ErrGone error             *)
(*   UpdateAfter  fireOne Store.Update: Runs++, NextRun = next(now) or      *)
(*                  delete when MaxRuns reached. After the SCH-1 fix a      *)
(*                  failed fire only reschedules NextRun = now+retryDelay   *)
(*   Crash        process dies (kill/restart); the in-flight fireOne step   *)
(*                  between s.fire and Store.Update is lost                 *)
(*   Restart      Backend.StartScheduler -> Start -> first Tick; store is   *)
(*                  re-read from schedules.json (schedule.go:283-303,424)   *)
(* Abstracted: cron (equivalent to Every for slot semantics), pause/resume, *)
(* multiple jobs (loop is sequential per job), kick channel, maxSleep, file *)
(* write atomicity (rename is atomic: save is all-or-nothing), ErrGone.     *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets
CONSTANTS MaxRuns, MaxClock

VARIABLES now, up, pc, present, runs, nextRun, fireSlot,
          delivered, deliveries, failedRuns

vars == <<now, up, pc, present, runs, nextRun, fireSlot,
          delivered, deliveries, failedRuns>>

Init == /\ now = 0 /\ up = TRUE /\ pc = "idle"
        /\ present = TRUE /\ runs = 0 /\ nextRun = 1 /\ fireSlot = 0
        /\ delivered = {} /\ deliveries = 0 /\ failedRuns = 0

Advance == now < MaxClock /\ now' = now + 1
           /\ UNCHANGED <<up, pc, present, runs, nextRun, fireSlot,
                          delivered, deliveries, failedRuns>>

\* s.fire(ctx, j): ok or fail chosen nondeterministically.
TickFire(ok) ==
  /\ up /\ pc = "idle" /\ present /\ nextRun <= now
  /\ pc' = (IF ok THEN "firedOk" ELSE "firedFail")
  /\ fireSlot' = nextRun
  /\ (IF ok THEN /\ deliveries' = deliveries + 1
                 /\ delivered' = delivered \cup {nextRun}
            ELSE UNCHANGED <<deliveries, delivered>>)
  /\ UNCHANGED <<now, up, present, runs, nextRun, failedRuns>>

\* Fixed (SCH-1): a failed delivery is not counted; the same run is
\* retried after retryDelay (modelled as the next slot).
UpdateAfter ==
  /\ up /\ pc = "firedOk"
  /\ runs' = runs + 1
  /\ (IF runs + 1 >= MaxRuns
        THEN present' = FALSE /\ UNCHANGED nextRun
        ELSE present' = TRUE /\ nextRun' = now + 1)
  /\ pc' = "idle"
  /\ UNCHANGED <<now, up, fireSlot, delivered, deliveries, failedRuns>>

UpdateAfterFail ==
  /\ up /\ pc = "firedFail"
  /\ nextRun' = now + 1
  /\ pc' = "idle"
  /\ UNCHANGED <<now, up, present, runs, fireSlot, delivered, deliveries,
                 failedRuns>>

Crash == up /\ up' = FALSE /\ pc' = "idle"
         /\ UNCHANGED <<now, present, runs, nextRun, fireSlot,
                        delivered, deliveries, failedRuns>>

Restart == ~up /\ up' = TRUE
           /\ UNCHANGED <<now, pc, present, runs, nextRun, fireSlot,
                          delivered, deliveries, failedRuns>>

Next == Advance \/ TickFire(TRUE) \/ TickFire(FALSE) \/ UpdateAfter
        \/ UpdateAfterFail
        \/ Crash \/ Restart

Spec == Init /\ [][Next]_vars

TypeOK == /\ now \in 0..MaxClock /\ runs \in 0..MaxRuns
          /\ pc \in {"idle", "firedOk", "firedFail"}

Bound == deliveries <= MaxRuns + 1

\* Docs: "Tick fires every due, unpaused job once". A slot (NextRun value)
\* is delivered at most once.
FireAtMostOncePerSlot ==
  [][\A ok \in BOOLEAN : TickFire(ok) /\ ok => nextRun \notin delivered]_vars

\* MaxRuns "caps the number of wake-ups".
MaxRunsRespected == deliveries <= MaxRuns

\* A counted run corresponds to a delivered wake-up (no lost fire).
NoLostFire == runs <= deliveries

\* Missed slots fire once, not as a burst: after a fire is recorded the
\* next run is strictly in the future.
NoBurst == [][(UpdateAfter \/ UpdateAfterFail) /\ present' => nextRun' > now]_vars
====

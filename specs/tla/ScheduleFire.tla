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

\* Fixed (SCH-2): fireOne first persists the claim (Runs++, NextRun =
\* next(now)), then calls s.fire, then settles. A crash after the claim
\* loses that wake-up (at-most-once) instead of re-firing the slot.
\* failedRuns counts runs lost this way.
Claim ==
  /\ up /\ pc = "idle" /\ present /\ runs < MaxRuns /\ nextRun <= now
  /\ pc' = "claimed" /\ fireSlot' = nextRun
  /\ runs' = runs + 1 /\ nextRun' = now + 1
  /\ UNCHANGED <<now, up, present, delivered, deliveries, failedRuns>>

\* s.fire(ctx, j): ok or fail chosen nondeterministically.
TickFire(ok) ==
  /\ up /\ pc = "claimed"
  /\ pc' = (IF ok THEN "firedOk" ELSE "firedFail")
  /\ (IF ok THEN /\ deliveries' = deliveries + 1
                 /\ delivered' = delivered \cup {fireSlot}
            ELSE UNCHANGED <<deliveries, delivered>>)
  /\ UNCHANGED <<now, up, present, runs, nextRun, fireSlot, failedRuns>>

UpdateAfter ==
  /\ up /\ pc = "firedOk"
  /\ present' = (runs < MaxRuns)
  /\ pc' = "idle"
  /\ UNCHANGED <<now, up, runs, nextRun, fireSlot, delivered, deliveries,
                 failedRuns>>

\* SCH-1: a failed delivery releases the claim and retries after retryDelay.
UpdateAfterFail ==
  /\ up /\ pc = "firedFail"
  /\ runs' = runs - 1 /\ nextRun' = now + 1
  /\ pc' = "idle"
  /\ UNCHANGED <<now, up, present, fireSlot, delivered, deliveries,
                 failedRuns>>

\* Tick removes a job whose final run was claimed before a crash.
Cleanup ==
  /\ up /\ pc = "idle" /\ present /\ runs >= MaxRuns
  /\ present' = FALSE
  /\ UNCHANGED <<now, up, pc, runs, nextRun, fireSlot, delivered,
                 deliveries, failedRuns>>

Crash == up /\ up' = FALSE /\ pc' = "idle"
         /\ failedRuns' = (IF pc \in {"claimed", "firedFail"} THEN failedRuns + 1 ELSE failedRuns)
         /\ UNCHANGED <<now, present, runs, nextRun, fireSlot,
                        delivered, deliveries>>

Restart == ~up /\ up' = TRUE
           /\ UNCHANGED <<now, pc, present, runs, nextRun, fireSlot,
                          delivered, deliveries, failedRuns>>

Next == Advance \/ Claim \/ TickFire(TRUE) \/ TickFire(FALSE) \/ UpdateAfter
        \/ UpdateAfterFail \/ Cleanup \/ Crash \/ Restart

Spec == Init /\ [][Next]_vars

TypeOK == /\ now \in 0..MaxClock /\ runs \in 0..MaxRuns
          /\ pc \in {"idle", "claimed", "firedOk", "firedFail"}

Bound == deliveries <= MaxRuns + 1

\* Docs: "Tick fires every due, unpaused job once". A slot (NextRun value)
\* is delivered at most once.
FireAtMostOncePerSlot ==
  [][TickFire(TRUE) => fireSlot \notin delivered]_vars

\* MaxRuns "caps the number of wake-ups".
MaxRunsRespected == deliveries <= MaxRuns

\* A counted run corresponds to a delivered wake-up (no lost fire).
\* Runs lost to a crash between claim and delivery are accepted.
NoLostFire == pc = "idle" => runs <= deliveries + failedRuns

\* Missed slots fire once, not as a burst: after a fire is recorded the
\* next run is strictly in the future.
NoBurst == [][(Claim \/ UpdateAfterFail) => nextRun' > now]_vars
====

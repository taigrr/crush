---- MODULE ShellJobs ----
(***************************************************************************)
(* As-is model of one backgrounded shell job in Crush.                     *)
(*                                                                         *)
(* Action -> Go code:                                                      *)
(*  ExecReturns     internal/shell/background.go:163 (ExecStream returns;  *)
(*                  exit err is "ok" or "fail", or "intr" if ctx canceled)  *)
(*  RecordAndClose  background.go:165-167 + deferred close(done) :161      *)
(*                  claim CAS exited (JOB-2 fix)                   *)
(*  KillTake        background.go:197 (shells.Take) via job_kill.go:51     *)
(*  KillCancel      background.go:203 shell.cancel()                       *)
(*  KillReturn      background.go:206-209 <-done -> nil; job_kill.go:56    *)
(*                  reports "terminated successfully" to the agent         *)
(*  KillGiveUp      background.go:210-220 grace period expiry              *)
(*  WatchWake       tools/bash.go:226-230 Wait(), GetOutput, skip if       *)
(*                  Killed() || IsInterrupt(err)                           *)
(*  WatchNotify     bash.go:232 -> backend/swarm_shim.go:70 ->             *)
(*                  backend/agent.go:37-75 SendMessage. Fails (and the     *)
(*                  notice is only logged, bash.go:233) when the workspace *)
(*                  is not running (GetWorkspace err, agent.go:38) or      *)
(*                  closing (agent.go:66).                                 *)
(*  OutputWait      tools/job_output.go:48-52 WaitContext then GetOutput   *)
(*  WsDown/WsUp     workspace detach/close vs. process-global job manager  *)
(*                  (GetBackgroundShellManager is a sync.OnceValue).       *)
(*                                                                         *)
(* Abstracted: stdout/stderr contents, timers (auto-background threshold,  *)
(* KillGracePeriod as a nondeterministic GiveUp), ID allocation, Cleanup,  *)
(* MaxBackgroundJobs, sessionJobsChanged callbacks, turn admission inside  *)
(* runAgent (modelled by TurnAdmission). The job is assumed already moved  *)
(* to the background (bash.go:348-349 / 414-415). One job, one session.    *)
(***************************************************************************)
EXTENDS Naturals

VARIABLES
  gpc,        \* job goroutine: "exec" | "post" | "closed"
  exitErr,    \* "none" | "ok" | "fail" | "intr"
  ctxCancel,  \* shellCtx cancelled
  killedFlag, \* bgShell.killed
  inMgr,      \* present in manager map
  kpc,        \* job_kill: "idle" | "taken" | "cancelled" | "returned"
  wpc,        \* watcher: "wait" | "woke" | "end"
  ws,         \* workspace "up" | "down"
  notices,    \* completion notices queued into the session
  lostNotices,\* notices that failed to deliver (only logged)
  killReports,\* "terminated successfully" responses
  opc,        \* job_output wait=true: "idle" | "waiting" | "returned"
  outDone,    \* done flag returned by job_output
  natural,    \* history: ExecStream returned before any cancel
  abandoned   \* bgShell.abandoned, set by KillGiveUp (JOB-1 fix)

vars == <<gpc, exitErr, ctxCancel, killedFlag, inMgr, kpc, wpc, ws,
          notices, lostNotices, killReports, opc, outDone, natural, abandoned>>

Init ==
  /\ gpc = "exec" /\ exitErr = "none" /\ ctxCancel = FALSE
  /\ killedFlag = FALSE /\ inMgr = TRUE /\ kpc = "idle" /\ wpc = "wait"
  /\ ws = "up" /\ notices = 0 /\ lostNotices = 0 /\ killReports = 0
  /\ opc = "idle" /\ outDone = FALSE /\ natural = FALSE /\ abandoned = FALSE

ExecReturns ==
  /\ gpc = "exec"
  /\ gpc' = "post" /\ natural' = ~ctxCancel
  /\ exitErr' \in (IF ctxCancel THEN {"intr", "fail", "ok"} ELSE {"ok", "fail"})
  /\ UNCHANGED <<ctxCancel, killedFlag, inMgr, kpc, wpc, ws, notices,
                 lostNotices, killReports, opc, outDone, abandoned>>

RecordAndClose ==
  /\ gpc = "post"
  /\ gpc' = "closed"
  /\ UNCHANGED <<exitErr, ctxCancel, killedFlag, inMgr, kpc, wpc, ws, notices,
                 lostNotices, killReports, opc, outDone, natural, abandoned>>

KillTake ==
  /\ kpc = "idle" /\ inMgr
  /\ inMgr' = FALSE /\ kpc' = "taken"
  /\ UNCHANGED <<gpc, exitErr, ctxCancel, killedFlag, wpc, ws, notices,
                 lostNotices, killReports, opc, outDone, natural, abandoned>>

\* KillJob (JOB-1 fix): a job that already closed is not cancelled and
\* job_kill reports "already finished" instead of "terminated".
KillAlreadyDone ==
  /\ kpc = "taken" /\ gpc = "closed"
  /\ kpc' = "returned"
  /\ killReports' = IF killedFlag THEN killReports + 1 ELSE killReports
  /\ UNCHANGED <<gpc, exitErr, ctxCancel, killedFlag, inMgr, wpc, ws,
                 notices, lostNotices, opc, outDone, natural, abandoned>>

KillCancel ==
  /\ kpc = "taken" /\ gpc # "closed"
  \* JOB-2 fix: claim CAS; Kill wins only while ExecStream still runs.
  /\ killedFlag' = (gpc = "exec")
  /\ ctxCancel' = TRUE /\ kpc' = "cancelled"
  /\ UNCHANGED <<gpc, exitErr, inMgr, wpc, ws, notices,
                 lostNotices, killReports, opc, outDone, natural, abandoned>>

\* KillJob returns Killed(); job_kill reports termination only then.
KillReturn ==
  /\ kpc = "cancelled" /\ gpc = "closed"
  /\ kpc' = "returned"
  /\ killReports' = IF killedFlag THEN killReports + 1 ELSE killReports
  /\ UNCHANGED <<gpc, exitErr, ctxCancel, killedFlag, inMgr, wpc, ws,
                 notices, lostNotices, opc, outDone, natural, abandoned>>

KillGiveUp ==
  /\ kpc = "cancelled" /\ gpc # "closed"
  /\ kpc' = "returned" /\ killReports' = killReports + 1 /\ abandoned' = TRUE
  /\ UNCHANGED <<gpc, exitErr, ctxCancel, killedFlag, inMgr, wpc, ws,
                 notices, lostNotices, opc, outDone, natural>>

WatchWake ==
  /\ wpc = "wait" /\ gpc = "closed"
  /\ wpc' = IF killedFlag \/ abandoned \/ exitErr = "intr" THEN "end" ELSE "woke"
  /\ UNCHANGED <<gpc, exitErr, ctxCancel, killedFlag, inMgr, kpc, ws,
                 notices, lostNotices, killReports, opc, outDone, natural, abandoned>>

WatchNotify ==
  /\ wpc = "woke"
  /\ wpc' = "end"
  \* JOB-3 fix: backend/job_notify.go wakes a sleeping/closing workspace
  \* (reattach by session, as swarm send does) and delivers there.
  /\ ws' = "up" /\ notices' = notices + 1
  /\ UNCHANGED <<gpc, exitErr, ctxCancel, killedFlag, inMgr, kpc, lostNotices,
                 killReports, opc, outDone, natural, abandoned>>

OutputStart ==
  /\ opc = "idle" /\ inMgr
  /\ opc' = "waiting"
  /\ UNCHANGED <<gpc, exitErr, ctxCancel, killedFlag, inMgr, kpc, wpc, ws,
                 notices, lostNotices, killReports, outDone, natural, abandoned>>

\* WaitContext returns on done or on the tool ctx being cancelled.
OutputReturn ==
  /\ opc = "waiting"
  /\ \/ gpc = "closed" /\ outDone' = TRUE
     \/ outDone' = FALSE   \* ctx.Done() of the calling turn
  /\ opc' = "returned"
  /\ UNCHANGED <<gpc, exitErr, ctxCancel, killedFlag, inMgr, kpc, wpc, ws,
                 notices, lostNotices, killReports, natural, abandoned>>

WsDown == ws = "up" /\ ws' = "down" /\ UNCHANGED <<gpc, exitErr, ctxCancel,
  killedFlag, inMgr, kpc, wpc, notices, lostNotices, killReports, opc, outDone, natural, abandoned>>
WsUp == ws = "down" /\ ws' = "up" /\ UNCHANGED <<gpc, exitErr, ctxCancel,
  killedFlag, inMgr, kpc, wpc, notices, lostNotices, killReports, opc, outDone, natural, abandoned>>

Next == ExecReturns \/ RecordAndClose \/ KillTake \/ KillAlreadyDone \/ KillCancel \/ KillReturn
        \/ KillGiveUp \/ WatchWake \/ WatchNotify \/ OutputStart
        \/ OutputReturn \/ WsDown \/ WsUp

Spec == Init /\ [][Next]_vars

TypeOK == notices \in 0..1 /\ lostNotices \in 0..1 /\ killReports \in 0..1

\* A job's outcome is reported to the agent exactly once: either the kill
\* confirmation or the completion notice, never both.
ReportedAtMostOnce == notices + killReports <= 1

\* "Jobs that were killed are skipped" (bash.go:215): a notice is
\* suppressed only if the job really was interrupted by a kill, i.e. the
\* cancel landed before ExecStream returned.
SuppressOnlyIfKilled == (gpc = "closed" /\ natural) => ~killedFlag

\* A completed, un-killed job's notice is never silently dropped.
NoLostNotice == lostNotices = 0

\* job_output wait returns with done unless the turn was cancelled.
\* (Holds by construction of the ctx branch; checked for completeness.)
KillConfirmMeansStopped == kpc = "returned" => (gpc = "closed" \/ ctxCancel)
====

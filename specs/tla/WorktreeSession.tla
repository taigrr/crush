---- MODULE WorktreeSession ----
\* Managed worktrees of ONE session, a running turn whose tools resolve their
\* cwd from the active worktree, and a fork that restores a snapshot into the
\* workspace root. Models the code as-is.
\*
\* Action -> Go:
\*   CreateCheck   worktree/service.go:185-205  GetByName + os.Stat (no lock)
\*   CreateGitAdd  worktree/service.go:210      git worktree add (fails if dir exists)
\*   CreateDeact   worktree/service.go          lockActivation + Deactivate
\*                                              SessionWorktrees (WT-1 fix)
\*   CreateInsert  worktree/service.go          CreateWorktree(is_active=1),
\*                                              then activeMu.Unlock;
\*                                              UNIQUE(session,name) -> rollback rm
\*   SwitchGet     worktree/service.go:263      Get
\*   SwitchDeact   worktree/service.go          lockActivation + Deactivate
\*   SwitchActivate worktree/service.go         SetWorktreeActive, Unlock (UPDATE; 0 rows
\*                                              is not an error) -> returns nil
\*   DeleteGet     worktree/service.go:297      Get
\*   DeleteRow     worktree/service.go          DeleteWorktree under activeMu
\*                                              (row first since WT-2 fix)
\*   DeleteDir     worktree/service.go          removeGitWorktree
\*   Residual WT-2 window: a turn admitted after DeleteGet's busy check
\*   whose tool resolves the worktree before DeleteRow and runs after
\*   DeleteDir. WorktreeSessionCwd.cfg still finds it.
\*   ToolResolve   agent/coordinator.go:491-497 workingDir: GetActive (LIMIT 1,
\*                                              any active row) else root
\*   ToolExec      tool runs in the resolved cwd
\*   ForkRestore   fork/service.go:271-279, backend/fork.go:14-22
\*                 RestoreSnapshot(id, "") into the workspace dir; no busy
\*                 check on any session.
\*
\* Abstracted: one session, names == worktree ids, git branch state,
\* post-create hooks, pubsub events, Merge, snapshot contents, DB
\* transactions (each query is one atomic step), errors other than the
\* ones listed. Each operation runs at most once per worktree; the turn
\* makes at most MaxTools tool calls.
EXTENDS Naturals, FiniteSets
CONSTANTS W, MaxTools
Root == "root"

VARIABLES lock, row, active, dir, cpc, spc, dpc, tpc, tcwd, tools, fpc,
          switchLost, brokenCwd, clobber
vars == <<lock, row, active, dir, cpc, spc, dpc, tpc, tcwd, tools, fpc,
          switchLost, brokenCwd, clobber>>

Init ==
  /\ lock = "none"
  /\ row = [w \in W |-> FALSE] /\ active = [w \in W |-> FALSE]
  /\ dir = [w \in W |-> FALSE]
  /\ cpc = [w \in W |-> "idle"] /\ spc = [w \in W |-> "idle"]
  /\ dpc = [w \in W |-> "idle"]
  /\ tpc = "idle" /\ tcwd = Root /\ tools = 0 /\ fpc = "idle"
  /\ switchLost = FALSE /\ brokenCwd = FALSE /\ clobber = FALSE

Ghosts == <<switchLost, brokenCwd, clobber>>
NoAct == [w \in W |-> FALSE]

CreateCheck(w) == cpc[w] = "idle"
  /\ (IF ~row[w] /\ ~dir[w] THEN cpc' = [cpc EXCEPT ![w] = "checked"]
                           ELSE cpc' = [cpc EXCEPT ![w] = "failed"])
  /\ UNCHANGED <<lock, row, active, dir, spc, dpc, tpc, tcwd, tools, fpc, Ghosts>>

CreateGitAdd(w) == cpc[w] = "checked"
  /\ (IF dir[w] THEN cpc' = [cpc EXCEPT ![w] = "failed"] /\ UNCHANGED dir
     ELSE dir' = [dir EXCEPT ![w] = TRUE] /\ cpc' = [cpc EXCEPT ![w] = "added"])
  /\ UNCHANGED <<lock, row, active, spc, dpc, tpc, tcwd, tools, fpc, Ghosts>>

CreateDeact(w) == cpc[w] = "added" /\ lock = "none" /\ lock' = w
  /\ active' = NoAct
  /\ cpc' = [cpc EXCEPT ![w] = "deact"]
  /\ UNCHANGED <<row, dir, spc, dpc, tpc, tcwd, tools, fpc, Ghosts>>

CreateInsert(w) == cpc[w] = "deact"
  /\ (IF row[w]
       THEN dir' = [dir EXCEPT ![w] = FALSE] /\ cpc' = [cpc EXCEPT ![w] = "failed"]
            /\ UNCHANGED <<lock, row, active>>
       ELSE row' = [row EXCEPT ![w] = TRUE] /\ active' = [active EXCEPT ![w] = TRUE]
            /\ cpc' = [cpc EXCEPT ![w] = "done"] /\ UNCHANGED dir)
  /\ lock' = "none"
  /\ UNCHANGED <<spc, dpc, tpc, tcwd, tools, fpc, Ghosts>>

SwitchGet(w) == spc[w] = "idle"
  /\ spc' = [spc EXCEPT ![w] = IF row[w] THEN "got" ELSE "failed"]
  /\ UNCHANGED <<lock, row, active, dir, cpc, dpc, tpc, tcwd, tools, fpc, Ghosts>>

\* WT-3 fix: re-read the row under the lock; a deleted row fails Switch.
SwitchDeact(w) == spc[w] = "got" /\ lock = "none"
  /\ (IF row[w]
       THEN lock' = w /\ active' = NoAct /\ spc' = [spc EXCEPT ![w] = "deact"]
       ELSE spc' = [spc EXCEPT ![w] = "failed"] /\ UNCHANGED <<lock, active>>)
  /\ UNCHANGED <<row, dir, cpc, dpc, tpc, tcwd, tools, fpc, Ghosts>>

\* UPDATE ... WHERE id = ? affects 0 rows if the row is gone; Switch still
\* returns nil (success).
SwitchActivate(w) == spc[w] = "deact"
  /\ active' = [active EXCEPT ![w] = row[w]]
  /\ spc' = [spc EXCEPT ![w] = "done"]
  /\ switchLost' = (switchLost \/ ~row[w])
  /\ lock' = "none"
  /\ UNCHANGED <<row, dir, cpc, dpc, tpc, tcwd, tools, fpc, brokenCwd, clobber>>

\* WT-2 fix: backend/worktree.go DeleteWorktree refuses the active worktree
\* of a session with a running turn (tpc # "idle" or more tools to come).
TurnRunning == tpc = "exec" \/ (tools > 0 /\ tools < MaxTools)
DeleteGet(w) == dpc[w] = "idle"
  /\ dpc' = [dpc EXCEPT ![w] = IF row[w] /\ ~(active[w] /\ TurnRunning)
                                THEN "got" ELSE "failed"]
  /\ UNCHANGED <<lock, row, active, dir, cpc, spc, tpc, tcwd, tools, fpc, Ghosts>>

DeleteDir(w) == dpc[w] = "removed" /\ dir' = [dir EXCEPT ![w] = FALSE]
  /\ dpc' = [dpc EXCEPT ![w] = "done"]
  /\ UNCHANGED <<lock, row, active, cpc, spc, tpc, tcwd, tools, fpc, Ghosts>>

DeleteRow(w) == dpc[w] = "got" /\ lock = "none"
  /\ row' = [row EXCEPT ![w] = FALSE] /\ active' = [active EXCEPT ![w] = FALSE]
  /\ dpc' = [dpc EXCEPT ![w] = "removed"]
  /\ UNCHANGED <<lock, dir, cpc, spc, tpc, tcwd, tools, fpc, Ghosts>>

ActiveSet == {w \in W : active[w] /\ row[w]}

ToolResolve == tpc = "idle" /\ tools < MaxTools
  /\ \/ \E w \in ActiveSet : tcwd' = w
     \/ ActiveSet = {} /\ tcwd' = Root
  /\ tpc' = "exec" /\ tools' = tools + 1
  /\ UNCHANGED <<lock, row, active, dir, cpc, spc, dpc, fpc, Ghosts>>

ToolExec == tpc = "exec"
  /\ brokenCwd' = (brokenCwd \/ (tcwd # Root /\ ~dir[tcwd]))
  /\ tpc' = "idle"
  /\ UNCHANGED <<lock, row, active, dir, cpc, spc, dpc, tcwd, tools, fpc, switchLost, clobber>>

\* WT-4 fix: backend/fork.go refuses an in-place fork while any turn runs.
ForkRestore == fpc = "idle" /\ ~TurnRunning /\ fpc' = "done"
  /\ clobber' = (clobber \/ (tpc = "exec" /\ tcwd = Root))
  /\ UNCHANGED <<lock, row, active, dir, cpc, spc, dpc, tpc, tcwd, tools, switchLost, brokenCwd>>

Next ==
  \/ \E w \in W : CreateCheck(w) \/ CreateGitAdd(w) \/ CreateDeact(w)
                  \/ CreateInsert(w) \/ SwitchGet(w) \/ SwitchDeact(w)
                  \/ SwitchActivate(w) \/ DeleteGet(w) \/ DeleteDir(w)
                  \/ DeleteRow(w)
  \/ ToolResolve \/ ToolExec \/ ForkRestore

Spec == Init /\ [][Next]_vars

TypeOK == lock \in W \cup {"none"} /\ tpc \in {"idle", "exec"} /\ tcwd \in W \cup {Root}

\* GetActive is LIMIT 1: the design assumes one active worktree per session.
AtMostOneActive == Cardinality(ActiveSet) <= 1
\* A tool never runs in a directory that has been removed.
ToolCwdExists == ~brokenCwd
\* Switch returning nil means the worktree is now active.
SwitchNotLost == ~switchLost
\* Restoring a snapshot into the workspace dir never happens under a live
\* tool call running there.
NoRestoreUnderTurn == ~clobber
\* Every DB row has its directory and vice versa once all ops have finished.
Quiet == /\ \A w \in W : cpc[w] \in {"idle", "done", "failed"}
                         /\ spc[w] \in {"idle", "done", "failed"}
                         /\ dpc[w] \in {"idle", "done", "failed"}
QuiescentRowDir == Quiet => \A w \in W : row[w] = dir[w]
====

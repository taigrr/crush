---------------------------- MODULE AgentQueue ----------------------------
(***************************************************************************)
(* As-is model of the per-session agent queue / cancel machinery for ONE  *)
(* session.  Each lock-protected region of the Go code is one atomic step. *)
(*                                                                         *)
(* Action -> Go code (internal/agent unless noted)                         *)
(*  Submit      backend/agent.go:63 BeginAccepted; queue.go:37-44          *)
(*  Entry       run.go:138-199 accepted path under sessionMu:             *)
(*              cancel-on-entry (147-175, Close + RunComplete),            *)
(*              busy -> enqueueCall (180-185), idle -> activeRequests.Set  *)
(*              (188-197).  Close -> endAccepted queue.go:64-76 (mark      *)
(*              cleared + signalIdle when count hits 0).                   *)
(*  InprocEntry run.go:200 enqueueIfActive (queue.go:134-143) or the       *)
(*              in-process registration run.go:391-395; used by the call   *)
(*              summarize.go:168-173 pops and runs WITHOUT Accepted.       *)
(*  SetRunning  run.go:211 setStopReason(running) + defer at 212-214.      *)
(*  ErrEarly    any `return nil, err` at run.go:227,279,284,296,360 that   *)
(*              happens after activeRequests.Set (193) but BEFORE the      *)
(*              RunComplete defer (run.go:422-455) is installed; deferred  *)
(*              releaseActiveOnce runs, no dispatchNextQueued.  The        *)
(*              backend fallback (backend/agent.go:runAgent) publishes an  *)
(*              errored RunComplete only for msg.RunID, i.e. only when the *)
(*              failing call came straight from SendMessage (direct).      *)
(*  InstallRC   run.go:422 (RunComplete defer installed).                  *)
(*  DrainStep   run.go:520 drainQueueForStep (queue.go:174-197) drops      *)
(*              mark-covered queued calls and publishes their RunComplete. *)
(*  Cancel-on-entry (AQ-4) and ErrEarly/ErrLate/SumFail (AQ-1) also hand  *)
(*              off to dispatchNextQueued (ldisp); for errors via          *)
(*              Run's fallback defer.                                      *)
(*  Finish      run.go:806/812/924/951 releaseActiveOnce then              *)
(*              dispatchNextQueued (normal, cancel, provider error).       *)
(*  ErrLate     `return nil, err` after the RunComplete defer and before a *)
(*              dispatch: run.go:801,830,839,877,915 (and 931 below).      *)
(*  SumStart    run.go shouldSummarize: the turn keeps its active slot     *)
(*              (AQ-3/AQ-5 fix) and calls the internal summarize.          *)
(*  SumSet      no-op kept for trace shape: summarize registers nothing.   *)
(*  SumFail     summarize error -> run.go:931 return nil, summarizeErr     *)
(*              (deferred clearActiveRequest summarize.go:52 + deferred    *)
(*              releaseActiveOnce + RunComplete defer; no dispatch).       *)
(*  SumEnd      summarize returns; queued prompts are left for Dispatch.   *)
(*  SumWait     unreachable since the AQ-3 fix (no inner Run).             *)
(*  SumRequeue  run.go:934-944 continuation (same call, same RunID,        *)
(*              acceptSeq as carried by the call: 0 unless it came from    *)
(*              the queue) appended under sessionMu.  Modelled as proc k.  *)
(*  SumRel      run.go:951 releaseActiveOnce (Del regardless of owner).    *)
(*  Dispatch    run.go:994-1100 dispatchNextQueued under sessionMu: mark   *)
(*              filter, empty -> clear mark if no accepted, else pop head, *)
(*              outerOwesRunComplete, BeginAccepted, recurse.              *)
(*  Exit        deferred finishStopReason (skipped if another turn is      *)
(*              active, AQ-6) + RunComplete                                *)
(*              defer when skipRunComplete is false.                       *)
(*  Cancel      queue.go:290-345 Cancel/cancelLocked; coordinator.go:1908. *)
(*  CancelAll   queue.go:440-450 cancelAndClearQueue (one pass of          *)
(*              CancelAll queue.go:452-502; coordinator.go:1912).          *)
(*  W*          queue.go:606-627 WaitForIdle, signalIdle 593-598.          *)
(*                                                                         *)
(* Abstracted away: DB/message writes, tool calls, OnComplete hooks        *)
(* (backend path has none), permission policies (all equal), /btw,         *)
(* PromoteNextQueuedToBTW, DropQueued, ClearQueue (same shape as           *)
(* CancelAll's clear), the "-summarize" activeRequests key, the            *)
(* ctx.Err()!=nil shutdown branch of dispatchNextQueued, every RunID is    *)
(* non-empty.  The outer frame's deferred stop_reason write after a        *)
(* recursive hand-off is dropped (same non-running value).  Summarize's    *)
(* inner Run is awaited only until the popped call is done or queued.      *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS Prompts, K, SumProc, MaxCancels, MaxErrs, EnableSum

Procs == Prompts \cup {K}
None == "none"
RID(x) == IF x = K THEN SumProc ELSE x

VARIABLES pc, seq, origQ, direct, released, queue, active, canceled,
          seqGen, cnt, mark, rc, stop, sumDone, waitFor, cancels, errs,
          subClk, inQAtCancel, badPoison, badQDrop, epoch, wpc, wep,
          badIdle, child, hp

vars == <<pc, seq, origQ, direct, released, queue, active, canceled,
          seqGen, cnt, mark, rc, stop, sumDone, waitFor, cancels, errs,
          subClk, inQAtCancel, badPoison, badQDrop, epoch, wpc, wep,
          badIdle, child, hp>>

Init ==
  /\ pc = [x \in Procs |-> "new"]
  /\ seq = [x \in Procs |-> 0]
  /\ origQ = [x \in Procs |-> 0]
  /\ direct = [x \in Procs |-> FALSE]
  /\ released = [x \in Procs |-> TRUE]
  /\ queue = <<>>
  /\ active = None
  /\ canceled = {}
  /\ seqGen = 0 /\ cnt = 0 /\ mark = 0
  /\ rc = [p \in Prompts |-> 0]
  /\ stop = "none"
  /\ sumDone = FALSE /\ waitFor = None
  /\ cancels = 0 /\ errs = 0
  /\ subClk = [x \in Procs |-> 0]
  /\ inQAtCancel = {}
  /\ badPoison = FALSE /\ badQDrop = FALSE
  /\ child = [x \in Procs |-> K]
  /\ hp = {}
  /\ epoch = 0 /\ wpc = "idle" /\ wep = 0 /\ badIdle = FALSE

Busy == active # None \/ cnt > 0
WorkStates == {"run", "pre", "stream", "sum1", "sum2", "sumreq", "sumrel"}

Covered(qs) == mark > 0 /\ (qs = 0 \/ qs <= mark)

\* rc increments for a set of dropped queue entries (all carry RunIDs).
\* A call carrying the coordinator's OnComplete hook (direct accepted calls,
\* and the summarize continuation which is appended without enqueueCall's
\* stripping, run.go:940) publishes into the coordinator's coalescing
\* buffer, emitted once (coordinator.go:735-744): tracked as membership in
\* hp.  Hook-less calls publish straight to the broker: counted in rc.
Hooked(x) == direct[x]
PubRC(x) == IF Hooked(x) THEN rc ELSE [rc EXCEPT ![RID(x)] = @ + 1]
PubHP(x) == IF Hooked(x) THEN hp \cup {RID(x)} ELSE hp
EHooked(e) == e.id = K /\ direct[K]
\* A dropped summary continuation (id K) publishes nothing: the turn that
\* queued it still owns its RunID and publishes on its own exit
\* (SessionAgentCall.summaryContinuation, queue.go publishCanceledQueueDrops).
DropRC(r, ids) == [p \in Prompts |-> r[p] + Cardinality({i \in ids : RID(queue[i].id) = p /\ queue[i].id # K})]
DropHP(h, ids) == h \cup {RID(queue[i].id) : i \in {j \in ids : EHooked(queue[j]) /\ ~queue[j].cont}}
RCount(p) == rc[p] + (IF p \in hp THEN 1 ELSE 0)

\* Ghost bookkeeping for a mark-drop of proc x.
MarkDropGhost(xs) ==
  /\ badPoison' = (badPoison \/ \E x \in xs : direct[x] /\ x \in Prompts /\ subClk[x] = cancels)
  /\ badQDrop' = (badQDrop \/ \E x \in xs : x \in inQAtCancel)

\* endAccepted (queue.go:64-76): returns new <<cnt, mark, epoch>>.
CloseCnt == cnt - 1
CloseMark == IF cnt <= 1 THEN 0 ELSE mark
CloseEpoch == IF cnt <= 1 THEN epoch + 1 ELSE epoch

\* releaseActiveOnce(x) (run.go:100-107): Del regardless of owner.
RelActive(x) ==
  IF released[x] THEN <<active, released, epoch>>
  ELSE <<None, [released EXCEPT ![x] = TRUE], epoch + 1>>

Submit(p) ==
  /\ p \in Prompts /\ pc[p] = "new"
  /\ seqGen' = seqGen + 1 /\ seq' = [seq EXCEPT ![p] = seqGen + 1]
  /\ cnt' = cnt + 1 /\ pc' = [pc EXCEPT ![p] = "acc"]
  /\ direct' = [direct EXCEPT ![p] = TRUE]
  /\ subClk' = [subClk EXCEPT ![p] = cancels]
  /\ UNCHANGED <<origQ, released, queue, active, canceled, mark, rc, stop,
                 sumDone, waitFor, cancels, errs, inQAtCancel, badPoison,
                 badQDrop, epoch, wpc, wep, badIdle, child, hp>>

Entry(x) ==
  /\ pc[x] = "acc"
  /\ cnt' = CloseCnt /\ mark' = CloseMark /\ epoch' = CloseEpoch
  /\ IF mark > 0 /\ seq[x] <= mark THEN
        \* Cancel-on-entry publishes its RunComplete, then hands off (AQ-4).
        /\ pc' = [pc EXCEPT ![x] = "ldisp"]
        /\ rc' = PubRC(x) /\ hp' = PubHP(x)
        /\ MarkDropGhost({x})
        /\ UNCHANGED <<queue, active, released>>
     ELSE IF active # None THEN
        /\ queue' = Append(queue, [id |-> x, qs |-> seq[x], cont |-> FALSE])
        /\ pc' = [pc EXCEPT ![x] = "queued"]
        /\ UNCHANGED <<rc, hp, active, released, badPoison, badQDrop>>
     ELSE
        /\ active' = x /\ released' = [released EXCEPT ![x] = FALSE]
        /\ pc' = [pc EXCEPT ![x] = "run"]
        /\ UNCHANGED <<queue, rc, hp, badPoison, badQDrop>>
  /\ UNCHANGED <<seq, origQ, direct, canceled, seqGen, stop, sumDone,
                 waitFor, cancels, errs, subClk, inQAtCancel, wpc, wep, badIdle, child>>

InprocEntry(x) ==
  /\ pc[x] = "inproc"
  /\ IF active # None THEN
        /\ queue' = Append(queue, [id |-> x, qs |-> origQ[x], cont |-> FALSE])
        /\ pc' = [pc EXCEPT ![x] = "queued"]
        /\ UNCHANGED <<active, released>>
     ELSE
        /\ active' = x /\ released' = [released EXCEPT ![x] = FALSE]
        /\ pc' = [pc EXCEPT ![x] = "run"]
        /\ UNCHANGED queue
  /\ UNCHANGED <<seq, origQ, direct, canceled, seqGen, cnt, mark, rc, stop,
                 sumDone, waitFor, cancels, errs, subClk, inQAtCancel,
                 badPoison, badQDrop, epoch, wpc, wep, badIdle, child, hp>>

SetRunning(x) ==
  /\ pc[x] = "run" /\ stop' = "running" /\ pc' = [pc EXCEPT ![x] = "pre"]
  /\ UNCHANGED <<seq, origQ, direct, released, queue, active, canceled,
                 seqGen, cnt, mark, rc, sumDone, waitFor, cancels, errs,
                 subClk, inQAtCancel, badPoison, badQDrop, epoch, wpc, wep, badIdle, child, hp>>

ErrEarly(x) ==
  /\ pc[x] = "pre" /\ errs < MaxErrs /\ errs' = errs + 1
  /\ LET r == RelActive(x) IN
       active' = r[1] /\ released' = r[2] /\ epoch' = r[3]
  /\ stop' = "done"
  \* AQ-2: Run's fallback defer publishes the turn's RunComplete first.
  /\ rc' = PubRC(x) /\ hp' = PubHP(x)
  /\ pc' = [pc EXCEPT ![x] = "ldisp"]
  /\ UNCHANGED <<seq, origQ, direct, queue, canceled, seqGen, cnt, mark,
                 sumDone, waitFor, cancels, subClk, inQAtCancel, badPoison,
                 badQDrop, wpc, wep, badIdle, child>>

InstallRC(x) ==
  /\ pc[x] = "pre" /\ pc' = [pc EXCEPT ![x] = "stream"]
  /\ UNCHANGED <<seq, origQ, direct, released, queue, active, canceled,
                 seqGen, cnt, mark, rc, stop, sumDone, waitFor, cancels, errs,
                 subClk, inQAtCancel, badPoison, badQDrop, epoch, wpc, wep, badIdle, child, hp>>

DrainStep(x) ==
  /\ pc[x] = "stream"
  /\ LET drop == {i \in 1..Len(queue) : Covered(queue[i].qs)}
         keepIdx == {i \in 1..Len(queue) : i \notin drop}
     IN /\ drop # {}
        /\ rc' = DropRC(rc, drop) /\ hp' = DropHP(hp, drop)
        /\ MarkDropGhost({queue[i].id : i \in drop})
        /\ queue' = SelectSeq(queue, LAMBDA e : ~Covered(e.qs))
        /\ pc' = [y \in Procs |-> IF \E i \in drop : queue[i].id = y THEN "done" ELSE pc[y]]
  /\ UNCHANGED <<seq, origQ, direct, released, active, canceled, seqGen, cnt,
                 mark, stop, sumDone, waitFor, cancels, errs, subClk,
                 inQAtCancel, epoch, wpc, wep, badIdle, child>>

Finish(x) ==
  /\ pc[x] = "stream"
  /\ LET r == RelActive(x) IN
       active' = r[1] /\ released' = r[2] /\ epoch' = r[3]
  /\ pc' = [pc EXCEPT ![x] = "disp"]
  /\ UNCHANGED <<seq, origQ, direct, queue, canceled, seqGen, cnt, mark, rc,
                 stop, sumDone, waitFor, cancels, errs, subClk, inQAtCancel,
                 badPoison, badQDrop, wpc, wep, badIdle, child, hp>>

ErrLate(x) ==
  /\ pc[x] = "stream" /\ errs < MaxErrs /\ errs' = errs + 1
  /\ LET r == RelActive(x) IN
       active' = r[1] /\ released' = r[2] /\ epoch' = r[3]
  /\ rc' = PubRC(x) /\ hp' = PubHP(x) /\ stop' = "done"
  /\ pc' = [pc EXCEPT ![x] = "ldisp"]
  /\ UNCHANGED <<seq, origQ, direct, queue, canceled, seqGen, cnt, mark,
                 sumDone, waitFor, cancels, subClk, inQAtCancel, badPoison,
                 badQDrop, wpc, wep, badIdle, child>>

SumStart(x) ==
  /\ EnableSum /\ x = SumProc /\ pc[x] = "stream" /\ ~sumDone
  /\ sumDone' = TRUE
  /\ pc' = [pc EXCEPT ![x] = "sum1"]
  /\ UNCHANGED <<seq, origQ, direct, released, queue, active, canceled, seqGen, cnt,
                 mark, rc, stop, waitFor, cancels, errs, subClk, inQAtCancel,
                 badPoison, badQDrop, epoch, wpc, wep, badIdle, child, hp>>

SumSet(x) ==
  /\ pc[x] = "sum1" /\ active' = x /\ pc' = [pc EXCEPT ![x] = "sum2"]
  /\ UNCHANGED <<seq, origQ, direct, released, queue, canceled, seqGen, cnt,
                 mark, rc, stop, sumDone, waitFor, cancels, errs, subClk,
                 inQAtCancel, badPoison, badQDrop, epoch, wpc, wep, badIdle, child, hp>>

\* Summarize fails (genCtx canceled, or error): deferred clearActiveRequest
\* (if Set happened), then Run's deferred releaseActiveOnce and RunComplete.
SumFail(x) ==
  /\ pc[x] \in {"sum1", "sum2"} /\ (x \in canceled \/ errs < MaxErrs)
  /\ errs' = IF x \in canceled THEN errs ELSE errs + 1
  /\ active' = None /\ released' = [released EXCEPT ![x] = TRUE]
  /\ epoch' = epoch + 1
  /\ rc' = PubRC(x) /\ hp' = PubHP(x) /\ stop' = "done"
  /\ pc' = [pc EXCEPT ![x] = "ldisp"]
  /\ UNCHANGED <<seq, origQ, direct, queue, canceled, seqGen, cnt, mark,
                 sumDone, waitFor, cancels, subClk, inQAtCancel, badPoison,
                 badQDrop, wpc, wep, badIdle, child>>

SumEnd(x) ==
  /\ pc[x] = "sum2" /\ x \notin canceled
  /\ pc' = [pc EXCEPT ![x] = "sumreq"]
  /\ UNCHANGED <<seq, origQ, direct, released, queue, active, canceled, seqGen,
                 cnt, mark, rc, stop, sumDone, waitFor, cancels, errs, subClk,
                 inQAtCancel, badPoison, badQDrop, epoch, wpc, wep, badIdle,
                 child, hp>>

SumWait(x) ==
  /\ pc[x] = "sumwait" /\ pc[waitFor] \in {"done", "queued"}
  /\ pc' = [pc EXCEPT ![x] = "sumreq"]
  /\ UNCHANGED <<seq, origQ, direct, released, queue, active, canceled,
                 seqGen, cnt, mark, rc, stop, sumDone, waitFor, cancels, errs,
                 subClk, inQAtCancel, badPoison, badQDrop, epoch, wpc, wep, badIdle, child, hp>>

SumRequeue(x) ==
  /\ pc[x] = "sumreq"
  /\ \/ /\ pc[K] = "new"
        /\ queue' = Append(queue, [id |-> K, qs |-> origQ[x], cont |-> TRUE])
        /\ pc' = [pc EXCEPT ![x] = "sumrel", ![K] = "queued"]
        /\ direct' = [direct EXCEPT ![K] = direct[x]]
     \/ /\ pc' = [pc EXCEPT ![x] = "sumrel"]
        /\ UNCHANGED <<queue, direct>>
  /\ UNCHANGED <<seq, origQ, released, active, canceled, seqGen, cnt,
                 mark, rc, stop, sumDone, waitFor, cancels, errs, subClk,
                 inQAtCancel, badPoison, badQDrop, epoch, wpc, wep, badIdle, child, hp>>

SumRel(x) ==
  /\ pc[x] = "sumrel"
  /\ LET r == RelActive(x) IN
       active' = r[1] /\ released' = r[2] /\ epoch' = r[3]
  /\ pc' = [pc EXCEPT ![x] = "disp"]
  /\ UNCHANGED <<seq, origQ, direct, queue, canceled, seqGen, cnt, mark, rc,
                 stop, sumDone, waitFor, cancels, errs, subClk, inQAtCancel,
                 badPoison, badQDrop, wpc, wep, badIdle, child, hp>>

Dispatch(x) ==
  /\ pc[x] \in {"disp", "ldisp"}
  /\ LET dropIdx == {i \in 1..Len(queue) : Covered(queue[i].qs)}
         fq == SelectSeq(queue, LAMBDA e : ~Covered(e.qs))
         rc1 == DropRC(rc, dropIdx)
         hp1 == DropHP(hp, dropIdx)
         dropIds == {queue[i].id : i \in dropIdx}
     IN
     /\ MarkDropGhost(dropIds)
     /\ IF fq = <<>> THEN
          /\ queue' = <<>>
          /\ mark' = IF cnt = 0 THEN 0 ELSE mark
          \* disp: the RunComplete defer publishes; ldisp: already published.
          /\ rc' = IF pc[x] = "disp" THEN (IF Hooked(x) THEN rc1 ELSE [rc1 EXCEPT ![RID(x)] = @ + 1]) ELSE rc1
          /\ hp' = IF pc[x] = "disp" /\ Hooked(x) THEN hp1 \cup {RID(x)} ELSE hp1
          /\ pc' = [y \in Procs |-> IF y = x THEN "exit"
                                    ELSE IF y \in dropIds THEN "done" ELSE pc[y]]
          /\ UNCHANGED <<seq, seqGen, cnt, origQ, direct, child, inQAtCancel>>
        ELSE
          LET h == Head(fq).id
              owes == pc[x] # "ldisp" /\ ~\E i \in 1..Len(fq) : RID(fq[i].id) = RID(x)
          IN
          /\ queue' = Tail(fq)
          /\ seqGen' = seqGen + 1 /\ seq' = [seq EXCEPT ![h] = seqGen + 1]
          /\ cnt' = cnt + 1
          /\ origQ' = [origQ EXCEPT ![h] = Head(fq).qs]
          /\ direct' = [direct EXCEPT ![h] = (h = K /\ direct[K])]
          /\ inQAtCancel' = inQAtCancel \ {h}
          /\ rc' = IF owes /\ ~Hooked(x) THEN [rc1 EXCEPT ![RID(x)] = @ + 1] ELSE rc1
          /\ hp' = IF owes /\ Hooked(x) THEN hp1 \cup {RID(x)} ELSE hp1
          /\ pc' = [y \in Procs |-> IF y = x THEN "tail"
                                    ELSE IF y = h THEN "acc"
                                    ELSE IF y \in dropIds THEN "done" ELSE pc[y]]
          /\ child' = [child EXCEPT ![x] = h]
          /\ UNCHANGED mark
  /\ UNCHANGED <<released, active, canceled, stop, sumDone, waitFor, cancels,
                 errs, subClk, epoch, wpc, wep, badIdle>>

Exit(x) ==
  /\ pc[x] = "exit" /\ pc' = [pc EXCEPT ![x] = "done"]
  \* AQ-6: finishStopReason skips the write once another turn is active.
  /\ stop' = IF active = None THEN "done" ELSE stop
  /\ UNCHANGED <<seq, origQ, direct, released, queue, active, canceled,
                 seqGen, cnt, mark, rc, sumDone, waitFor, cancels, errs,
                 subClk, inQAtCancel, badPoison, badQDrop, epoch, wpc, wep, badIdle, child, hp>>

\* The outer frame's deferred setStopReason (run.go:212-214) fires once the
\* recursive Run it handed off to has returned.
TailExit(x) ==
  /\ pc[x] = "tail" /\ pc[child[x]] = "done"
  /\ stop' = IF active = None THEN "done" ELSE stop
  /\ pc' = [pc EXCEPT ![x] = "done"]
  /\ UNCHANGED <<seq, origQ, direct, released, queue, active, canceled,
                 seqGen, cnt, mark, rc, sumDone, waitFor, cancels, errs,
                 subClk, inQAtCancel, badPoison, badQDrop, epoch, wpc, wep,
                 badIdle, child, hp>>

QIds == {queue[i].id : i \in 1..Len(queue)}

Cancel ==
  /\ cancels < MaxCancels /\ cancels' = cancels + 1
  /\ canceled' = IF active # None THEN canceled \cup {active} ELSE canceled
  /\ mark' = IF cnt > 0 THEN IF seqGen > mark THEN seqGen ELSE mark ELSE mark
  /\ inQAtCancel' = inQAtCancel \cup QIds
  /\ UNCHANGED <<pc, seq, origQ, direct, released, queue, active, seqGen,
                 cnt, rc, stop, sumDone, waitFor, errs, subClk, badPoison,
                 badQDrop, epoch, wpc, wep, badIdle, child, hp>>

CancelAll ==
  /\ cancels < MaxCancels /\ cancels' = cancels + 1 /\ Busy
  /\ canceled' = IF active # None THEN canceled \cup {active} ELSE canceled
  /\ mark' = IF cnt > 0 THEN IF seqGen > mark THEN seqGen ELSE mark ELSE mark
  /\ rc' = DropRC(rc, 1..Len(queue)) /\ hp' = DropHP(hp, 1..Len(queue))
  /\ pc' = [y \in Procs |-> IF y \in QIds THEN "done" ELSE pc[y]]
  /\ queue' = <<>>
  /\ UNCHANGED <<seq, origQ, direct, released, active, seqGen, cnt, stop,
                 sumDone, waitFor, errs, subClk, inQAtCancel, badPoison,
                 badQDrop, epoch, wpc, wep, badIdle, child>>

WCap == wpc \in {"idle", "cap"} /\ wpc' = "chk" /\ wep' = epoch
        /\ UNCHANGED <<pc, seq, origQ, direct, released, queue, active,
                       canceled, seqGen, cnt, mark, rc, stop, sumDone, waitFor,
                       cancels, errs, subClk, inQAtCancel, badPoison, badQDrop,
                       epoch, badIdle, child, hp>>
WChk == wpc = "chk"
        /\ wpc' = (IF Busy THEN "wait" ELSE "done")
        /\ badIdle' = (badIdle \/ (~Busy /\ \E x \in Procs : pc[x] \in WorkStates))
        /\ UNCHANGED <<pc, seq, origQ, direct, released, queue, active,
                       canceled, seqGen, cnt, mark, rc, stop, sumDone, waitFor,
                       cancels, errs, subClk, inQAtCancel, badPoison, badQDrop,
                       epoch, wep, child, hp>>
WWake == wpc = "wait" /\ epoch # wep /\ wpc' = "cap"
        /\ UNCHANGED <<pc, seq, origQ, direct, released, queue, active,
                       canceled, seqGen, cnt, mark, rc, stop, sumDone, waitFor,
                       cancels, errs, subClk, inQAtCancel, badPoison, badQDrop,
                       epoch, wep, badIdle, child, hp>>

Next ==
  \/ \E x \in Procs :
       \/ Submit(x) \/ Entry(x) \/ InprocEntry(x) \/ SetRunning(x)
       \/ ErrEarly(x) \/ InstallRC(x) \/ DrainStep(x) \/ Finish(x)
       \/ ErrLate(x) \/ SumStart(x) \/ SumSet(x) \/ SumFail(x) \/ SumEnd(x)
       \/ SumWait(x) \/ SumRequeue(x) \/ SumRel(x) \/ Dispatch(x) \/ Exit(x) \/ TailExit(x)
  \/ Cancel \/ CancelAll \/ WCap \/ WChk \/ WWake

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
Quiescent == \A x \in Procs : pc[x] \in {"new", "done", "queued"}
AllDone == \A x \in Procs : pc[x] \in {"new", "done"}

\* publishRunComplete doc (run.go:56-64): exactly one terminal event per RunID.
AtMostOneRunComplete == \A p \in Prompts : RCount(p) <= 1
RunCompleteAtRest == AllDone => \A p \in Prompts : pc[p] = "done" => RCount(p) = 1
\* enqueueIfActive / dispatchNextQueued docs: no prompt sits in an idle queue.
NoStrandedQueue == Quiescent => queue = <<>>
\* canceledBySeq doc: a prompt accepted after a cancel is never poisoned.
NoPoison == ~badPoison
\* Cancel doc (queue.go:293-302): already-queued follow-ups are left in place.
CancelKeepsQueued == ~badQDrop
\* stop_reason: never left at running once the session is at rest.
StopNotRunningAtRest == Quiescent => stop # "running"
\* AGENTS.md: running while a turn is in flight.
StopRunningWhileStreaming == (\E x \in Procs : pc[x] = "stream") => stop = "running"
\* One active turn per session (Run's queue-vs-become-active contract).
OneTurn == Cardinality({x \in Procs : pc[x] \in WorkStates}) <= 1
\* WaitForIdle (queue.go:600-627): never sleeps through an idle signal.
NoLostWakeup == (wpc = "wait" /\ ~Busy) => epoch # wep
\* WaitForIdle only returns when no turn is in progress.
IdleMeansIdle == ~badIdle
=============================================================================

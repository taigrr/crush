---- MODULE DeviceBridge ----
\* Device bridge request lifecycle, revocation and shutdown, as-is.
\* Complements DeviceStream (stream credit/ring); covers bridged API
\* requests of one device, the idempotency cache, inflight slots,
\* revocation (closeDevice) and bridge stop.
\*
\* Action map (paths relative to internal/):
\*   Arrive(r)      onAPI device() active check,
\*                  server/devicebridge.go:493-496,237-252
\*   Acquire(r)     acquire, server/devicebridge.go:266-274,508-513
\*   Work(r)        work/workLocked (born-cancelled ctx when revoked),
\*                  server/devicebridge.go:210-233,514
\*   Spawn(r)       spawn (refused once stopped),
\*                  server/devicebridge.go:137-145,515-535
\*   Begin(r)       execute -> idem.begin leader/follower/replay,
\*                  server/devicebridge.go:790-814, server/deviceidem.go:57-92
\*   HStart(r)      execute inner spawn of ServeHTTP (or forget on refusal
\*                  or dead ctx),
\*                  server/devicebridge.go:831-850
\*   HDone(r)       handler returns -> idem.finish(ok = ctx.Err()==nil),
\*                  server/devicebridge.go:837-845, server/deviceidem.go:130-140
\*   Answer(r)      execute select / awaitReplay select,
\*                  server/devicebridge.go:851-860,865-885
\*   Check(r)       ctx.Err()==nil && active(d), server/devicebridge.go:524
\*   Send(r)        b.reply, server/devicebridge.go:525
\*   Finish(r)      <-done, release slot, wg done,
\*                  server/devicebridge.go:518-519,528-529
\*   RegRevoke      registry marks device revoked (pairing.go reg.Watch)
\*   Notice         revoked -> control(controlRevoked) under answerMu,
\*                  server/devicebridge.go:1119-1126, server/pairing.go:126-136
\*   CloseDevice    closeDevice: cancel device work, idem.forget,
\*                  server/devicebridge.go:978-993
\*   Unsub/SetStopped/Cancel/Wait  stop, server/devicebridge.go:198-207
\*
\* Abstracted: streams (DeviceStream), forwarding to other members
\* (onFwd/forward; treated as local), timers fire nondeterministically,
\* request parsing/authorization, TTL/eviction (only touch done entries),
\* reauth/membersChanged/attentionLoop (spawned fire-and-forget work).
\* All requests share one idempotency key and fingerprint.
EXTENDS Integers, FiniteSets

CONSTANTS Reqs, MaxInflight

VARIABLES pc, ctxBorn, hnd, entry, inflight, tasks,
          revoked, noticed, closed, stopPhase, bctx,
          okRuns, dupRun, deadStart, lateReply

vars == <<pc, ctxBorn, hnd, entry, inflight, tasks, revoked, noticed,
          closed, stopPhase, bctx, okRuns, dupRun, deadStart, lateReply>>

PCs == {"idle", "arrived", "acq", "work", "route", "leader", "follower",
        "answer", "check", "send", "finish", "done"}

Init == /\ pc = [r \in Reqs |-> "idle"]
        /\ ctxBorn = [r \in Reqs |-> FALSE]
        /\ hnd = [r \in Reqs |-> "none"]
        /\ entry = "none"
        /\ inflight = 0 /\ tasks = {}
        /\ revoked = FALSE /\ noticed = FALSE /\ closed = FALSE
        /\ stopPhase = "run" /\ bctx = FALSE
        /\ okRuns = 0 /\ dupRun = FALSE /\ deadStart = FALSE
        /\ lateReply = FALSE

\* ctx.Err() of r's work context.
Dead(r) == ctxBorn[r] \/ closed \/ bctx

Go(r, l) == pc' = [pc EXCEPT ![r] = l]

Arrive(r) == /\ pc[r] = "idle" /\ stopPhase = "run"
             /\ IF revoked THEN Go(r, "done") ELSE Go(r, "arrived")
             /\ UNCHANGED <<ctxBorn, hnd, entry, inflight, tasks, revoked,
                  noticed, closed, stopPhase, bctx, okRuns, dupRun,
                  deadStart, lateReply>>

Acquire(r) == /\ pc[r] = "arrived"
              /\ IF inflight < MaxInflight
                 THEN Go(r, "work") /\ inflight' = inflight + 1
                 ELSE Go(r, "done") /\ UNCHANGED inflight
              /\ UNCHANGED <<ctxBorn, hnd, entry, tasks, revoked, noticed,
                   closed, stopPhase, bctx, okRuns, dupRun, deadStart,
                   lateReply>>

Work(r) == /\ pc[r] = "work"
           /\ ctxBorn' = [ctxBorn EXCEPT ![r] = revoked \/ bctx]
           /\ Go(r, "acq")
           /\ UNCHANGED <<hnd, entry, inflight, tasks, revoked, noticed,
                closed, stopPhase, bctx, okRuns, dupRun, deadStart, lateReply>>

Spawn(r) == /\ pc[r] = "acq"
            /\ IF stopPhase \in {"run", "unsub"}
               THEN Go(r, "route") /\ tasks' = tasks \cup {r}
                    /\ UNCHANGED inflight
               ELSE Go(r, "done") /\ inflight' = inflight - 1
                    /\ UNCHANGED tasks
            /\ UNCHANGED <<ctxBorn, hnd, entry, revoked, noticed, closed,
                 stopPhase, bctx, okRuns, dupRun, deadStart, lateReply>>

Begin(r) == /\ pc[r] = "route"
            /\ CASE entry = "none" -> Go(r, "leader") /\ entry' = "running"
                 [] entry = "running" -> Go(r, "follower") /\ UNCHANGED entry
                 [] entry = "ok" -> Go(r, "check") /\ UNCHANGED entry
            /\ UNCHANGED <<ctxBorn, hnd, inflight, tasks, revoked, noticed,
                 closed, stopPhase, bctx, okRuns, dupRun, deadStart, lateReply>>

\* DB-2 fix: execute checks ctx.Err() before spawning the handler and
\* forgets the key instead of running it with a dead context.
HStart(r) == /\ pc[r] = "leader"
             /\ IF stopPhase \in {"run", "unsub"} /\ ~Dead(r)
                THEN /\ hnd' = [hnd EXCEPT ![r] = "running"]
                     /\ Go(r, "answer")
                     /\ dupRun' = (dupRun \/ (okRuns > 0 /\ ~Dead(r)))
                     /\ deadStart' = (deadStart \/ Dead(r))
                     /\ UNCHANGED entry
                ELSE /\ entry' = "none"   \* forget(): finish(ok=false)
                     /\ Go(r, "check")
                     /\ UNCHANGED <<hnd, dupRun, deadStart>>
             /\ UNCHANGED <<ctxBorn, inflight, tasks, revoked, noticed,
                  closed, stopPhase, bctx, okRuns, lateReply>>

\* finish deletes the key on ok=false only if it is still the same entry;
\* a forget() in between already removed it.
HDone(r) == /\ hnd[r] = "running"
            /\ hnd' = [hnd EXCEPT ![r] = "done"]
            /\ IF Dead(r)
               THEN /\ entry' = (IF entry = "running" THEN "none" ELSE entry)
                    /\ UNCHANGED okRuns
               ELSE /\ entry' = (IF entry = "running" THEN "ok" ELSE entry)
                    /\ okRuns' = okRuns + 1
            /\ UNCHANGED <<pc, ctxBorn, inflight, tasks, revoked, noticed,
                 closed, stopPhase, bctx, dupRun, deadStart, lateReply>>

\* Leader: result, timer or ctx.Done. Follower: e.done, timer or ctx.Done.
Answer(r) == /\ \/ pc[r] = "answer"
                \/ pc[r] = "follower"
             /\ Go(r, "check")
             /\ UNCHANGED <<ctxBorn, hnd, entry, inflight, tasks, revoked,
                  noticed, closed, stopPhase, bctx, okRuns, dupRun,
                  deadStart, lateReply>>

Check(r) == /\ pc[r] = "check"
            /\ IF ~Dead(r) /\ ~revoked THEN Go(r, "send") ELSE Go(r, "finish")
            /\ UNCHANGED <<ctxBorn, hnd, entry, inflight, tasks, revoked,
                 noticed, closed, stopPhase, bctx, okRuns, dupRun,
                 deadStart, lateReply>>

Send(r) == /\ pc[r] = "send"
           /\ lateReply' = (lateReply \/ noticed)
           /\ Go(r, "finish")
           /\ UNCHANGED <<ctxBorn, hnd, entry, inflight, tasks, revoked,
                noticed, closed, stopPhase, bctx, okRuns, dupRun, deadStart>>

Finish(r) == /\ pc[r] = "finish" /\ hnd[r] # "running"
             /\ Go(r, "done")
             /\ inflight' = inflight - 1
             /\ tasks' = tasks \ {r}
             /\ UNCHANGED <<ctxBorn, hnd, entry, revoked, noticed, closed,
                  stopPhase, bctx, okRuns, dupRun, deadStart, lateReply>>

RegRevoke == /\ ~revoked /\ revoked' = TRUE
             /\ UNCHANGED <<pc, ctxBorn, hnd, entry, inflight, tasks, noticed,
                  closed, stopPhase, bctx, okRuns, dupRun, deadStart, lateReply>>

\* DB-1 fix: revoked takes answerMu exclusively; a reply holds it shared
\* from Check through Send, so the notice waits for in-flight replies.
Notice == /\ revoked /\ ~noticed /\ \A r \in Reqs : pc[r] # "send"
          /\ noticed' = TRUE
          /\ UNCHANGED <<pc, ctxBorn, hnd, entry, inflight, tasks, revoked,
               closed, stopPhase, bctx, okRuns, dupRun, deadStart, lateReply>>

CloseDevice == /\ noticed /\ ~closed /\ closed' = TRUE
               /\ entry' = "none"   \* idem.forget
               /\ UNCHANGED <<pc, ctxBorn, hnd, inflight, tasks, revoked,
                    noticed, stopPhase, bctx, okRuns, dupRun, deadStart,
                    lateReply>>

StopStep == /\ \/ stopPhase = "run" /\ stopPhase' = "unsub"
                   /\ UNCHANGED bctx
               \/ stopPhase = "unsub" /\ stopPhase' = "stopped"
                   /\ UNCHANGED bctx
               \/ stopPhase = "stopped" /\ stopPhase' = "cancel"
                   /\ bctx' = TRUE
               \/ stopPhase = "cancel" /\ tasks = {} /\ stopPhase' = "done"
                   /\ UNCHANGED bctx
            /\ UNCHANGED <<pc, ctxBorn, hnd, entry, inflight, tasks, revoked,
                 noticed, closed, okRuns, dupRun, deadStart, lateReply>>

Next == \/ \E r \in Reqs : Arrive(r) \/ Acquire(r) \/ Work(r) \/ Spawn(r)
             \/ Begin(r) \/ HStart(r) \/ HDone(r) \/ Answer(r) \/ Check(r)
             \/ Send(r) \/ Finish(r)
        \/ RegRevoke \/ Notice \/ CloseDevice \/ StopStep

Spec == Init /\ [][Next]_vars /\ WF_vars(Next)

TypeOK == /\ pc \in [Reqs -> PCs]
          /\ entry \in {"none", "running", "ok"}
          /\ inflight \in 0..MaxInflight /\ tasks \subseteq Reqs

\* Slots are held exactly by requests between Acquire and Finish.
SlotsAccounted ==
  inflight = Cardinality({r \in Reqs :
               pc[r] \in {"work", "acq", "route", "leader", "follower",
                          "answer", "check", "send", "finish"}})

\* stop() returns only after every spawned request and handler finished.
StopJoins == stopPhase = "done" =>
               tasks = {} /\ \A r \in Reqs : hnd[r] # "running"

\* deviceidem.go:27-29: a retry does not repeat a completed action.
NoRepeat == ~dupRun

\* devicebridge.go:521 "A device revoked while the request ran gets no
\* answer"; pairing.go:127 "the bridge already refuses it".
NoReplyAfterRevokeNotice == ~lateReply
NoHandlerForRevoked == ~deadStart

\* Every request ends and stop completes once begun.
AllDone == <>(\A r \in Reqs : pc[r] \in {"idle", "done"})
====

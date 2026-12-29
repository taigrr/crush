# TLA+ models of Crush

Finite TLA+ models of Crush's concurrent subsystems, written against the code
as it is today. Each `.tla` file starts with a comment that maps every action
to the Go code it models and lists what was abstracted away.

A passing check holds only for the small constants in its `.cfg`. It is not a
proof that the Go code is correct.

## Running

```sh
task test:tla
```

`check.sh` installs the goat checker (`github.com/taigrr/goat`, TLC
compatible), runs every `.cfg`, and compares the result with the
`\* expect:` header of that config. A config whose name differs from its
module names the module with `\* spec:`.

Configs that reproduce a defect in the current code expect a violation
(`safety`, `liveness`). When the Go fix lands, update the model to match the
fixed code and change the expectation to `ok`.

## Models

| Module | Subsystem |
|---|---|
| `TurnAdmission` | Turn admission: in-process vs accepted `Run` registration |
| `AgentQueue` | Agent queue, accept sequences, cancel marks, summarize, RunComplete |
| `PermissionRequest` | Permission requests, grants, per-session lock, cancel |
| `ShellJobs` | Background shell jobs, kill, completion notices |
| `PubSubBroker` | Event broker fan-in and SSE delivery |
| `ReplicaOwnership` | Cluster single-owner replication and `session move` |
| `ScheduleFire`, `ScheduleWake` | Loop/cron firing, workspace sleep/wake |
| `SwarmDelivery`, `SwarmQueueCancel` | Swarm delivery, dedupe, session control |
| `LifecycleLSP`, `LifecycleMCP`, `LifecycleHooks` | LSP/MCP client lifecycle, hook runner |

## Findings

Violations found against the current code. None has been confirmed with a Go
test yet. Confidence comes from re-reading the code along each trace.

| ID | Spec/cfg | Invariant | Summary | Go | Confidence |
|---|---|---|---|---|---|
| TURN-1 | TurnAdmission | SingleTurn, RunningIsRegistered | In-process Run checks busy under dispatchMu but registers activeRequests later without lock; two turns stream, cancel misses one | agent/queue.go:133, agent/run.go:390-396 | fixed in PR #186 (reproduced: TestRun_InProcessAdmissionIsAtomic) |
| PERM-1 | PermissionRequest | GrantsTrusted | GrantPersistent stores grant using client-supplied SessionID/Tool/Path, not server request | permission/permission.go:328-335, backend/permission.go:21-36 | by design: hardening only (any client that can grant can also enable yolo) |
| PERM-2 | PermissionRequestHonest | OutcomeMatchesResolution | Grant wins Take but waiter picks ctx.Done; client told granted, persistent grant stored, tool not run | permission.go:448-459, question/question.go:163-171 | real, low |
| PERM-3 | PermissionRequestLive | CancelUnblocks | per-session mu.Lock not ctx-aware; cancelled request blocks forever behind pending sibling | permission.go:384-386 | real |
| JOB-1 | ShellJobs | ReportedAtMostOnce | natural exit then job_kill: kill reports "terminated" and watcher also sends finished notice | shell/background.go:166,197-209; tools/bash.go:228-232 | real |
| JOB-2 | ShellJobs | SuppressOnlyIfKilled | kill between ExecStream return and killed computation marks natural exit as killed, notice dropped | shell/background.go:163-166 | real, narrow |
| JOB-3 | ShellJobs | NoLostNotice | notice dropped when workspace detached/closing; no retry or wake | tools/bash.go:233, backend/backend.go:420-424, backend/agent.go:46,66 | real |
| REP-1 | ReplicaOwnership | AtMostOneOwner | Import clears owner on target before source releases: transient dual-owner window | backend/transfer.go:185-204,322-359 | real, transient |
| REP-2 | ReplicaOwnership_QuiescentOneOwner | QuiescentOneOwner | TransferSend error/crash after target import leaves both nodes owning permanently | backend/transfer.go:187-190, cluster.go:370-379 | real |
| REP-3 | ReplicaOwnership_MoveKeepsWrites | MoveKeepsWrites | prompt during move writes on source after export; lost on target | backend/transfer.go:85-92 | likely |
| REP-4 | ReplicaOwnership_ReplicaNoRegress | ReplicaNoRegress | Apply upserts without version compare; target's older row overwrites source | replica/replica.go:322-350 | real given REP-3 |
| REP-5 | ReplicaOwnership_ReplicaOnlyFromOwner | ReplicaOnlyFromOwner | stale in-flight batch from old owner applied after move | replica/replica.go:246-248,324-338 | likely, narrow |
| PS-1 | PubSubBroker | RunCompleteAfterFinalMessage | messages and run-completions fan-ins race; RunComplete can reach SSE before final message | app/app.go:552-635, server/proto.go:460-482 | real |
| PS-2 | PubSubBrokerDelivery | MustDeliverRunComplete | PublishMustDeliver drops after 50ms on full buffer; ctx abort skips remaining subscribers uncounted | pubsub/broker.go:222-233 | real, partly documented |
| PS-3 | (latent, not modelled) | - | Shutdown done check+close not atomic; double Shutdown panics | pubsub/broker.go:86-91 | latent |
| SW-1 | SwarmDelivery / SwarmDeliveryFailed | AtMostOnce, FailedImpliesNotDelivered | no idempotency key on remote swarm send; timeout+retry double-delivers; error reported yet delivered (address=new archives a live session) | cluster/mesh.go:247,684; backend/cluster.go:260; tools/swarm.go:315 | real |
| SW-2 | SwarmDeliveryOwner | NoReplicaWrite | resurrectTargetSession Unarchives without ownership check after lookup/move race | backend/swarm.go:339,385-394; backend/agent.go:42 | likely |
| SW-3 | SwarmDeliverySpoof | NoSpoof | local path keeps caller sender fields when identity lookup misses | backend/swarm.go:327-333 | low |
| SW-4 | SwarmQueueCancelFold | QueueModeNotFolded | queue-mode swarm messages (no RunID) are folded mid-turn like btw, contrary to docs | agent/queue.go:187; backend/swarm.go:349-356 | real (doc/code mismatch) |
| SW-5 | SwarmQueueCancel | CancelDropsQueued | session cancel documented to drop queued prompts but calls Cancel, not ClearQueue | backend/session_control.go:68-69,135; agent/queue.go:307-316 | real (doc/code mismatch) |
| LSP-1 | LifecycleLSP_AtMostOneLive | AtMostOneLive, NoLeakedClient | concurrent startServer: check sees new client as Stopped before state=Starting; two servers, one leaked | lsp/manager.go:193-233 | real |
| LSP-2 | LifecycleLSP_MapClientAlive | MapClientAlive | lsp_restart during WaitForServerReady; startServer sets Ready on closed client; InitFail Del deletes others' client | lsp/manager.go:241,249; lsp/client.go:220-240 | likely |
| MCP-1 | LifecycleMCP | NoLeakedSession | initClient sessions.Set overwrites live session without Close, no renewLock | agent/tools/mcp/init.go:299-358,499-503 | real |
| HOOK-1 | LifecycleHooksFailOpen | TimedOutDenyBlocks | timed-out deny hook fails open | hooks/runner.go:225-248 | intended (document) |
| SCH-1 | ScheduleFire | NoLostFire | failed fire still Runs++ and advances NextRun; wake-up silently lost, counts toward max_runs | schedule/schedule.go:488-504; backend/schedule.go:161-179 | real |
| SCH-2 | ScheduleFireCrash | FireAtMostOncePerSlot, MaxRunsRespected | fire before persist; crash re-fires same slot, can exceed max_runs | schedule/schedule.go:424,487-504 | likely |
| SCH-3 | ScheduleWake | LiveTurnNotInterrupted | two concurrent wakes: loser's app.New MarkInterrupted flips winner's live turn to interrupted | backend/backend.go:476-512,604; app/app.go:120-127; db/connect.go:105-110 | real |
| AQ-1 | AgentQueueErrStrand | NoStrandedQueue | early error return in Run skips dispatchNextQueued; queued prompt stranded in idle session | agent/run.go:227-360,801-915 | fixed in PR #202 (reproduced: TestRun_EarlyErrorHandsOffToQueuedPrompt) |
| AQ-2 | AgentQueueErrNoRC | RunCompleteAtRest | dequeued prompt failing before RunComplete defer never publishes RunComplete; crush run hangs | agent/run.go:227-422; coordinator.go:743 | fixed in PR #207 (reproduced: TestRun_QueuedPromptEarlyErrorPublishesRunComplete) |
| AQ-3 | AgentQueueSumOverlap | OneTurn | active cleared before Summarize registers; second turn goes active; summarize overwrites/deletes its cancel | agent/run.go:928,951; summarize.go:51 | fixed in PR #197 (reproduced: TestRun_AutoSummarizeKeepsTurnActive) |
| AQ-4 | AgentQueueSumStrand | NoStrandedQueue | canceled summarize returns without dispatch; queue stranded | agent/run.go:931; summarize.go:168 | fixed in PR #205 (auto-summarize half by #202; cancel-on-entry strand reproduced: TestRun_CancelOnEntryHandsOffQueue) |
| AQ-5 | AgentQueueSumIdle | IdleMeansIdle | WaitForIdle/IsBusy report idle mid-turn during summarize gap | agent/run.go:928; summarize.go:51 | fixed in PR #197 with AQ-3 (same gap, same test) |
| AQ-6 | AgentQueueStaleStop | StopRunningWhileStreaming | previous turn's deferred setStopReason writes completed over next turn's running | agent/run.go:211-213,951,994 | fixed in PR #AQ6 (reproduced: TestRun_StaleStopReasonAfterHandOff) |

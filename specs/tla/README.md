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
| `DeviceStream` | Device stream credit, ring buffer, resume |
| `UISessionSwitch` | TUI session switching and bundle cache |
| `IndexEmbedding` | History search embedding indexer |
| `WorktreeSession` | Worktree create/switch/delete, fork restore |
| `ClusterKeyRotation`, `ClusterPairOffer` | Cluster key rotation and mTLS trust, device pairing offer approval |
| `AuthRefresh` | OAuth token refresh and config reload |
| `HeadlessWatch` | `crush session wait` / MCP wait outcome tracking |
| `CheckpointSnapshot`, `CheckpointEdit`, `GitSync` | Checkpoint snapshot/restore, edit staleness, git ref sync |

## Findings

Violations found against the current code. None has been confirmed with a Go
test yet. Confidence comes from re-reading the code along each trace.

| ID | Spec/cfg | Invariant | Summary | Go | Confidence |
|---|---|---|---|---|---|
| TURN-1 | TurnAdmission | SingleTurn, RunningIsRegistered | In-process Run checks busy under dispatchMu but registers activeRequests later without lock; two turns stream, cancel misses one | agent/queue.go:133, agent/run.go:390-396 | fixed in PR #186 (reproduced: TestRun_InProcessAdmissionIsAtomic) |
| PERM-1 | PermissionRequest | GrantsTrusted | GrantPersistent stores grant using client-supplied SessionID/Tool/Path, not server request | permission/permission.go:328-335, backend/permission.go:21-36 | by design: hardening only (any client that can grant can also enable yolo) |
| PERM-2 | PermissionRequestHonest | OutcomeMatchesResolution | Grant wins Take but waiter picks ctx.Done; client told granted, persistent grant stored, tool not run | permission.go:448-459, question/question.go:163-171 | real, low; fixed in PR #160 (also question.Service) |
| PERM-3 | PermissionRequestLive | CancelUnblocks | per-session mu.Lock not ctx-aware; cancelled request blocks forever behind pending sibling | permission.go:384-386 | real; fixed in PR #163 |
| JOB-1 | ShellJobs | ReportedAtMostOnce | natural exit then job_kill: kill reports "terminated" and watcher also sends finished notice | shell/background.go:166,197-209; tools/bash.go:228-232 | real; fixed in PR (fix/job-1) |
| JOB-2 | ShellJobs | SuppressOnlyIfKilled | kill between ExecStream return and killed computation marks natural exit as killed, notice dropped | shell/background.go:163-166 | real, narrow; fixed in PR (fix/job-2) |
| JOB-3 | ShellJobs | NoLostNotice | notice dropped when workspace detached/closing; no retry or wake | tools/bash.go:233, backend/backend.go:420-424, backend/agent.go:46,66 | real; fixed in PR (fix/job-3) |
| REP-1 | ReplicaOwnership | AtMostOneOwner | Import clears owner on target before source releases: transient dual-owner window | backend/transfer.go:185-204,322-359 | reproduced; fixed in PR #204 (release-then-claim) |
| REP-2 | ReplicaOwnership_QuiescentOneOwner | QuiescentOneOwner | TransferSend error/crash after target import leaves both nodes owning permanently | backend/transfer.go:187-190, cluster.go:370-379 | reproduced; fixed in PR #204 |
| REP-3 | ReplicaOwnership_MoveKeepsWrites | MoveKeepsWrites | prompt during move writes on source after export; lost on target | backend/transfer.go:85-92 | reproduced; fixed in PR #191 |
| REP-4 | ReplicaOwnership_ReplicaNoRegress | ReplicaNoRegress | Apply upserts without version compare; target's older row overwrites source | replica/replica.go:322-350 | reproduced; fixed in PR #206 |
| REP-5 | ReplicaOwnership_ReplicaOnlyFromOwner | ReplicaOnlyFromOwner | stale in-flight batch from old owner applied after move | replica/replica.go:246-248,324-338 | reproduced; fixed in PR #206 (invariant restated: stale batches never repoint a copy) |
| PS-1 | PubSubBroker (fixed: PubSubBrokerOrdered) | RunCompleteAfterFinalMessage | messages and run-completions fan-ins race; RunComplete can reach SSE before final message | app/app.go:552-635, server/proto.go:460-482 | reproduced (app/fanin_order_test.go); fixed in PR #177 |
| PS-2 | PubSubBrokerDelivery (fixed: PubSubBrokerDeliveryFixed) | MustDeliverRunComplete | PublishMustDeliver drops after 50ms on full buffer; ctx abort skips remaining subscribers uncounted | pubsub/broker.go:222-233 | reproduced (pubsub/broker_test.go); fixed in PR #194 |
| PS-3 | (latent, not modelled) | - | Shutdown done check+close not atomic; double Shutdown panics | pubsub/broker.go:86-91 | reproduced (pubsub TestShutdownConcurrent); fixed in PR #195 |
| SW-1 | SwarmDelivery / SwarmDeliveryFailed | AtMostOnce, FailedImpliesNotDelivered | no idempotency key on remote swarm send; timeout+retry double-delivers; error reported yet delivered (address=new archives a live session) | cluster/mesh.go:247,684; backend/cluster.go:260; tools/swarm.go:315 | real; fixed in PR (fix/sw-1) |
| SW-2 | SwarmDeliveryOwner | NoReplicaWrite | resurrectTargetSession Unarchives without ownership check after lookup/move race | backend/swarm.go:339,385-394; backend/agent.go:42 | real; fixed in PR (fix/sw-2) |
| SW-3 | SwarmDeliverySpoof | NoSpoof | local path keeps caller sender fields when identity lookup misses | backend/swarm.go:327-333 | by design (hardened); fixed in PR (fix/sw-3) |
| SW-4 | SwarmQueueCancelFold | QueueModeNotFolded | queue-mode swarm messages (no RunID) are folded mid-turn like btw, contrary to docs | agent/queue.go:187; backend/swarm.go:349-356 | real (doc/code mismatch); fixed in PR (fix/sw-4), code now matches docs |
| SW-5 | SwarmQueueCancel | CancelDropsQueued | session cancel documented to drop queued prompts but calls Cancel, not ClearQueue | backend/session_control.go:68-69,135; agent/queue.go:307-316 | real (doc/code mismatch); fixed in PR (fix/sw-5), code now matches docs |
| LSP-1 | LifecycleLSP_AtMostOneLive | AtMostOneLive, NoLeakedClient | concurrent startServer: check sees new client as Stopped before state=Starting; two servers, one leaked | lsp/manager.go:193-233 | real; fixed in PR #158 + LSP-2 PR #166 |
| LSP-2 | LifecycleLSP_MapClientAlive | MapClientAlive | lsp_restart during WaitForServerReady; startServer sets Ready on closed client; InitFail Del deletes others' client | lsp/manager.go:241,249; lsp/client.go:220-240 | reproduced; fixed in PR #166 |
| MCP-1 | LifecycleMCP | NoLeakedSession | initClient sessions.Set overwrites live session without Close, no renewLock | agent/tools/mcp/init.go:299-358,499-503 | reproduced; fixed in PR #171 |
| HOOK-1 | LifecycleHooksFailOpen | FailOpen (was TimedOutDenyBlocks) | timed-out deny hook fails open | hooks/runner.go:225-248 | by design; documented + tested in PR #173 |
| SCH-1 | ScheduleFireNoLost | NoLostFire | failed fire still Runs++ and advances NextRun; wake-up silently lost, counts toward max_runs | schedule/schedule.go:488-504; backend/schedule.go:161-179 | fixed (reproduced: TestFailedFireIsRetriedAndNotCounted) |
| SCH-2 | ScheduleFireCrash | FireAtMostOncePerSlot, MaxRunsRespected | fire before persist; crash re-fires same slot, can exceed max_runs | schedule/schedule.go:424,487-504 | fixed (reproduced: TestCrashDuringFireDoesNotRefireSlot); now at-most-once |
| SCH-3 | ScheduleWake | LiveTurnNotInterrupted | two concurrent wakes: loser's app.New MarkInterrupted flips winner's live turn to interrupted | backend/backend.go:476-512,604; app/app.go:120-127; db/connect.go:105-110 | fixed (reproduced: TestSweepInterruptedSkipsLiveSharedConnection) |
| AQ-1 | AgentQueueErrStrand | NoStrandedQueue | early error return in Run skips dispatchNextQueued; queued prompt stranded in idle session | agent/run.go:227-360,801-915 | fixed in PR #202 (reproduced: TestRun_EarlyErrorHandsOffToQueuedPrompt) |
| AQ-2 | AgentQueueErrNoRC | RunCompleteAtRest | dequeued prompt failing before RunComplete defer never publishes RunComplete; crush run hangs | agent/run.go:227-422; coordinator.go:743 | fixed in PR #207 (reproduced: TestRun_QueuedPromptEarlyErrorPublishesRunComplete) |
| AQ-3 | AgentQueueSumOverlap | OneTurn | active cleared before Summarize registers; second turn goes active; summarize overwrites/deletes its cancel | agent/run.go:928,951; summarize.go:51 | fixed in PR #197 (reproduced: TestRun_AutoSummarizeKeepsTurnActive) |
| AQ-4 | AgentQueueSumStrand | NoStrandedQueue | canceled summarize returns without dispatch; queue stranded | agent/run.go:931; summarize.go:168 | fixed in PR #205 (auto-summarize half by #202; cancel-on-entry strand reproduced: TestRun_CancelOnEntryHandsOffQueue) |
| AQ-5 | AgentQueueSumIdle | IdleMeansIdle | WaitForIdle/IsBusy report idle mid-turn during summarize gap | agent/run.go:928; summarize.go:51 | fixed in PR #197 with AQ-3 (same gap, same test) |
| AQ-6 | AgentQueueStaleStop | StopRunningWhileStreaming | previous turn's deferred setStopReason writes completed over next turn's running | agent/run.go:211-213,951,994 | fixed in PR #208 (reproduced: TestRun_StaleStopReasonAfterHandOff) |

### Round 2

| ID | Spec/cfg | Invariant | Summary | Go | Confidence |
|---|---|---|---|---|---|
| DEV-1 | DeviceStream | UnackedResumable | ring (512) smaller than max credit (1024): unacked frames evicted, resume after loss fails | server/devicestream.go:29,57,258,410,496-511 | real (design gap); fixed in PR #164 |
| DEV-2 | DeviceStreamReplay | ReplayWithinCredit | resume replays all buffered frames after after_seq ignoring the new credit | server/devicestream.go:472-493 | likely; fixed in PR #175 |
| DEV-3 | DeviceStreamEndLast | EndIsLast | watch can send a heartbeat after finish's end frame before closeStream cancels ctx | server/devicestream.go:578-602,318-321,650-659 | low; fixed in PR #188 |
| UI-1 | UISessionSwitch | ShownIsLastSelected | concurrent loadSession cmds have no generation; an out-of-order loadSessionMsg leaves the UI on an older selection | ui/model/session.go:93-117, session_messages.go:46-58, update.go:177 | fixed in PR #167 |
| UI-2 | UISessionSwitchChat | ChatComplete | message event between SessionBundle snapshot and applySessionLoad is dropped (m.session not yet target), then the snapshot overwrites the chat; message missing until reload | ui/model/session.go:146-163, update.go:283-322, session_messages.go:70 | fixed in PR #185 |
| UI-3 | UISessionSwitchCache | CacheFresh | invalidate-on-event runs before the stale fetched bundle is put; later switches serve the stale cache without refetch | ui/model/session_messages.go:66-68, update.go:232,284, session.go:94-105 | fixed in PR #176 |
| IDX-1 | IndexEmbedding | NoOrphanVector | Message/session delete never removes embeddings (DeleteEmbeddingsBy* unused, no FK); an in-flight indexer event also re-embeds a just-deleted message | message/message.go:141-224, session/session.go:293, db/sql/embeddings.sql:57-61, historysearch/indexer.go:54-62 | real; fixed in PR #165 |
| IDX-2 | IndexEmbeddingMissed / IndexEmbeddingLive | QuiescentIndexed, EventuallyIndexed | Indexer runs Reconcile before Subscribe and pubsub has no replay, so messages finished in that window are never embedded without a manual backfill | historysearch/indexer.go:26-30, app/app.go:265 | real, narrow; fixed in PR #172 |
| WT-1 | WorktreeSession | AtMostOneActive | concurrent Create on one session: both deactivate then both insert is_active=1; GetActive LIMIT 1 ambiguous | worktree/service.go:215,233 | fixed in PR #155 |
| WT-2 | WorktreeSessionCwd | ToolCwdExists | Delete removes active worktree dir with no busy check; running turn's tools resolve cwd to a removed dir | worktree/service.go:297-308; agent/coordinator.go:491-497 | mitigated in PR #187 (busy check + row-before-dir; residual admission window) |
| WT-3 | WorktreeSessionSwitch | SwitchNotLost | Delete between Switch's Get and SetWorktreeActive: 0-row UPDATE returns nil; Switch reports success, session left with no active worktree | worktree/service.go:263-289; backend/backend.go:1079 | fixed in PR #161 |
| WT-4 | WorktreeSessionFork | NoRestoreUnderTurn | Fork without worktree restores snapshot into workspace dir with no busy check on any session; clobbers live turn's files | fork/service.go:271-279; backend/fork.go:14-22 | fixed in PR #190 |
| CL-1 | ClusterKeyRotation | MembersConnected | join approved during a rotate-key broadcast: joiner gets the old key, no PrevKey, not targeted; partitioned permanently | cluster/ops.go:143-166,186-215,250-266; rpc.go:296-322 | real; reproduced (TestKeyRotationJoinDuringBroadcast); fixed in PR #159 |
| CL-2 | ClusterKeyRotation_Concurrent | KeyAgreement, MembersConnected | concurrent RotateKey runs pick the same KeyVersion; peers drop the second (`<=`) but its issuer switches anyway; permanent split | cluster/ops.go:252,261-265; rpc.go:388 | real (needs concurrent operators); reproduced (TestKeyRotationConcurrentSameVersion); fixed in PR #180 |
| CL-3 | ClusterKeyRotation_Offline | MembersConnected | a member offline during one rotation trusts only the old key and rejects new-key certs; no retry or gossip of keys; contradicts docs/cluster.md:159 | cluster/ops.go:260; pki.go:141-150,165-190; node.go:117-143 | real; reproduced (TestKeyRotationOfflineMemberCatchesUp); fixed by #159 (key push), test in PR #183 |
| AUTH-1 | AuthRefresh | NoSpuriousError | two concurrent refreshes of a rotating token: loser exchanges revoked refresh token and finishes before winner persists; finishRefresh sees unchanged disk and returns error (no singleflight) | config/store.go:450-539; agent/coordinator.go:2080-2108 | reproduced; fixed in-process (per-provider refresh mutex), cross-process race remains |
| CFG-1 | ConfigReloadAuth | QuiescentMemMatchesDisk | reload reads disk, refresh writes+applies new token (autoReload skipped by TryLock), reload Store/rollback overwrites memory with stale token; Store before setup is not atomic | config/store.go:838-930,955-971,568-582 | reproduced; fixed (refresh memory writes hold reloadMu) |
| CFG-2 | (latent, not modelled) | - | applyToken writes start-of-refresh providerConfig snapshot, clobbering concurrent provider edits/reload | config/store.go:450-455,568-582 | reproduced; fixed (applyToken updates current config atomically) |
| HL-1 | HeadlessWatchIdle | ReturnsWhenIdle | session wait/MCP wait sees session idle between releaseActiveOnce and dispatch BeginAccepted; returns previous turn while follow-up still queued | headless/watch.go:82-89,112-115; agent/run.go:951,1077-1083 | fixed in PR #226 (reproduced: TestIsSessionBusy_DuringQueueHandOff) |
| HL-2 | HeadlessWatch | ReturnsLatest | follow-session Watch holds earlier turn's RunComplete; next turn releases before publishing its own RC; poll returns stale held outcome | headless/watch.go:103-115,153-156; agent/run.go:403-455,951 | fixed in PR #227 (reproduced: TestWatch_FollowSessionPollReturnsLatestTurn, TestWatch_FollowSessionStaleEventWhenIdle) |
| CKPT-1 | CheckpointSnapshot | SnapshotPreTurn | snapshot goroutine runs concurrently with the turn's tools; checkpoint for message can include that turn's own edits, restore doesn't undo it | agent/run.go:355,365-382; checkpoint/repo.go:206-262 | real, reproduced; fixed in PR #169 |
| CKPT-2 | CheckpointSnapshotTorn | SnapshotConsistent | buildTree reads files one at a time with only snapshotMu; concurrent tool writes give a torn snapshot | checkpoint/repo.go:405-519; tools/edit.go:273 | real, reproduced; fixed in PRs #184 + #192 |
| CKPT-3 | CheckpointSnapshotRestore | RestoreExact | restore has no busy check and no lock; tool writes interleave, restore returns success but tree differs from snapshot | backend/snapshot.go:59-67; checkpoint/service.go:211-237; repo.go:637-699 | real, reproduced; fixed in PR #192 |
| CKPT-4 | CheckpointEdit | NoLostUpdate | edit reads, waits for permission, writes without staleness check; concurrent write silently lost | tools/edit.go:220-273; filetracker/service.go:43-52 | real, reproduced; fixed in PR #196 |
| CKPT-5 | (not modelled) | - | pre-fork stash uses constant messageID; unique index + dedupe returns first stash forever, any session | fork/service.go:188; checkpoint/service.go:168-171 | real, reproduced (with FKs on the stash insert always failed); fixed in PR #198 |
| CKPT-6 | (not modelled) | - | concurrent CreateSnapshot same message: loser's cleanup DeleteSnapshotRef removes winner's ref | checkpoint/service.go:168-204 | real, reproduced; fixed in PR #199 |

`GitSync` and `ClusterPairOffer` found no violations.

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

## Coverage

```sh
specs/tla/coverage.py        # concurrent files with no model or exemption
specs/tla/coverage.py --all  # every concurrent file and what covers it
```

`coverage.py` lists every Go file under `internal/` that uses goroutines,
channels, `select`, `sync` or `sync/atomic`, and checks that a spec cites it
by its path relative to `internal/` (a `\* Covers:` line works too) or that
`coverage-exempt.txt` lists it with a reason. It exits non-zero when a file
is neither.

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
| `AgentToolsBackground` | Per-tool-call cancel registry and /btw background requests |
| `OAuthCallback`, `OAuthSavingToken` | MCP OAuth callback handler and saving token source |
| `PairingCreds`, `PairingRevoke` | Credential file sync between nodes, device revoke and re-pair |
| `McpServerRun` | `crush run` following one RunID, exit-code mapping |
| `DeviceBridge`, `DeviceBridgeGate` | Bridged device requests, idempotency, revocation, listener gate |
| `BackendCacheStallGuard`, `BackendCacheStamp`, `BackendCacheNameIndex`, `BackendCacheAttention` | Data-dir stall guard, stamp caches, name index, attention forwarding |
| `ClusterNodeUpgrade`, `ClusterNodeRoam`, `ClusterNodePeerDial` | Upgrade acks, endpoint roaming, identity-checked peer dialing |
| `WorkspaceSubscribe`, `WorkspaceStateCache`, `WorkspaceUIOrder` | Client subscribe/reconnect loop, state cache, TUI workspace switching |
| `UtilCsync`, `UtilDiscoverPool`, `UtilMarkdownLock` | csync primitives, session-import worker pool, markdown renderer locks |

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

| GIT-1 | GitSync / GitSyncSafety | RefsHaveObjects, RefsMatchHeld, Converges | no violation: Build reads current refs rather than the snapshot SHAs, but Apply checks every head is present, so a rewrite race only gives a transient ErrMissingObjects | gitsync/gitsync.go:381-432,442-531; backend/gitsync.go:461-478 | ok (model) |

`GitSync` and `ClusterPairOffer` found no violations.

### Round 3

Closes the coverage gaps: every concurrent file in `internal/` is now modelled
or listed in `coverage-exempt.txt` with a reason. None of these findings has a
Go test or a fix yet.

| ID | Spec/cfg | Invariant | Summary | Go | Confidence |
|---|---|---|---|---|---|
| AT-1 | AgentToolsBackground.cfg | NoStraySignal | PromoteNextQueuedToBTW sets bgPending after unlocking; a step that already folded the aside leaves bgPending stuck, so every later tool call in the turn backgrounds itself after 10s | agent/queue.go:406-439,175-198; agent/tool_cancel.go:94-117,151-168; agent/tools/bash.go:385-394 | real; fixed on branch fix/at-1 |
| AT-2 | AgentToolsBackgroundMismatch.cfg | NoStraySignal | a /btw with a different permission policy still requests background, but is never folded and never clears bgPending | agent/queue.go:105-123,175-198 | real; fixed on branch fix/at-2 |
| OA-1 | OAuthCallback.cfg | OwnResult | sync.Once and cap-1 authChan outlive a flow: a cancelled flow's redirect is read by the next Authorize on the same handler | oauth/mcp/handler.go:108,360,372-385,417-427 | fixed on branch fix/oa-1 (reproduced by receiver_test.go) |
| OA-2 | OAuthCallbackLive.cfg | CallbackDelivered | once already fired, so a later flow's redirect is dropped and its fetcher blocks until ctx/Close | oauth/mcp/handler.go:372-385,417 | fixed on branch fix/oa-1 (reproduced by receiver_test.go) |
| OA-3 | OAuthCallbackClose.cfg | CloseReleasesListener | close() is a no-op while r.server is nil; serve then starts and leaks the listener; r.server read outside r.mu (data race) | oauth/mcp/handler.go:142,236-240,388-391,430-436 | fixed on branch fix/oa-3 (stacked on fix/oa-1) |
| OA-4 | OAuthSavingToken.cfg | NoOlderOverwrite | concurrent Token(): Compare is `last != tok` with no ordering and saves run outside the lock, so an older token overwrites a newer one on disk | oauth/mcp/savingtokensource.go:51-72; oauth/mcp/handler.go:320-347 | fixed on branch fix/oa-4 |
| OA-5 | OAuthSavingTokenOnce.cfg | SavedOnce | same flip-flop saves one token more than once | oauth/mcp/savingtokensource.go:61-72 | fixed on branch fix/oa-4 |
| PAIR-1 | PairingCreds / PairingCredsConverge | NewestWins, Converges | credsSync.receive checks mtime then writes the peer file with no re-check; a local credentials write in between is overwritten and never re-announced (lastSum set to peer sum), lost cluster-wide | server/credsync.go:157-176 | real, narrow; fixed on branch fix/pair-1 |
| MCPS-1 | McpServerRunBlocked | BlockedIsOurs | our turn ended, a foreign turn asks permission, our late user-message event flips Started and blocked() reads session-wide pending: exit 2 for a finished run | headless/watch.go:58-75,143-152 | real; fixed on branch fix/mcps-1 |
| MCPS-2 | McpServerRunForeignCancel | NoForeignCancel | Ctrl+C wins the select over a buffered RunComplete after our turn ended; interruptRun cancels the next (foreign) turn and exits 4 | cmd/run_headless.go:123-132,334-345; headless/watch.go:174 | real; select race fixed on branch fix/mcps-1, residual window between Watch return and CancelAgentSession needs a run-scoped cancel (cfg still expects safety) |
| MCPS-3 | McpServerRunTimeout | TimeoutMeansUnfinished | deadline and a buffered RunComplete both ready; select picks deadline: exit 124 for a completed run (and --isolated then interrupts) | headless/watch.go:156-172 | real, narrow; fixed on branch fix/mcps-1 |
| MCPS-4 | McpServerRunSendErr | FailureMeansNoRun | SendAgentMessage transport error after the server accepted: exit 1 while the run proceeds, and an --isolated run is orphaned | headless/watch.go:177-184; cmd/run_headless.go:98-132; backend/agent.go:63-79 | reproduced; fixed on branch fix/mcps-4 |
| MCPS-5 | McpServerRunLegacyZero | ZeroMeansCompleted | legacy text loop exits 0 when the event stream closes before RunComplete | cmd/run.go:452-456 | real; fixed on branch fix/mcps-5 |
| DB-1 | DeviceBridgeLateReply | NoReplyAfterRevokeNotice | reply checks ctx and active(d), then a revoke and its notice land, then the reply still goes out (check-then-act) | server/devicebridge.go:521-526,1119-1126; server/pairing.go:126-136 | real, low; fixed on branch fix/db-1 |
| DB-2 | DeviceBridgeRevokedRun | NoHandlerForRevoked | a request admitted before revoke runs its handler with a born-cancelled ctx; after closeDevice's idem.forget an in-flight retry re-runs an action that already succeeded | server/devicebridge.go:219-224,514-517,584-603,790-840; server/deviceidem.go:143-147 | real, low; fixed on branch fix/db-2 |
| BC-1 | BackendCacheNameIndex | LookupFresh | periodic refresh reads names, then commits after a lookup already re-read a newer version; commit checks gen only, so the older index overwrites and the lookup misses a session written before it began | backend/name_index.go:142-178,240-250 | real, narrow, low; fixed on branch fix/bc-1 |
| BC-2 | BackendCacheStallGuardProgress | NoFalseFire | stall guard acquire is not FIFO; fresh arrivals barge, so a waiter times out with ErrDataDirUnavailable though no call ran past the limit | backend/stall_guard.go:56-81 | real, partly by design; fixed on branch fix/bc-2 (FIFO handoff, BackendCacheStallGuardFIFO ok; queueing still counts against the deadline by design) |
| BC-3 | BackendCacheAttention / BackendCacheAttentionRead | NoStickyAttention, ReadClears | forwarder select reorders Resolved/Blocked around a directly published Idle, leaving attentionPending stuck with no prompt; viewing the session does not clear it | backend/attention.go:67-85; backend/agent.go:123-124; ui/model/attention.go:29-52 | real, likely under load; fixed on branch fix/bc-3 |
| NODE-1 | ClusterNodeUpgradeCtxEnd | HungIsUnresponsive | classifyTransport dials under the caller's already-expired ctx, so a hung member is reported offline; a cancel during backoff also runs another attempt with a dead ctx | cluster/upgrade.go:122-143,158-176 | real; reproduced, fixed on branch fix/node-1 |
| NODE-2 | ClusterNodeUpgradeViaDevice | HungIsUnresponsive | classifyTransport only dials direct endpoints, but callMember also dials device-record hosts; a hung member reachable only via VPN/Tailscale is reported offline | cluster/upgrade.go:163-174; cluster/peerdial.go:47-71 | real, narrow; reproduced, fixed on branch fix/node-2 |
| NODE-3 | ClusterNodeRoamRelease | ReleaseMonotonic | touch writes the header version without re-checking, so a late request from the old process writes the old release back | cluster/rpc.go:164-187 | likely, low; reproduced, fixed on branch fix/node-3 |
| WS-1 | WorkspaceSubscribe | SwitchSticks | reattach after a 404 writes the old cached path back over a concurrent SwitchWorkspace and the next loop top clears switchRequested; client stays on the old workspace while the UI believes it switched | workspace/client_workspace.go:1318,1332-1340,1567-1585,1591-1618 | real (needs a server restart racing a switch); reproduced, fixed on branch fix/ws-1 |
| WS-2 | WorkspaceSubscribePulse | PulseOnlyAfterSwitch | requestSwitch pulses reconnectNow after the loop already consumed the switch; the leftover pulse skips one backoff after a later drop | workspace/client_workspace.go:1312-1328,1535-1548,1627-1640 | real, low; reproduced, fixed on branch fix/ws-2 |
| WS-3 | WorkspaceStateCache / WorkspaceStateCacheSet | NoFreshStaleValue | refresh applies a pre-event fetch after invalidate() and clears stale; served as fresh for up to 2s; same shape overwrites a newer local set() | workspace/state_cache.go:59-84,92-107 | real, low; reproduced, fixed on branch fix/ws-3 |
| WS-4 | WorkspaceUIOrder | SessionInAttachedWorkspace | two concurrent navigator switch cmds reorder ws writes and msgs; UI loads session B while attached to workspace A | ui/model/sessionsidebar_wiring.go:572-580; ui/model/update.go:559-575; workspace/client_workspace.go:1567 | likely; reproduced, fixed on branch fix/ws-4 |
| WS-5 | WorkspaceUIOrderArchive | ArchiveViewMatches | optimistic archive then unarchive dispatch independent cmds; out-of-order RPCs leave server archived while the dialog shows active | ui/dialog/sessions.go:904-925,932-970 | likely, low; reproduced, fixed on branch fix/ws-5 |
| WS-6 | WorkspaceSubscribeFlake | TestObservesReconnect | Windows CI flake: Reconnecting lasts ~20ms, the 10ms Eventually poll ticks at ~15.6ms on Windows and can miss it; test should assert on recorded send-callback states | workspace/connection_integration_test.go:83-85; workspace/client_workspace.go:1404-1434 | likely (test bug); not reproduced in Go (timing-only, model shows it), fixed on branch fix/ws-6 |
| UT-1 | UtilCsyncVersion | VersionMatchesContent | VersionedMap.Set/Del bump the version after unlocking, so a reader can see new content at the old version | csync/versionedmap.go:27-36 | real, benign unless cached by version; fixed on branch fix/ut-1 |
| UT-2 | UtilMarkdownLock | NoConcurrentRender | InvalidateMarkdownRendererCache clears the per-renderer locks while a render holds one; a second caller gets a new mutex and renders the same renderer concurrently | ui/common/markdown.go:91-102,130-139; ui/model/theme.go:23 | real, low (renders mostly on the Update goroutine); fixed on branch fix/ut-2 |
| UT-3 | UtilCsyncGetOrSet | GetOrSetSingleValue | concurrent GetOrSet on an absent key both run fn; documented in maps.go:81-86 | csync/maps.go:87-95 | by design (documented); pinned by TestMap_GetOrSetNotExactlyOnce on branch fix/ut-3; audited callers (fsext/ls.go dirPatterns, combinedMatchers) are idempotent caches |

### Production incidents

Found in operation rather than by a model; fixed alongside the findings.

| ID | Spec/cfg | Invariant | Summary | Go | Confidence |
|---|---|---|---|---|---|
| JOB-4 | (not modelled) | - | finished background jobs held one of the 50 process-wide slots until reaped, so enough sessions locked everyone out of bash | shell/background.go | real (observed); fixed in PR #201 (TestFinishedJobsDoNotHoldSlots) |
| OPS-1 | (not modelled) | - | external commands did not get their own process group, so `sh -c`, `nohup`, `&` and worker trees outlived kill, cancel and timeout (mini3: ~12 GB for 50h) | shell/run.go, shell/process_unix.go | real (observed); fixed in PR #201 (TestProcessTreeKilled, TestReapOrphanGroups) |
| OPS-2 | (not modelled) | - | `crush cluster upgrade` had no per-member ack or retry, and ping could not tell a node that accepts TCP but hangs from a healthy one | cluster/upgrade.go, cmd/cluster.go | real (observed); fixed in PR #182 (TestUpgradeMembersReportsHungMember) |
| OPS-3 | (not modelled) | - | endpoints pinned at join were never re-advertised; callMember's sequential 5s budget was used up by a stale address, and a reassigned address answered as the wrong node with "ok" | cluster/peer.go, cluster/roam.go, cluster/peerdial.go | real (observed); fixed in PR #209 (roaming_test.go) |

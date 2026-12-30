// Package agent is the core orchestration layer for Crush AI agents.
//
// It provides session-based AI agent functionality for managing
// conversations, tool execution, and message handling. It coordinates
// interactions between language models, messages, sessions, and tools while
// handling features like automatic summarization, queuing, and token
// management.
package agent

import (
	"context"
	_ "embed"
	"fmt"
	"regexp"
	"sync"
	"sync/atomic"

	"github.com/taigrr/catwalk/pkg/catwalk"
	"github.com/taigrr/crush/internal/agent/notify"
	"github.com/taigrr/crush/internal/agent/tools"
	"github.com/taigrr/crush/internal/checkpoint"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/csync"
	"github.com/taigrr/crush/internal/message"
	"github.com/taigrr/crush/internal/milestone"
	"github.com/taigrr/crush/internal/permission"
	"github.com/taigrr/crush/internal/pubsub"
	"github.com/taigrr/crush/internal/session"
	"github.com/taigrr/crush/internal/version"
	"github.com/taigrr/fantasy"
)

const (
	DefaultSessionName = "Untitled Session"

	// retitleAfterUserMessages is the user-message count at which the session
	// title is regenerated from accumulated conversation context.
	retitleAfterUserMessages = 10

	// Constants for auto-summarization thresholds
	largeContextWindowThreshold = 200_000
	largeContextWindowBuffer    = 20_000
	smallContextWindowRatio     = 0.2
)

var userAgent = fmt.Sprintf("Charm-Crush/%s (https://charm.land/crush)", version.Version)

// Used to remove <think> tags from generated titles.
var (
	thinkTagRegex       = regexp.MustCompile(`(?s)<think>.*?</think>`)
	orphanThinkTagRegex = regexp.MustCompile(`</?think>`)
)

type SessionAgentCall struct {
	SessionID string
	// RunID, when non-empty, is the caller-supplied correlator that
	// gets echoed back on the notify.RunComplete event emitted for
	// this turn. It is preserved when the call is enqueued behind a
	// busy session so the queued turn's terminal event is still
	// recognisable to the original caller. Callers that need a
	// reliable completion contract (e.g. `crush run` against a
	// session that may be busy) MUST set it; SessionID alone is
	// ambiguous when concurrent turns share the same session.
	RunID string
	// PermissionPolicy is the headless permission policy for this turn
	// (see permission.WithPolicy). It travels with the call so a turn
	// queued behind another one runs under its own policy, not the
	// policy of whichever turn happens to dispatch it. Empty means the
	// session's default behavior.
	PermissionPolicy permission.SessionPolicy
	Prompt           string
	// ResolveModel, when non-nil, returns the model this turn runs on
	// instead of the agent's large model. The coordinator sets it for
	// sub-agent runs from the tool's per-call `model` parameter or the
	// configured `worker` role. It is a resolver rather than a built Model
	// so the provider is rebuilt at Run time — after any OAuth/API-key
	// refresh (which resets the coordinator's override cache), on each
	// unauthorized retry, and when a queued turn is dispatched — instead
	// of reusing a client built with expired credentials. The SELECTION it
	// resolves is fixed at accept time so it always matches the tuning
	// (max tokens, provider options) on this call. Nil means the agent's
	// own model. A resolution error fails the turn rather than silently
	// substituting another model.
	ResolveModel func(context.Context) (*Model, error)
	// SwarmParts, when non-empty, replaces the default single
	// TextContent user-message part with these SwarmMessage parts
	// (see message.SwarmMessage). Used by Backend.SwarmSend so the
	// receiving session's transcript records structured sender
	// metadata (color, animal, workspace) instead of a plain text
	// prefix. Prompt is still set to the concatenated user-visible
	// text so downstream queue-drop / log paths that read only the
	// prompt keep working.
	SwarmParts       []message.SwarmMessage
	ProviderOptions  fantasy.ProviderOptions
	Attachments      []message.Attachment
	MaxOutputTokens  int64
	Temperature      *float64
	TopP             *float64
	TopK             *int64
	FrequencyPenalty *float64
	PresencePenalty  *float64
	NonInteractive   bool
	// OnComplete, when non-nil, replaces the default RunComplete
	// publish path: the inner Run hands the terminal payload to this
	// callback instead of emitting it on the RunComplete broker. The
	// coordinator uses this hook to coalesce the unauthorized →
	// re-auth → retry chain into a single user-visible terminal
	// event, so non-interactive clients (e.g. `crush run`) don't
	// exit on a stale failed-attempt RunComplete before the
	// successful retry. It is intentionally stripped when queueing
	// a busy-session call (see Run): the originating
	// coordinator.Run has long returned by the time the queued
	// recursion drains, so falling back to the default broker
	// publish keeps the event visible to subscribers.
	OnComplete func(notify.RunComplete)
	// Accepted, when non-nil, is the accept reservation taken by
	// BeginAccepted before the call was dispatched onto a goroutine
	// (the client/server fire-and-forget path). Run consumes it under
	// dispatchMu[SessionID] once the accepted -> (cancel-on-entry |
	// queued | active) transition has been chosen. When nil
	// (in-process / local callers like AppWorkspace), behavior is
	// unchanged and no accept tracking applies.
	Accepted *AcceptedRun
	// acceptSeq carries the accept sequence of the handle that produced
	// this call after it has been enqueued and its Accepted handle
	// stripped. The queue-drain paths compare it against a session's
	// cancel mark so a follow-up queued before a cancel is dropped while
	// one queued after the cancel survives. 0 means untracked (an
	// in-process enqueue with no accept reservation), which the drain
	// paths treat as covered by any present mark, preserving the
	// pre-sequence behavior.
	acceptSeq uint64
	// summaryContinuation marks the call a turn re-queues for itself
	// after an auto-summarize. It carries that turn's RunID, and the
	// turn publishes the RunComplete itself when the continuation is
	// dropped, so the drop paths must not publish one too.
	summaryContinuation bool
}

type SessionAgent interface {
	Run(context.Context, SessionAgentCall) (*fantasy.AgentResult, error)
	BeginAccepted(sessionID string) *AcceptedRun
	SetModels(large Model, small Model)
	SetTools(tools []fantasy.AgentTool)
	SetSystemPrompt(systemPrompt string)
	Cancel(sessionID string)
	CancelAll()
	IsSessionBusy(sessionID string) bool
	IsBusy() bool
	WaitForIdle(ctx context.Context) error
	QueuedPrompts(sessionID string) int
	QueuedPromptsList(sessionID string) []string
	ClearQueue(sessionID string)
	DropQueued(sessionID, runID string) bool
	// PromoteNextQueuedToBTW turns the next prompt waiting for its own
	// turn into a /btw aside folded into the active turn. It reports
	// whether one was promoted.
	PromoteNextQueuedToBTW(sessionID string) bool
	// CancelToolCalls cancels the session's in-flight tool calls without
	// canceling the turn or its queue, reporting how many were canceled.
	CancelToolCalls(sessionID string) int
	// Summarize compacts the session's history. model, when non-nil, is
	// the model the turn ran on (a per-call override); nil runs the
	// agent's large model.
	Summarize(context.Context, string, *Model, fantasy.ProviderOptions) error
	RegenerateTitle(ctx context.Context, sessionID string) error
	Model() Model

	// Goal control for the autonomous /goal feature.
	SetGoal(sessionID, condition string)
	ClearGoal(sessionID string)
	GoalStatus(sessionID string) (condition string, turns, maxTurns int, active bool)
	AdvanceGoal(ctx context.Context, sessionID string) (cont bool, prompt string)
}

type Model struct {
	Model      fantasy.LanguageModel
	CatwalkCfg catwalk.Model
	ModelCfg   config.SelectedModel
	FlatRate   bool
}

type sessionAgent struct {
	largeModel         *csync.Value[Model]
	smallModel         *csync.Value[Model]
	systemPromptPrefix *csync.Value[string]
	systemPrompt       *csync.Value[string]
	tools              *csync.Slice[fantasy.AgentTool]
	// toolCancels lets the user cancel in-flight tool calls without
	// canceling the turn (see CancelToolCalls).
	toolCancels toolCancelRegistry
	// activeTurns records each session's streaming turn (RunID and
	// permission policy) while it holds its active request.
	activeTurns activeTurnRegistry
	// afterPromoteUnlock, when set by tests, runs right after
	// PromoteNextQueuedToBTW releases the dispatch lock.
	afterPromoteUnlock func()
	// thinkingBinding strips Anthropic thinking replayed under a stale
	// tools list.
	thinkingBinding thinkingBinding

	isSubAgent           bool
	sessions             session.Service
	messages             message.Service
	checkpoints          checkpoint.Service
	milestones           milestone.Service
	disableAutoSummarize bool
	isYolo               bool
	notify               pubsub.Publisher[notify.Notification]
	runComplete          pubsub.Publisher[notify.RunComplete]
	// workingDir resolves the worktree-aware directory tools run in for a
	// turn. Used only to inform the model of its cwd; nil omits the note.
	workingDir tools.WorkingDirFunc

	messageQueue   *csync.Map[string, []SessionAgentCall]
	activeRequests *csync.Map[string, context.CancelFunc]
	goals          *csync.Map[string, *goalState] // active /goal state per session

	// dispatchMu holds a per-session mutex that serializes the
	// accepted -> (cancel-on-entry | queued | active) transition in
	// Run against a concurrent Cancel. The lock is held only during
	// the brief handoff (no DB or LLM I/O under the lock).
	dispatchMu *csync.Map[string, *sync.Mutex]
	// acceptedRuns counts dispatched-but-not-yet-active runs per
	// session. A counter > 0 means a dispatched prompt is in flight
	// and has not yet completed the dispatch handoff in Run. Only
	// BeginAccepted increments it; only AcceptedRun.Close decrements
	// it.
	acceptedRuns *csync.Map[string, int]
	// cancelMark records, per session, a high-water accept sequence: an
	// accepted handle is canceled by it iff the handle's sequence is at
	// or below the mark. Cancel raises the mark to the latest sequence
	// assigned at cancel time, so a single Cancel covers every prompt
	// accepted-but-not-yet-active then, while a prompt accepted later
	// (higher sequence) is never poisoned. Absent or 0 means no pending
	// cancel. It is only raised by Cancel when acceptedRuns > 0, so an
	// idle Escape never records a mark.
	cancelMark *csync.Map[string, uint64]
	// dispatchMuCreate guards lazy creation of per-session entries in
	// dispatchMu so two goroutines can't race to lock different mutex
	// instances for the same session.
	dispatchMuCreate sync.Mutex

	// idleMu guards idleCh. idleCh is closed-and-replaced every time an
	// active request is cleared, giving WaitForIdle an event-driven wakeup
	// (no polling) when the agent may have transitioned to idle.
	idleMu sync.Mutex
	idleCh chan struct{}
	// acceptedMu serializes increments/decrements of acceptedRuns and
	// the assignment of accept sequence numbers from acceptSeqGen. It
	// is separate from dispatchMu so AcceptedRun.Close (which may run
	// while Run holds dispatchMu for the same session) does not
	// deadlock by re-entering the dispatch lock.
	acceptedMu sync.Mutex
	// acceptSeqGen is the monotonic source of accept sequence numbers.
	// Each BeginAccepted increments it under acceptedMu and stamps the
	// returned handle, so sequences strictly increase in accept order
	// across the agent. Cancel uses its current value as the per-session
	// high-water mark.
	acceptSeqGen uint64
}

type SessionAgentOptions struct {
	LargeModel           Model
	SmallModel           Model
	SystemPromptPrefix   string
	SystemPrompt         string
	IsSubAgent           bool
	DisableAutoSummarize bool
	IsYolo               bool
	Sessions             session.Service
	Messages             message.Service
	Checkpoints          checkpoint.Service
	Milestones           milestone.Service
	Tools                []fantasy.AgentTool
	Notify               pubsub.Publisher[notify.Notification]
	RunComplete          pubsub.Publisher[notify.RunComplete]
	// WorkingDir resolves the directory tools run in for the current turn
	// (worktree-aware). Used to tell the model its cwd; when nil the
	// environment note is omitted.
	WorkingDir tools.WorkingDirFunc
}

func NewSessionAgent(
	opts SessionAgentOptions,
) SessionAgent {
	return &sessionAgent{
		largeModel:           csync.NewValue(opts.LargeModel),
		smallModel:           csync.NewValue(opts.SmallModel),
		systemPromptPrefix:   csync.NewValue(opts.SystemPromptPrefix),
		systemPrompt:         csync.NewValue(opts.SystemPrompt),
		isSubAgent:           opts.IsSubAgent,
		sessions:             opts.Sessions,
		messages:             opts.Messages,
		checkpoints:          opts.Checkpoints,
		milestones:           opts.Milestones,
		disableAutoSummarize: opts.DisableAutoSummarize,
		tools:                csync.NewSliceFrom(opts.Tools),
		isYolo:               opts.IsYolo,
		notify:               opts.Notify,
		runComplete:          opts.RunComplete,
		workingDir:           opts.WorkingDir,
		messageQueue:         csync.NewMap[string, []SessionAgentCall](),
		activeRequests:       csync.NewMap[string, context.CancelFunc](),
		dispatchMu:           csync.NewMap[string, *sync.Mutex](),
		acceptedRuns:         csync.NewMap[string, int](),
		cancelMark:           csync.NewMap[string, uint64](),
		goals:                csync.NewMap[string, *goalState](),
		idleCh:               make(chan struct{}),
	}
}

// AcceptedRun owns exactly one accept reservation taken by
// BeginAccepted. It is the only carrier of accept-state across the
// backend.runAgent / Coordinator.Run / sessionAgent.Run layers: a
// counter > 0 means a dispatched prompt is in flight and has not yet
// completed the dispatch handoff in Run. Close is the only way to
// release the reservation and is idempotent.
type AcceptedRun struct {
	agent     *sessionAgent
	sessionID string
	// seq is the monotonic accept sequence stamped by BeginAccepted. A
	// cancel covers this handle iff seq is at or below the session's
	// cancel mark, so a handle accepted after a cancel (higher seq) is
	// never poisoned by it.
	seq  uint64
	done atomic.Bool
}

// Close decrements the accept counter for this reservation. It is safe
// to call multiple times; only the first call has effect.
func (a *sessionAgent) SetModels(large Model, small Model) {
	a.largeModel.Set(large)
	a.smallModel.Set(small)
}

func (a *sessionAgent) SetTools(tools []fantasy.AgentTool) {
	a.tools.SetSlice(tools)
}

func (a *sessionAgent) SetSystemPrompt(systemPrompt string) {
	a.systemPrompt.Set(systemPrompt)
}

func (a *sessionAgent) Model() Model {
	return a.largeModel.Get()
}

// turnModel returns the model a call runs on: its explicit override, or
// the agent's own large model. Resolved per call, never at construction,
// because the override is rebuilt through the coordinator's cache after a
// credential refresh.
func (a *sessionAgent) turnModel(ctx context.Context, call SessionAgentCall) (Model, error) {
	if call.ResolveModel != nil {
		m, err := call.ResolveModel(ctx)
		if err != nil {
			return Model{}, err
		}
		if m != nil && m.Model != nil {
			return *m, nil
		}
	}
	return a.largeModel.Get(), nil
}

// convertToToolResult converts a fantasy tool result to a message tool result.

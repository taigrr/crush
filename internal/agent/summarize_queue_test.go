package agent

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/catwalk/pkg/catwalk"
	"github.com/taigrr/crush/internal/session"
	"github.com/taigrr/fantasy"
)

// summarizeTriggerModel answers every Stream with a clean text completion.
// The first call reports usage close to the tiny context window so the
// turn decides to auto-summarize; later calls (the summary and any queued
// follow-ups) report no usage. Each call is reported on streams.
type summarizeTriggerModel struct {
	calls   atomic.Int64
	streams chan int64
}

func (m *summarizeTriggerModel) Provider() string { return "fake" }
func (m *summarizeTriggerModel) Model() string    { return "fake-model" }

func (m *summarizeTriggerModel) Generate(ctx context.Context, call fantasy.Call) (*fantasy.Response, error) {
	return &fantasy.Response{
		Content:      fantasy.ResponseContent{fantasy.TextContent{Text: "title"}},
		FinishReason: fantasy.FinishReasonStop,
	}, nil
}

func (m *summarizeTriggerModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	n := m.calls.Add(1)
	select {
	case m.streams <- n:
	default:
	}
	var usage fantasy.Usage
	if n == 1 {
		usage = fantasy.Usage{InputTokens: 990}
	}
	return func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "1"}) {
			return
		}
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "1", Delta: "done"}) {
			return
		}
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "1"}) {
			return
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop, Usage: usage})
	}, nil
}

func (m *summarizeTriggerModel) GenerateObject(ctx context.Context, call fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return nil, errors.New("not implemented")
}

func (m *summarizeTriggerModel) StreamObject(ctx context.Context, call fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return nil, errors.New("not implemented")
}

// idleGapSessions parks the first sessions.Get that runs while the session
// has no registered active request, once armed. During a turn that only
// happens in the window between the turn releasing its active slot and
// the auto-summarize registering its own.
type idleGapSessions struct {
	session.Service
	agent   atomic.Pointer[sessionAgent]
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
}

func (s *idleGapSessions) Get(ctx context.Context, id string) (session.Session, error) {
	if sa := s.agent.Load(); sa != nil && !sa.isSessionActive(id) {
		park := false
		s.once.Do(func() { park = true })
		if park {
			close(s.entered)
			<-s.gate
		}
	}
	return s.Service.Get(ctx, id)
}

func newSummarizeQueueAgent(t *testing.T) (*sessionAgent, *idleGapSessions, *summarizeTriggerModel, string) {
	t.Helper()
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "s")
	require.NoError(t, err)
	gapped := &idleGapSessions{Service: env.sessions, entered: make(chan struct{}), gate: make(chan struct{})}
	model := &summarizeTriggerModel{streams: make(chan int64, 16)}
	cfg := catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 100}
	sa := NewSessionAgent(SessionAgentOptions{
		LargeModel: Model{Model: model, CatwalkCfg: cfg},
		SmallModel: Model{Model: &finishStreamModel{text: "title"}, CatwalkCfg: cfg},
		IsYolo:     true,
		Sessions:   gapped,
		Messages:   env.messages,
	}).(*sessionAgent)
	gapped.agent.Store(sa)
	return sa, gapped, model, sess.ID
}

// TestRun_AutoSummarizeKeepsTurnActive covers AQ-3 and AQ-5: while a turn
// hands off to its auto-summarize, the session must stay registered as
// active. Otherwise WaitForIdle/IsSessionBusy report idle mid-turn (AQ-5)
// and a second Run becomes active and streams alongside the summary,
// which then overwrites and deletes that turn's cancel func (AQ-3).
func TestRun_AutoSummarizeKeepsTurnActive(t *testing.T) {
	t.Parallel()
	sa, gapped, model, sessionID := newSummarizeQueueAgent(t)

	firstDone := make(chan error, 1)
	go func() {
		_, err := sa.Run(t.Context(), SessionAgentCall{SessionID: sessionID, Prompt: "first"})
		firstDone <- err
	}()

	select {
	case <-gapped.entered:
		assert.True(t, sa.IsSessionBusy(sessionID), "session reported idle while its turn was summarizing")
		secondDone := make(chan struct{})
		go func() {
			defer close(secondDone)
			_, _ = sa.Run(t.Context(), SessionAgentCall{SessionID: sessionID, Prompt: "second"})
		}()
		select {
		case <-secondDone:
		case <-time.After(5 * time.Second):
			t.Fatal("second run neither queued nor finished")
		}
		require.Equal(t, 1, sa.QueuedPrompts(sessionID), "second run must queue behind the summarizing turn")
		close(gapped.gate)
	case err := <-firstDone:
		require.NoError(t, err)
		require.GreaterOrEqual(t, model.calls.Load(), int64(2), "turn never summarized")
		return
	case <-time.After(10 * time.Second):
		t.Fatal("turn never reached the summarize hand-off")
	}
	select {
	case err := <-firstDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("first run never returned")
	}
}

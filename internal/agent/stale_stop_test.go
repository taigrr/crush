package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/catwalk/pkg/catwalk"
	"github.com/taigrr/crush/internal/agent/notify"
	"github.com/taigrr/crush/internal/pubsub"
	"github.com/taigrr/crush/internal/session"
	"github.com/taigrr/fantasy"
)

// promptGate is one hold point of promptGatedModel.
type promptGate struct {
	entered chan struct{}
	release chan struct{}
}

// promptGatedModel streams a clean completion, but a Stream whose prompt
// contains one of its gate tokens first signals entered and then waits for
// release.
type promptGatedModel struct {
	gates map[string]*promptGate
}

func (m *promptGatedModel) Provider() string { return "fake" }
func (m *promptGatedModel) Model() string    { return "fake-model" }

func (m *promptGatedModel) Generate(ctx context.Context, call fantasy.Call) (*fantasy.Response, error) {
	return &fantasy.Response{
		Content:      fantasy.ResponseContent{fantasy.TextContent{Text: "title"}},
		FinishReason: fantasy.FinishReasonStop,
	}, nil
}

func lastUserText(prompt fantasy.Prompt) string {
	for i := len(prompt) - 1; i >= 0; i-- {
		if prompt[i].Role != fantasy.MessageRoleUser {
			continue
		}
		var sb strings.Builder
		for _, part := range prompt[i].Content {
			if text, ok := part.(fantasy.TextPart); ok {
				sb.WriteString(text.Text)
			}
		}
		return sb.String()
	}
	return ""
}

func (m *promptGatedModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	text := lastUserText(call.Prompt)
	for token, gate := range m.gates {
		if strings.Contains(text, token) {
			close(gate.entered)
			select {
			case <-gate.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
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
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
	}, nil
}

func (m *promptGatedModel) GenerateObject(ctx context.Context, call fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return nil, errors.New("not implemented")
}

func (m *promptGatedModel) StreamObject(ctx context.Context, call fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return nil, errors.New("not implemented")
}

// hookMarkFinished runs onFinished (once) inside MarkFinished, which a
// turn calls after releasing its active slot and before dispatching the
// queue.
type hookMarkFinished struct {
	session.Service
	once       sync.Once
	onFinished func()
}

func (s *hookMarkFinished) MarkFinished(ctx context.Context, id string) error {
	s.once.Do(s.onFinished)
	return s.Service.MarkFinished(ctx, id)
}

// TestRun_StaleStopReasonAfterHandOff covers AQ-6: turn A releases its slot,
// a new turn C becomes active before A dispatches, so the prompt B that A
// dequeues queues behind C. A's deferred stop-reason write must not
// overwrite C's "running" while C is still streaming.
func TestRun_StaleStopReasonAfterHandOff(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	gateA := &promptGate{entered: make(chan struct{}), release: make(chan struct{})}
	gateC := &promptGate{entered: make(chan struct{}), release: make(chan struct{})}
	model := &promptGatedModel{gates: map[string]*promptGate{"turn-a": gateA, "turn-c": gateC}}
	hooked := &hookMarkFinished{Service: env.sessions}
	cfg := catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}
	notifier := pubsub.NewBroker[notify.Notification]()
	t.Cleanup(notifier.Shutdown)
	sa := NewSessionAgent(SessionAgentOptions{
		LargeModel: Model{Model: model, CatwalkCfg: cfg},
		SmallModel: Model{Model: &finishStreamModel{text: "title"}, CatwalkCfg: cfg},
		IsYolo:     true,
		Sessions:   hooked,
		Messages:   env.messages,
		Notify:     notifier,
	}).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "s")
	require.NoError(t, err)

	cDone := make(chan struct{})
	hooked.onFinished = func() {
		go func() {
			defer close(cDone)
			_, _ = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "turn-c"})
		}()
		select {
		case <-gateC.entered:
		case <-time.After(5 * time.Second):
			panic(fmt.Sprintf("turn C never streamed: active=%v queued=%v", sa.isSessionActive(sess.ID), sa.QueuedPromptsList(sess.ID)))
		}
	}

	aDone := make(chan struct{})
	go func() {
		defer close(aDone)
		_, _ = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "turn-a"})
	}()
	<-gateA.entered
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, RunID: "run-b", Prompt: "turn-b"})
	require.NoError(t, err)
	require.Equal(t, 1, sa.QueuedPrompts(sess.ID))
	close(gateA.release)

	select {
	case <-aDone:
	case <-time.After(10 * time.Second):
		t.Fatal("turn A never returned")
	}
	got, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, session.StopReasonRunning, got.StopReason, "turn A's stop reason overwrote the streaming turn C")
	require.True(t, sa.IsSessionBusy(sess.ID))

	close(gateC.release)
	select {
	case <-cDone:
	case <-time.After(10 * time.Second):
		t.Fatal("turn C never returned")
	}
}

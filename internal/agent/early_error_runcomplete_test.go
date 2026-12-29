package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/catwalk/pkg/catwalk"
	"github.com/taigrr/crush/internal/agent/notify"
	"github.com/taigrr/crush/internal/pubsub"
)

// TestRun_QueuedPromptEarlyErrorPublishesRunComplete covers AQ-2: a
// queued RunID-bearing prompt that fails before streaming (here: its model
// does not resolve) must still publish its terminal RunComplete; a caller
// such as `crush run` blocks on it, and the backend fallback only covers
// the prompt it dispatched directly.
func TestRun_QueuedPromptEarlyErrorPublishesRunComplete(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	broker := pubsub.NewBroker[notify.RunComplete]()
	t.Cleanup(broker.Shutdown)
	large := &gatedStreamModel{text: "done", gate: make(chan struct{}), entered: make(chan struct{})}
	cfg := catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}
	sa := NewSessionAgent(SessionAgentOptions{
		LargeModel:  Model{Model: large, CatwalkCfg: cfg},
		SmallModel:  Model{Model: &finishStreamModel{text: "title"}, CatwalkCfg: cfg},
		IsYolo:      true,
		Sessions:    env.sessions,
		Messages:    env.messages,
		RunComplete: broker,
	}).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "s")
	require.NoError(t, err)

	subCtx, subCancel := context.WithCancel(t.Context())
	defer subCancel()
	ch := broker.Subscribe(subCtx)

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_, _ = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, RunID: "run-first", Prompt: "first"})
	}()
	select {
	case <-large.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first run never streamed")
	}
	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:    sess.ID,
		RunID:        "run-queued",
		Prompt:       "queued",
		ResolveModel: func(context.Context) (*Model, error) { return nil, errors.New("model gone") },
	})
	require.NoError(t, err)
	require.Equal(t, 1, sa.QueuedPrompts(sess.ID))
	close(large.gate)
	select {
	case <-firstDone:
	case <-time.After(10 * time.Second):
		t.Fatal("first run never returned")
	}

	got := map[string]notify.RunComplete{}
	deadline := time.After(5 * time.Second)
	for len(got) < 2 {
		select {
		case ev := <-ch:
			got[ev.Payload.RunID] = ev.Payload
		case <-deadline:
			t.Fatalf("queued prompt never published its RunComplete, got %v", got)
		}
	}
	require.Contains(t, got["run-queued"].Error, "model gone")
}

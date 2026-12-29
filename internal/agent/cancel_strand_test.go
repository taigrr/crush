package agent

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/catwalk/pkg/catwalk"
	"github.com/taigrr/crush/internal/agent/notify"
	"github.com/taigrr/crush/internal/pubsub"
)

// TestRun_CancelOnEntryHandsOffQueue covers AQ-4: a dequeued prompt that
// is canceled on entry (a Cancel landed between the dispatch hand-off and
// the recursive Run) must still hand off the rest of the queue. The prompt
// queued behind it was already queued when Cancel ran, so per Cancel's
// contract it still runs instead of sitting in an idle session's queue.
func TestRun_CancelOnEntryHandsOffQueue(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	broker := pubsub.NewBroker[notify.RunComplete]()
	t.Cleanup(broker.Shutdown)
	cfg := catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}
	sa := NewSessionAgent(SessionAgentOptions{
		LargeModel:  Model{Model: &finishStreamModel{text: "done"}, CatwalkCfg: cfg},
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

	// State right after dispatchNextQueued handed "head" off (fresh
	// accept) while "behind" stays queued, then a Cancel arrived.
	sa.messageQueue.Set(sess.ID, []SessionAgentCall{{SessionID: sess.ID, RunID: "run-behind", Prompt: "behind", acceptSeq: 1}})
	head := SessionAgentCall{SessionID: sess.ID, RunID: "run-head", Prompt: "head", Accepted: sa.BeginAccepted(sess.ID)}
	sa.Cancel(sess.ID)

	_, err = sa.Run(t.Context(), head)
	require.NoError(t, err)
	require.Equal(t, 0, sa.QueuedPrompts(sess.ID), "queue stranded after a cancel-on-entry")

	got := map[string]notify.RunComplete{}
	for len(got) < 2 {
		select {
		case ev := <-ch:
			got[ev.Payload.RunID] = ev.Payload
		case <-time.After(5 * time.Second):
			t.Fatalf("missing RunComplete events, got %v", got)
		}
	}
	require.True(t, got["run-head"].Cancelled)
	require.False(t, got["run-behind"].Cancelled)
	require.Equal(t, "done", got["run-behind"].Text)
}

// TestSummarize_CancelHandsOffQueue covers the manual /summarize half of
// AQ-4: canceling a summarize must not strand prompts queued behind it.
func TestSummarize_CancelHandsOffQueue(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "s")
	require.NoError(t, err)
	model := &cancelableGatedStreamModel{entered: make(chan struct{})}
	sa := newStopReasonAgent(t, env, &finishStreamModel{text: "hello"})
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "seed"})
	require.NoError(t, err)
	sa.largeModel.Set(Model{Model: model, CatwalkCfg: sa.largeModel.Get().CatwalkCfg})

	sumDone := make(chan error, 1)
	go func() { sumDone <- sa.Summarize(t.Context(), sess.ID, nil, nil) }()
	select {
	case <-model.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("summarize never streamed")
	}
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "queued"})
	require.NoError(t, err)
	require.Equal(t, 1, sa.QueuedPrompts(sess.ID))

	sa.Cancel(sess.ID)
	select {
	case <-sumDone:
	case <-time.After(10 * time.Second):
		t.Fatal("summarize never returned")
	}
	require.Equal(t, 0, sa.QueuedPrompts(sess.ID), "queued prompt stranded after a canceled summarize")
	require.False(t, sa.IsSessionBusy(sess.ID))
}

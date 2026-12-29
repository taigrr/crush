package agent

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/catwalk/pkg/catwalk"
	"github.com/taigrr/crush/internal/agent/notify"
	"github.com/taigrr/crush/internal/pubsub"
)

// TestIsSessionBusy_DuringQueueHandOff covers HL-1: between a turn
// releasing its active slot and dispatchNextQueued reserving an accept for
// the queued follow-up, IsSessionBusy must stay true. `crush session wait`
// and MCP wait poll it and would otherwise return the finished turn while
// the follow-up is still queued.
func TestIsSessionBusy_DuringQueueHandOff(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	gateA := &promptGate{entered: make(chan struct{}), release: make(chan struct{})}
	model := &promptGatedModel{gates: map[string]*promptGate{"turn-a": gateA}}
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

	var busyInGap, activeInGap bool
	hooked.onFinished = func() {
		activeInGap = sa.isSessionActive(sess.ID)
		busyInGap = sa.IsSessionBusy(sess.ID)
	}

	aDone := make(chan struct{})
	go func() {
		defer close(aDone)
		_, _ = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "turn-a"})
	}()
	<-gateA.entered
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, RunID: "run-b", Prompt: "turn-b"})
	require.NoError(t, err)
	close(gateA.release)
	select {
	case <-aDone:
	case <-time.After(10 * time.Second):
		t.Fatal("turn A never returned")
	}
	require.False(t, activeInGap, "hook must run after the slot is released")
	require.True(t, busyInGap, "session reported idle while a follow-up was queued")
}

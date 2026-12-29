package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/session"
)

// gatedGetSessions blocks the first Get call until gate is closed so a
// test can park a turn between admission and its first DB read.
type gatedGetSessions struct {
	session.Service
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
}

func (s *gatedGetSessions) Get(ctx context.Context, id string) (session.Session, error) {
	first := false
	s.once.Do(func() { first = true })
	if first {
		close(s.entered)
		<-s.gate
	}
	return s.Service.Get(ctx, id)
}

// TestRun_InProcessAdmissionIsAtomic covers TURN-1: an in-process Run (no
// accept reservation) that has passed the busy check must already be
// registered as active, so a second Run for the same session queues
// behind it instead of streaming concurrently.
func TestRun_InProcessAdmissionIsAtomic(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "s")
	require.NoError(t, err)
	gated := &gatedGetSessions{Service: env.sessions, entered: make(chan struct{}), gate: make(chan struct{})}
	env.sessions = gated
	large := &gatedStreamModel{text: "done", gate: make(chan struct{}), entered: make(chan struct{})}
	sa := newStopReasonAgent(t, env, large)

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_, _ = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "first"})
	}()
	select {
	case <-gated.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first run never reached sessions.Get")
	}

	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		_, _ = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "second"})
	}()
	select {
	case <-secondDone:
		require.Equal(t, 1, sa.QueuedPrompts(sess.ID), "second run must queue behind the admitted first run")
	case <-large.entered:
		t.Fatal("second run streamed while the first was already admitted")
	case <-time.After(5 * time.Second):
		t.Fatal("second run neither queued nor streamed")
	}

	close(gated.gate)
	close(large.gate)
	select {
	case <-firstDone:
	case <-time.After(10 * time.Second):
		t.Fatal("first run never returned")
	}
	<-secondDone
}

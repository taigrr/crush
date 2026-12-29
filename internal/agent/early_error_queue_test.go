package agent

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/session"
)

// failFirstGetSessions parks the first sessions.Get until gate is closed
// and then fails it, so a turn errors out after it became active but
// before it streamed.
type failFirstGetSessions struct {
	session.Service
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
}

var errInjectedGet = errors.New("injected sessions.Get failure")

func (s *failFirstGetSessions) Get(ctx context.Context, id string) (session.Session, error) {
	first := false
	s.once.Do(func() { first = true })
	if first {
		close(s.entered)
		<-s.gate
		return session.Session{}, errInjectedGet
	}
	return s.Service.Get(ctx, id)
}

// TestRun_EarlyErrorHandsOffToQueuedPrompt covers AQ-1: a turn that fails
// after becoming active but before streaming must still hand off to a
// prompt queued behind it, instead of leaving it in an idle session's
// queue.
func TestRun_EarlyErrorHandsOffToQueuedPrompt(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "s")
	require.NoError(t, err)
	failing := &failFirstGetSessions{Service: env.sessions, entered: make(chan struct{}), gate: make(chan struct{})}
	env.sessions = failing
	large := &gatedStreamModel{text: "done", gate: make(chan struct{}), entered: make(chan struct{})}
	close(large.gate)
	sa := newStopReasonAgent(t, env, large)

	firstDone := make(chan error, 1)
	go func() {
		_, err := sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "first"})
		firstDone <- err
	}()
	select {
	case <-failing.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first run never reached sessions.Get")
	}

	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "second"})
	require.NoError(t, err)
	require.Equal(t, 1, sa.QueuedPrompts(sess.ID))

	close(failing.gate)
	select {
	case <-firstDone:
	case <-time.After(10 * time.Second):
		t.Fatal("first run never returned")
	}
	require.Equal(t, 0, sa.QueuedPrompts(sess.ID), "queued prompt stranded after the turn failed early")
	require.False(t, sa.IsSessionBusy(sess.ID))
	select {
	case <-large.entered:
	default:
		t.Fatal("queued prompt never ran")
	}
}

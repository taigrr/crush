package backend

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/fork"
)

// fakeForks records Fork calls.
type fakeForks struct {
	fork.Service
	calls int
}

func (f *fakeForks) Fork(context.Context, fork.ForkParams) (*fork.ForkResult, error) {
	f.calls++
	return &fork.ForkResult{}, nil
}

// TestForkConversation_RefusesRestoreWhileBusy reproduces WT-4: a fork
// without a worktree restores the snapshot into the workspace directory,
// which clobbered files under any running turn.
func TestForkConversation_RefusesRestoreWhileBusy(t *testing.T) {
	t.Parallel()
	b, _ := newTestBackend(t)
	coord := &busyCoordinator{busy: map[string]bool{"OTHER": true}}
	ws := insertAgentWorkspace(t, b, coord)
	forks := &fakeForks{}
	ws.Forks = forks

	_, err := b.ForkConversation(t.Context(), ws.ID, fork.ForkParams{SessionID: "S1", MessageID: "M1"})
	require.ErrorIs(t, err, ErrForkRestoreBusy)
	require.Zero(t, forks.calls, "fork must not restore into the workspace under a running turn")

	// A worktree fork restores into a fresh directory and is allowed.
	ws.Worktrees = &fakeWorktrees{}
	_, err = b.ForkConversation(t.Context(), ws.ID, fork.ForkParams{SessionID: "S1", MessageID: "M1", CreateWorktree: true})
	require.NoError(t, err)

	// Once idle, an in-place fork goes through.
	coord.busy = nil
	_, err = b.ForkConversation(t.Context(), ws.ID, fork.ForkParams{SessionID: "S1", MessageID: "M1"})
	require.NoError(t, err)
	require.Equal(t, 2, forks.calls)
}

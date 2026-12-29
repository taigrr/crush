package backend

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/worktree"
)

// busyCoordinator reports a fixed set of sessions as running a turn.
type busyCoordinator struct {
	recordingCoordinator
	busy map[string]bool
}

func (c *busyCoordinator) IsBusy() bool                 { return len(c.busy) > 0 }
func (c *busyCoordinator) IsSessionBusy(id string) bool { return c.busy[id] }

// fakeWorktrees serves one worktree and records deletes.
type fakeWorktrees struct {
	worktree.Service
	wt      *worktree.Worktree
	deleted []string
}

func (f *fakeWorktrees) IsEnabled() bool { return true }

func (f *fakeWorktrees) Get(context.Context, string) (*worktree.Worktree, error) {
	if f.wt == nil {
		return nil, worktree.ErrWorktreeNotFound
	}
	return f.wt, nil
}

func (f *fakeWorktrees) Delete(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}

// TestDeleteWorktree_RefusesActiveWorktreeOfBusySession reproduces WT-2:
// deleting the active worktree of a session with a running turn removed
// the directory the turn's tools resolve as their cwd.
func TestDeleteWorktree_RefusesActiveWorktreeOfBusySession(t *testing.T) {
	t.Parallel()
	b, _ := newTestBackend(t)
	coord := &busyCoordinator{busy: map[string]bool{"S1": true}}
	ws := insertAgentWorkspace(t, b, coord)
	wts := &fakeWorktrees{wt: &worktree.Worktree{ID: "W1", SessionID: "S1", IsActive: true}}
	ws.Worktrees = wts

	err := b.DeleteWorktree(t.Context(), ws.ID, "W1")
	require.ErrorIs(t, err, ErrWorktreeBusy)
	require.Empty(t, wts.deleted, "busy session's active worktree must not be removed")

	// Once the turn ends, Delete goes through.
	coord.busy = nil
	require.NoError(t, b.DeleteWorktree(t.Context(), ws.ID, "W1"))
	require.Equal(t, []string{"W1"}, wts.deleted)
}

// TestDeleteWorktree_InactiveWorktreeOfBusySession checks that only the
// active worktree, which tools resolve as cwd, is protected.
func TestDeleteWorktree_InactiveWorktreeOfBusySession(t *testing.T) {
	t.Parallel()
	b, _ := newTestBackend(t)
	coord := &busyCoordinator{busy: map[string]bool{"S1": true}}
	ws := insertAgentWorkspace(t, b, coord)
	wts := &fakeWorktrees{wt: &worktree.Worktree{ID: "W1", SessionID: "S1"}}
	ws.Worktrees = wts

	require.NoError(t, b.DeleteWorktree(t.Context(), ws.ID, "W1"))
	require.Equal(t, []string{"W1"}, wts.deleted)
}

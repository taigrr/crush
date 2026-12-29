package backend

import (
	"context"
	"errors"

	"github.com/taigrr/crush/internal/fork"
)

// ErrForksDisabled is returned when fork service is not available.
var ErrForksDisabled = errors.New("fork service not available")

// ForkConversation creates a fork of a conversation.
func (b *Backend) ForkConversation(ctx context.Context, workspaceID string, params fork.ForkParams) (*fork.ForkResult, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}
	if ws.Forks == nil {
		return nil, ErrForksDisabled
	}
	// Without a worktree, Fork restores the snapshot into the workspace
	// directory itself, which would rewrite files under any running turn.
	inWorktree := params.CreateWorktree && ws.Worktrees != nil && ws.Worktrees.IsEnabled()
	if !inWorktree && ws.AgentCoordinator != nil && ws.AgentCoordinator.IsBusy() {
		return nil, ErrForkRestoreBusy
	}
	return ws.Forks.Fork(ctx, params)
}

// ErrForkRestoreBusy is returned when a fork would restore a snapshot into
// the workspace directory while a turn is running there.
var ErrForkRestoreBusy = errors.New("cannot restore fork snapshot into the workspace while a session is running")

package backend

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/session"
)

func TestDetachedStopReasonTreatsRunningAsInterrupted(t *testing.T) {
	t.Parallel()
	require.Equal(t, "interrupted", detachedStopReason("running"))
	require.Equal(t, "completed", detachedStopReason("completed"))
	require.Empty(t, detachedStopReason(""))
}

// ownedSessions serves one live session owned by this node.
type ownedSessions struct{ session.Service }

func (ownedSessions) Get(_ context.Context, id string) (session.Session, error) {
	return session.Session{ID: id}, nil
}

// SW-5: the session tool documents that cancel "aborts the session's
// current turn and drops its queued prompts"; the queue must be cleared,
// not just the active turn stopped.
func TestHandleSessionControl_CancelDropsQueued(t *testing.T) {
	t.Parallel()
	b, _ := newTestBackend(t)
	coord := &recordingCoordinator{}
	ws := insertAgentWorkspace(t, b, coord)
	ws.Sessions = ownedSessions{}

	_, err := b.HandleSessionControl(t.Context(), SessionControlRequest{WorkspaceID: ws.ID, SessionID: "S1"}, true)
	require.NoError(t, err)
	require.Equal(t, []string{"S1"}, coord.cancelCalls)
	require.Equal(t, []string{"S1"}, coord.clearCalls, "cancel must drop queued prompts")
}

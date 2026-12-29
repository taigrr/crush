package backend

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/session"
)

// replicaSessions serves one archived row owned by another node and
// records whether anything tried to unarchive it.
type replicaSessions struct {
	session.Service
	unarchived bool
}

func (r *replicaSessions) Get(_ context.Context, id string) (session.Session, error) {
	return session.Session{ID: id, OwnerNode: "other-node", ArchivedAt: 1}, nil
}

func (r *replicaSessions) Unarchive(context.Context, string) error {
	r.unarchived = true
	return nil
}

// SW-2: lookup picked this node as owner, then the session moved away
// before delivery. The local send must not write the now read-only
// replica row.
func TestSwarmSendLocal_DoesNotUnarchiveReplica(t *testing.T) {
	t.Parallel()
	b, _ := newTestBackend(t)
	ws := insertAgentWorkspace(t, b, newBlockingCoordinator())
	rows := &replicaSessions{}
	ws.Sessions = rows

	_, err := b.swarmSendLocal(t.Context(), "", SwarmLookupResult{WorkspaceID: ws.ID, SessionID: "S1"}, proto.SwarmMessage{Text: "hi"})
	require.ErrorIs(t, err, ErrSessionNotOwned)
	require.False(t, rows.unarchived, "replica row must not be unarchived")
}

// SW-3: a local send whose sender session cannot be found must be
// refused instead of keeping the caller-supplied identity.
func TestSwarmSend_UnknownSenderRefused(t *testing.T) {
	t.Parallel()
	b, _ := newTestBackend(t)
	ws := insertAgentWorkspace(t, b, newBlockingCoordinator())

	_, err := b.SwarmSend(t.Context(), "ghost", SwarmLookupResult{WorkspaceID: ws.ID, SessionID: "S1"},
		proto.SwarmMessage{Text: "hi", SenderSessionID: "boss", SenderColor: "gold", SenderAnimal: "eagle"})
	require.ErrorIs(t, err, ErrSwarmSenderUnknown)
}

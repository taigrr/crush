package backend_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/backend"
	"github.com/taigrr/crush/internal/proto"
)

// owners counts the nodes whose copy of the session is writable there:
// owner_node NULL (or the node itself) and not marked moved.
func owners(t *testing.T, p *movePair, targetRoot string) int {
	t.Helper()
	n := 0
	check := func(dataDir, self string) {
		owner, moved := sessionRow(t, dataDir, p.session.ID)
		if (!owner.Valid || owner.String == "" || owner.String == self) && !moved.Valid {
			n++
		}
	}
	check(filepath.Join(p.root, ".crush"), p.a.id)
	check(filepath.Join(targetRoot, ".crush"), p.b.id)
	return n
}

// TestMoveNeverHasTwoOwners covers REP-1: between the destination's
// import and the source's release both nodes must not own the session.
func TestMoveNeverHasTwoOwners(t *testing.T) {
	p := newMovePair(t)
	var during int
	p.aToB.afterImport = func(res proto.TransferImportResponse, err error) (proto.TransferImportResponse, error) {
		require.NoError(t, err)
		during = owners(t, p, res.Root)
		return res, err
	}
	res, err := p.move(t.Context())
	require.NoError(t, err)
	require.LessOrEqual(t, during, 1, "both nodes owned the session before the source released it")
	require.Equal(t, 1, owners(t, p, res.Root))
	owner, _ := sessionRow(t, filepath.Join(res.Root, ".crush"), p.session.ID)
	require.Equal(t, sql.NullString{}, owner, "the destination owns the session after the move")
}

// TestMoveSendFailureKeepsOneOwner covers REP-2: when the import landed
// but its response was lost, the source keeps the session and the
// destination must not own it as well.
func TestMoveSendFailureKeepsOneOwner(t *testing.T) {
	p := newMovePair(t)
	var targetRoot string
	p.aToB.afterImport = func(res proto.TransferImportResponse, err error) (proto.TransferImportResponse, error) {
		require.NoError(t, err)
		targetRoot = res.Root
		return proto.TransferImportResponse{}, errors.New("connection reset")
	}
	_, err := p.move(t.Context())
	require.Error(t, err)
	require.Equal(t, 1, owners(t, p, targetRoot), "a failed move left two owners")

	// Only the node that owns the imported copy may hand it over.
	_, err = p.b.b.ClaimTransfer(t.Context(), proto.TransferClaimRequest{SessionID: p.session.ID, Root: targetRoot, SourceNodeID: "node-x"})
	require.ErrorIs(t, err, backend.ErrSessionNotOwned)
	require.Equal(t, 1, owners(t, p, targetRoot))
}

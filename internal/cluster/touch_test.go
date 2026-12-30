package cluster

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func touchFixture(t *testing.T) (*Node, Member) {
	t.Helper()
	n := newTestNode(t, "v1.1.0")
	_, err := n.Init([]Endpoint{{Kind: EndpointDirect, Addr: freeAddr(t)}})
	require.NoError(t, err)
	return n, addFakeMember(t, n, "mini3", freeAddr(t))
}

func recordedRelease(t *testing.T, n *Node, m Member) string {
	t.Helper()
	st, err := n.Store().Snapshot()
	require.NoError(t, err)
	got, ok := st.Member(m.NodeID)
	require.True(t, ok)
	return got.Version
}

// A request from the member's old process that arrives after its new
// process reported must not write the old release back.
func TestTouchIgnoresStaleProcess(t *testing.T) {
	t.Parallel()
	n, m := touchFixture(t)
	n.touch(m.NodeID, "v1.1.0", "200")
	n.touch(m.NodeID, "v1.0.0", "100")
	require.Equal(t, "v1.1.0", recordedRelease(t, n, m))
}

// A deliberate downgrade restarts the member on an older release; its new
// process must be recorded.
func TestTouchRecordsDowngrade(t *testing.T) {
	t.Parallel()
	n, m := touchFixture(t)
	n.touch(m.NodeID, "v1.1.0", "100")
	n.touch(m.NodeID, "v1.0.0", "200")
	require.Equal(t, "v1.0.0", recordedRelease(t, n, m))
	n.touch(m.NodeID, "v1.1.0", "100")
	require.Equal(t, "v1.0.0", recordedRelease(t, n, m))
}

// Peers that send no epoch keep the previous last-writer-wins behaviour.
func TestTouchWithoutEpoch(t *testing.T) {
	t.Parallel()
	n, m := touchFixture(t)
	n.touch(m.NodeID, "v1.1.0", "")
	n.touch(m.NodeID, "v1.0.0", "")
	require.Equal(t, "v1.0.0", recordedRelease(t, n, m))
}

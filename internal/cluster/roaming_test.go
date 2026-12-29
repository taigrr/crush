package cluster

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// setMemberEndpoints overwrites n's stored endpoints for member id, as a
// stale join-time record would look after the member roamed.
func setMemberEndpoints(t *testing.T, n *Node, id string, eps []Endpoint) {
	t.Helper()
	require.NoError(t, n.store.Update(func(st *State) error {
		for i := range st.Members {
			if st.Members[i].NodeID == id {
				st.Members[i].Endpoints = eps
			}
		}
		return nil
	}))
	n.forgetEndpoint(id)
}

func memberOf(t *testing.T, n *Node, id string) Member {
	t.Helper()
	m, err := n.MemberByID(id)
	require.NoError(t, err)
	return m
}

func direct(addr string) Endpoint { return Endpoint{Kind: EndpointDirect, Addr: addr} }

// blackhole accepts TCP connections and never answers, like an address
// on a network this node has left whose packets are silently dropped.
func blackhole(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()
	return ln.Addr().String()
}

// A stale address of a member that now reaches a different member must
// never count as reaching the member: ping reports the mismatch.
func TestPingFlagsStaleAddressReassignedToAnotherMember(t *testing.T) {
	t.Parallel()
	nodes, _ := pairedTrio(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	setMemberEndpoints(t, a, b.Identity().ID, []Endpoint{direct(c.Listening())})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res := a.PingMember(ctx, memberOf(t, a, b.Identity().ID))
	require.Error(t, res.Err)
	require.ErrorIs(t, res.Err, errWrongPeer)
	require.Equal(t, c.Identity().Name, res.WrongPeer)

	err := a.callMember(ctx, memberOf(t, a, b.Identity().ID), http.MethodGet, "/cluster/v1/members", nil, &membersBody{})
	require.ErrorIs(t, err, errWrongPeer)
}

// A stale address of a member that now reaches the caller itself (mini2
// took over mini3's old LAN address) is a mismatch, not a 0 ms success.
func TestPingFlagsStaleAddressReassignedToSelf(t *testing.T) {
	t.Parallel()
	nodes, _ := pairedTrio(t)
	a, b := nodes[0], nodes[1]
	setMemberEndpoints(t, a, b.Identity().ID, []Endpoint{direct(a.Listening())})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res := a.PingMember(ctx, memberOf(t, a, b.Identity().ID))
	require.ErrorIs(t, res.Err, errWrongPeer)
	require.Equal(t, a.Identity().Name, res.WrongPeer)
}

// When a stale address answers as another node but a later endpoint
// reaches the member, the call succeeds through the right one.
func TestCallSkipsWrongPeerEndpoint(t *testing.T) {
	t.Parallel()
	nodes, _ := pairedTrio(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	setMemberEndpoints(t, a, b.Identity().ID, []Endpoint{direct(c.Listening()), direct(b.Listening())})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res := a.PingMember(ctx, memberOf(t, a, b.Identity().ID))
	require.NoError(t, res.Err)
	require.Equal(t, b.Identity().ID, res.Info.NodeID)
	require.Equal(t, b.Listening(), res.Endpoint)
}

// A dead first endpoint must not use up the timeout when a later one
// works.
func TestDeadFirstEndpointDoesNotExhaustTimeout(t *testing.T) {
	t.Parallel()
	nodes, _ := pairedTrio(t)
	a, b := nodes[0], nodes[1]
	setMemberEndpoints(t, a, b.Identity().ID, []Endpoint{direct(blackhole(t)), direct(b.Listening())})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := time.Now()
	var body membersBody
	err := a.callMember(ctx, memberOf(t, a, b.Identity().ID), http.MethodGet, "/cluster/v1/members", nil, &body)
	require.NoError(t, err)
	require.Less(t, time.Since(start), 6*time.Second, "the dead endpoint used up the budget")
	require.NotEmpty(t, body.Members)
}

// A member whose address changes re-advertises it; peers pick it up and
// calls to the member succeed within a bound, and the new set survives
// a restart.
func TestRoamedMemberIsReachableAtNewAddress(t *testing.T) {
	t.Parallel()
	nodes, _ := pairedTrio(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	require.NoError(t, b.SetEndpointsPinned(false))
	// b learns of c from a's announcement, which may still be in flight.
	require.Eventually(t, func() bool { return hasMember(t, b, c.Identity().ID) }, 10*time.Second, 20*time.Millisecond)

	// b roams: its old address goes dead and it comes back elsewhere.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	stopCtx, stopCancel := context.WithTimeout(ctx, time.Second)
	_ = b.Stop(stopCtx) // Open peer connections may outlive the grace.
	stopCancel()
	require.NoError(t, b.Start("127.0.0.1:0"))
	newAddr := b.Listening()
	detect := detectFunc(func(int) []Endpoint { return []Endpoint{direct(newAddr)} })
	b.detectHook.Store(&detect)

	start := time.Now()
	res, err := b.RefreshEndpoints(ctx, false)
	require.NoError(t, err)
	require.True(t, res.Changed)
	require.Empty(t, res.Errors)
	for _, peer := range []*Node{a, c} {
		// The push normally lands at once; a peer it missed learns the
		// set from its next gossip pull from b.
		require.Eventually(t, func() bool {
			return memberOf(t, peer, b.Identity().ID).EndpointsVersion == res.Version
		}, 8*time.Second, 20*time.Millisecond)
		got := peer.PingMember(ctx, memberOf(t, peer, b.Identity().ID))
		require.NoError(t, got.Err)
		require.Equal(t, newAddr, got.Endpoint)
	}
	require.Less(t, time.Since(start), 10*time.Second)

	reopened, err := OpenStore(a.Store().Dir())
	require.NoError(t, err)
	st, err := reopened.Snapshot()
	require.NoError(t, err)
	m, _ := st.Member(b.Identity().ID)
	require.Equal(t, direct(newAddr), m.Endpoints[0])

	// Nothing changed: no new version.
	again, err := b.RefreshEndpoints(ctx, false)
	require.NoError(t, err)
	require.False(t, again.Changed)
	require.Equal(t, res.Version, again.Version)
}

// Gossip carries a member's re-advertised endpoints when pulled from the
// member itself, instead of keeping the stored ones.
func TestGossipPropagatesNewerEndpointsFromOwner(t *testing.T) {
	t.Parallel()
	nodes, _ := pairedTrio(t)
	a, b := nodes[0], nodes[1]
	bm := memberOf(t, a, b.Identity().ID)
	moved := bm
	moved.Endpoints = []Endpoint{direct("192.0.2.7:7731")}
	moved.EndpointsVersion = 5
	require.NoError(t, a.mergeGossip(bm, membersBody{Members: []Member{moved}}))
	require.Equal(t, moved.Endpoints, memberOf(t, a, b.Identity().ID).Endpoints)

	// An older version from the owner never goes back.
	stale := moved
	stale.Endpoints = []Endpoint{direct("192.0.2.1:7731")}
	stale.EndpointsVersion = 4
	require.NoError(t, a.mergeGossip(bm, membersBody{Members: []Member{stale}}))
	require.Equal(t, moved.Endpoints, memberOf(t, a, b.Identity().ID).Endpoints)
}

// No member can rewrite another member's endpoints, by announcement or
// gossip, whatever version it claims.
func TestMemberCannotRewriteAnothersEndpoints(t *testing.T) {
	t.Parallel()
	nodes, _ := pairedTrio(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	want := memberOf(t, a, b.Identity().ID).Endpoints
	forged := memberOf(t, c, b.Identity().ID)
	forged.Endpoints = []Endpoint{direct(c.Listening())}
	forged.EndpointsVersion = 1 << 62

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.callMember(ctx, memberOf(t, c, a.Identity().ID), http.MethodPost, "/cluster/v1/members", membersBody{Members: []Member{forged}}, nil))
	require.Equal(t, want, memberOf(t, a, b.Identity().ID).Endpoints)

	require.NoError(t, a.mergeGossip(memberOf(t, a, c.Identity().ID), membersBody{Members: []Member{forged}}))
	require.Equal(t, want, memberOf(t, a, b.Identity().ID).Endpoints)
}

// A record without a version (an older member) never replaces endpoints
// learned with one, and explicit endpoints are never re-detected.
func TestEndpointsCompatAndPinning(t *testing.T) {
	t.Parallel()
	stored := Member{NodeID: "b", Endpoints: []Endpoint{direct("10.0.0.97:7731")}, EndpointsVersion: 9}
	legacy := Member{NodeID: "b", Endpoints: []Endpoint{direct("192.168.9.240:7731")}}
	eps, v := mergeEndpoints("b", "b", stored, legacy)
	require.Equal(t, stored.Endpoints, eps)
	require.EqualValues(t, 9, v)

	n := newTestNode(t, "v1.0.0")
	addr := freeAddr(t)
	_, err := n.Init([]Endpoint{direct(addr)})
	require.NoError(t, err)
	require.NoError(t, n.SetEndpointsPinned(true))
	detect := detectFunc(func(int) []Endpoint { return []Endpoint{direct("192.0.2.9:1")} })
	n.detectHook.Store(&detect)
	res, err := n.RefreshEndpoints(t.Context(), false)
	require.NoError(t, err)
	require.True(t, res.Pinned)
	require.False(t, res.Changed)
	require.Equal(t, []Endpoint{direct(addr)}, memberOf(t, n, n.Identity().ID).Endpoints)

	// A legacy self row on loopback was configured explicitly.
	require.True(t, legacyPinned(Member{Endpoints: []Endpoint{direct(addr)}}))
	require.True(t, legacyPinned(Member{Endpoints: []Endpoint{direct("mini3.lan:7731")}}))
	require.False(t, legacyPinned(Member{Endpoints: []Endpoint{direct("192.168.9.240:7731")}}))
	require.False(t, legacyPinned(Member{Endpoints: []Endpoint{direct("mini3.lan:7731")}, EndpointsVersion: 1}))
}

// A request routed to a cached address now held by another member never
// reaches that member, even over a pooled connection, and is re-sent to
// the right one only because it was never sent.
func TestWrongPeerNeverReceivesRequest(t *testing.T) {
	t.Parallel()
	nodes, _ := pairedTrio(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Warm a pooled connection from a to c.
	require.NoError(t, a.callMember(ctx, memberOf(t, a, c.Identity().ID), http.MethodGet, "/cluster/v1/members", nil, &membersBody{}))

	setMemberEndpoints(t, a, b.Identity().ID, []Endpoint{direct(c.Listening()), direct(b.Listening())})
	a.endpoints.set(b.Identity().ID, endpointEntry{addr: c.Listening(), measured: time.Now(), key: "stale"})
	err := a.callMember(ctx, memberOf(t, a, b.Identity().ID), http.MethodPost, "/cluster/v1/leave", struct{}{}, nil)
	require.NoError(t, err)
	require.True(t, hasMember(t, c, a.Identity().ID), "the wrong node acted on the request")
	require.False(t, hasMember(t, b, a.Identity().ID))
	got, ok := a.endpoints.get(b.Identity().ID)
	require.True(t, ok)
	require.Equal(t, b.Listening(), got.addr)
}

package cluster

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

// pairedTrio builds three approved members, each with an advertised
// mesh endpoint, and returns them with their mesh addresses.
func pairedTrio(t testing.TB) ([]*Node, []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	nodes := []*Node{newTestNode(t, "v1.0.0"), newTestNode(t, "v1.0.0"), newTestNode(t, "v1.0.0")}
	meshAddrs := []string{freeAddr(t), freeAddr(t), freeAddr(t)}

	apiA := freeAddr(t)
	token, err := nodes[0].Init([]Endpoint{
		{Kind: EndpointDirect, Addr: apiA},
		{Kind: EndpointNATS, Addr: meshAddrs[0]},
	})
	require.NoError(t, err)
	require.NoError(t, nodes[0].Start(apiA))

	for i := 1; i < 3; i++ {
		joiner := nodes[i]
		api := freeAddr(t)
		done := make(chan error, 1)
		go func() {
			done <- joiner.Join(ctx, nodes[0].Listening(), token, JoinOptions{
				Endpoints: []Endpoint{
					{Kind: EndpointDirect, Addr: api},
					{Kind: EndpointNATS, Addr: meshAddrs[i]},
				},
				PollInterval: 20 * time.Millisecond,
				OnPending: func(string) {
					go func() { _, _ = nodes[0].Approve(ctx, joiner.Identity().ID) }()
				},
			})
		}()
		require.NoError(t, <-done)
		require.NoError(t, joiner.Start(api))
	}
	return nodes, meshAddrs
}

func TestMeshDeliversAcrossNodes(t *testing.T) {
	t.Parallel()
	nodes, addrs := pairedTrio(t)
	var meshes []*Mesh
	for i, n := range nodes {
		m, err := n.StartMesh(addrs[i])
		require.NoError(t, err)
		t.Cleanup(m.Close)
		meshes = append(meshes, m)
	}
	require.Eventually(t, func() bool {
		for _, m := range meshes {
			if m.NumRoutes() < 2 {
				return false
			}
		}
		return true
	}, 15*time.Second, 50*time.Millisecond)

	got := make(chan string, 1)
	_, err := meshes[2].Subscribe("crush.test", func(msg *nats.Msg) { got <- string(msg.Data) })
	require.NoError(t, err)
	require.NoError(t, meshes[2].Conn().Flush())

	_, err = meshes[1].Subscribe("crush.echo", func(msg *nats.Msg) { _ = msg.Respond(append([]byte("echo:"), msg.Data...)) })
	require.NoError(t, err)
	require.NoError(t, meshes[1].Conn().Flush())

	require.Eventually(t, func() bool {
		_ = meshes[0].Conn().Publish("crush.test", []byte("hello"))
		select {
		case v := <-got:
			return v == "hello"
		case <-time.After(100 * time.Millisecond):
			return false
		}
	}, 10*time.Second, 50*time.Millisecond)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// The echo subscription on node 1 propagates independently of the
	// subscription on node 2. Retry only until node 0 sees a responder.
	for {
		rsp, err := meshes[0].Request(ctx, "crush.echo", []byte("ping"))
		if !errors.Is(err, nats.ErrNoResponders) {
			require.NoError(t, err)
			require.Equal(t, "echo:ping", string(rsp.Data))
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func TestMeshRejectsNonMembers(t *testing.T) {
	t.Parallel()
	nodes, addrs := pairedTrio(t)
	m0, err := nodes[0].StartMesh(addrs[0])
	require.NoError(t, err)
	t.Cleanup(m0.Close)

	// A node holding the key but never approved presents a valid
	// certificate; the mesh must still refuse the TLS handshake.
	st, err := nodes[0].Store().Snapshot()
	require.NoError(t, err)
	outsider := newTestNode(t, "v1.0.0")
	cert, err := IssueNodeCert(st.ClusterID, st.Key, outsider.Identity())
	require.NoError(t, err)
	_, clientTLS := tlsConfigs(
		func() (*tlsCertificate, error) { return &cert, nil },
		func() [][]byte { return [][]byte{st.Key} },
	)
	require.Eventually(t, func() bool {
		c, err := net.DialTimeout("tcp", addrs[0], time.Second)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}, 5*time.Second, 50*time.Millisecond)
	conn, err := tlsDial(addrs[0], clientTLS)
	if err == nil {
		// TLS 1.3 reports client-cert rejection on first read.
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, err = conn.Read(make([]byte, 1))
		_ = conn.Close()
	}
	require.Error(t, err)
}

// TestMeshRoutesOverLaterEndpoint reproduces a field outage: each member's
// first advertised mesh address is unreachable from the other (a LAN
// address on a network the peer is not on) while a later one works.
// Membership calls probe every endpoint and saw both nodes online, but
// the mesh only ever dialed the first address, so no route formed and
// swarm delivery failed.
func TestMeshRoutesOverLaterEndpoint(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	a, b := newTestNode(t, "v1.0.0"), newTestNode(t, "v1.0.0")
	meshA, meshB := freeAddr(t), freeAddr(t)
	deadA, deadB := freeAddr(t), freeAddr(t)

	apiA := freeAddr(t)
	token, err := a.Init([]Endpoint{
		{Kind: EndpointDirect, Addr: apiA},
		{Kind: EndpointNATS, Addr: deadA},
		{Kind: EndpointNATS, Addr: meshA},
	})
	require.NoError(t, err)
	require.NoError(t, a.Start(apiA))
	apiB := freeAddr(t)
	done := make(chan error, 1)
	go func() {
		done <- b.Join(ctx, a.Listening(), token, JoinOptions{
			Endpoints: []Endpoint{
				{Kind: EndpointDirect, Addr: apiB},
				{Kind: EndpointNATS, Addr: deadB},
				{Kind: EndpointNATS, Addr: meshB},
			},
			PollInterval: 20 * time.Millisecond,
			OnPending: func(string) {
				go func() { _, _ = a.Approve(ctx, b.Identity().ID) }()
			},
		})
	}()
	require.NoError(t, <-done)
	require.NoError(t, b.Start(apiB))

	ma, err := a.StartMesh(meshA)
	require.NoError(t, err)
	t.Cleanup(ma.Close)
	mb, err := b.StartMesh(meshB)
	require.NoError(t, err)
	t.Cleanup(mb.Close)

	routed := func(m *Mesh, peer *Node) bool {
		peers, ok := m.RoutedPeers()
		return ok && peers[peer.Identity().ID]
	}
	require.Eventually(t, func() bool {
		return routed(ma, b) && routed(mb, a)
	}, 15*time.Second, 50*time.Millisecond, "no route formed although a later endpoint is reachable")
}

func TestMeshCandidatesOrder(t *testing.T) {
	t.Parallel()
	m := Member{Endpoints: []Endpoint{
		{Kind: EndpointDirect, Addr: "192.168.9.33:7731"},
		{Kind: EndpointDirect, Addr: "192.168.2.15:7731"},
		{Kind: EndpointNATS, Addr: "192.168.9.33:7732"},
		{Kind: EndpointNATS, Addr: "192.168.2.15:7732"},
	}}
	require.Equal(t, []string{"192.168.9.33:7732", "192.168.2.15:7732"}, meshCandidates(m))
	require.Equal(t, "192.168.9.33:7732", MeshAddr(m))

	direct := Member{Endpoints: []Endpoint{
		{Kind: EndpointDirect, Addr: "10.0.0.1:7731"},
		{Kind: EndpointDirect, Addr: "10.0.0.2:7731"},
	}}
	port := strconv.Itoa(DefaultRoutePort)
	require.Equal(t, []string{"10.0.0.1:" + port, "10.0.0.2:" + port}, meshCandidates(direct))
}

// TestMeshKeepsRouteWhenRoamingAddsUnreachableFirst covers MESH-2: a
// member re-advertising with a new, unreachable address first must not
// make Reconcile swap its working route for the dead one.
func TestMeshKeepsRouteWhenRoamingAddsUnreachableFirst(t *testing.T) {
	t.Parallel()
	nodes, addrs := pairedTrio(t)
	var meshes []*Mesh
	for i, n := range nodes[:2] {
		m, err := n.StartMesh(addrs[i])
		require.NoError(t, err)
		t.Cleanup(m.Close)
		meshes = append(meshes, m)
	}
	a, b := nodes[0], nodes[1]
	routed := func(m *Mesh, peer *Node) bool {
		peers, ok := m.RoutedPeers()
		return ok && peers[peer.Identity().ID]
	}
	require.Eventually(t, func() bool { return routed(meshes[0], b) }, 15*time.Second, 50*time.Millisecond)

	bm := memberOf(t, a, b.Identity().ID)
	roamed := append([]Endpoint{{Kind: EndpointNATS, Addr: freeAddr(t)}}, bm.Endpoints...)
	setMemberEndpoints(t, a, b.Identity().ID, roamed)
	meshes[0].Reconcile()

	meshes[0].mu.Lock()
	routes := slices.Clone(meshes[0].routes)
	meshes[0].mu.Unlock()
	require.Contains(t, routes, "nats-route://"+addrs[1], "reconcile dropped the working route")
	require.True(t, routed(meshes[0], b))
}

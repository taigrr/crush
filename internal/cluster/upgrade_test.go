package cluster

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// hangingListener accepts TCP connections and never answers, like a
// memory-starved node whose kernel still completes handshakes.
func hangingListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var (
		mu    sync.Mutex
		conns []net.Conn
	)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return ln.Addr().String()
}

// addFakeMember pins a member at addr in n's membership.
func addFakeMember(t *testing.T, n *Node, name, addr string) Member {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	m := Member{NodeID: "fake-" + name, Name: name, PublicKey: pub, Endpoints: []Endpoint{{Kind: EndpointDirect, Addr: addr}}, JoinedAt: time.Now()}
	require.NoError(t, n.Store().Update(func(st *State) error {
		st.upsertMember(m)
		return nil
	}))
	return m
}

func fastUpgradeOpts() UpgradeOptions {
	return UpgradeOptions{Attempts: 3, AttemptTimeout: 3 * time.Second, BackoffMin: 20 * time.Millisecond, BackoffMax: 50 * time.Millisecond}
}

func TestUpgradeMembersReportsHungMember(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a, b, _, _ := startCluster(t, ctx)
	got := make(chan string, 1)
	b.OnUpgrade = func(v string) error { got <- v; return nil }
	addFakeMember(t, a, "mini3", hangingListener(t))
	addFakeMember(t, a, "gone", freeAddr(t))

	results := a.UpgradeMembers(ctx, "v9.9.9", fastUpgradeOpts())
	byName := map[string]UpgradeResult{}
	for _, r := range results {
		byName[r.Name] = r
	}
	require.Len(t, byName, 3)
	require.Equal(t, UpgradeAcked, byName[b.Identity().Name].Outcome)
	require.Equal(t, UpgradeUnresponsive, byName["mini3"].Outcome)
	require.Equal(t, 3, byName["mini3"].Attempts)
	require.NotEmpty(t, byName["mini3"].Error)
	require.Equal(t, UpgradeOffline, byName["gone"].Outcome)
	select {
	case v := <-got:
		require.Equal(t, "v9.9.9", v)
	case <-ctx.Done():
		t.Fatal("b never received the upgrade")
	}
}

func TestUpgradeMembersOnlyRetargets(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a, b, _, _ := startCluster(t, ctx)
	b.OnUpgrade = func(string) error { return nil }
	addFakeMember(t, a, "mini3", hangingListener(t))

	results := a.UpgradeMembers(ctx, "v9.9.9", UpgradeOptions{Only: []string{"mini3"}, Attempts: 1, AttemptTimeout: 200 * time.Millisecond})
	require.Len(t, results, 1)
	require.Equal(t, "mini3", results[0].Name)
	require.Equal(t, UpgradeUnresponsive, results[0].Outcome)
}

func TestProbeDistinguishesUnresponsiveFromOffline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a, b, _, _ := startCluster(t, ctx)
	hung := addFakeMember(t, a, "mini3", hangingListener(t))
	gone := addFakeMember(t, a, "gone", freeAddr(t))

	probe := func(m Member, budget time.Duration) PingStatus {
		pctx, pcancel := context.WithTimeout(ctx, budget)
		defer pcancel()
		_, _, status, _ := a.Probe(pctx, m)
		return status
	}
	st, err := a.Store().Snapshot()
	require.NoError(t, err)
	bm, ok := st.Member(b.Identity().ID)
	require.True(t, ok)
	require.Equal(t, PingOK, probe(bm, 5*time.Second))
	require.Equal(t, PingUnresponsive, probe(hung, 300*time.Millisecond))
	require.Equal(t, PingOffline, probe(gone, 300*time.Millisecond))
}

func TestVersionMismatchIsRecordedInStatus(t *testing.T) {
	t.Parallel()
	a := newTestNode(t, "v1.0.0")
	_, err := a.Init([]Endpoint{{Kind: EndpointDirect, Addr: freeAddr(t)}})
	require.NoError(t, err)
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/cluster/v1/members", nil)
	require.NoError(t, err)
	req.Header.Set(headerVersion, "v0.9.0")
	req.Header.Set(headerProtocol, "1")
	rsp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = rsp.Body.Close()
	require.Equal(t, http.StatusConflict, rsp.StatusCode)

	rejects := a.Status().VersionRejects
	require.Len(t, rejects, 1)
	require.Equal(t, "v0.9.0", rejects[0].RemoteVersion)
	require.Contains(t, rejects[0].Error, "version mismatch")
}

func TestClassifyTransportAfterCallerDeadline(t *testing.T) {
	t.Parallel()
	m := Member{Name: "mini3", Endpoints: []Endpoint{{Kind: EndpointDirect, Addr: hangingListener(t)}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	n := &Node{}
	require.Equal(t, PingUnresponsive, n.classifyTransport(ctx, m, context.DeadlineExceeded))
}

func TestUpgradeStopsWhenCanceledDuringBackoff(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a, _, _, _ := startCluster(t, ctx)
	addFakeMember(t, a, "mini3", hangingListener(t))

	uctx, ucancel := context.WithCancel(ctx)
	defer ucancel()
	time.AfterFunc(time.Second, ucancel)
	results := a.UpgradeMembers(uctx, "v9.9.9", UpgradeOptions{
		Only: []string{"mini3"}, Attempts: 3, AttemptTimeout: 100 * time.Millisecond,
		BackoffMin: time.Hour, BackoffMax: time.Hour,
	})
	require.Len(t, results, 1)
	require.Equal(t, 1, results[0].Attempts)
	require.Equal(t, UpgradeUnresponsive, results[0].Outcome)
}

func TestClassifyTransportDialsDeviceHosts(t *testing.T) {
	t.Parallel()
	hung := hangingListener(t)
	_, port, err := net.SplitHostPort(hung)
	require.NoError(t, err)
	m := Member{
		Name:      "mini3",
		Endpoints: []Endpoint{{Kind: EndpointDirect, Addr: net.JoinHostPort("::1", port)}},
		Device: &DeviceEndpoints{Client: DeviceListener{Endpoints: []AdvertisedEndpoint{
			{Addr: net.JoinHostPort("127.0.0.1", "7000"), Kind: KindTailscale},
		}}},
	}
	n := &Node{}
	require.Equal(t, PingUnresponsive, n.classifyTransport(context.Background(), m, context.DeadlineExceeded))
}

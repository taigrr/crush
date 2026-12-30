package cluster

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// requireLinked waits until every pair of nodes agrees on the key and
// can reach each other over mutual TLS.
func requireLinked(t *testing.T, ctx context.Context, nodes ...*Node) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, from := range nodes {
			for _, to := range nodes {
				if from == to {
					continue
				}
				if string(mustSnapshot(t, from).Key) != string(mustSnapshot(t, to).Key) {
					return false
				}
				m, ok := mustSnapshot(t, from).Member(to.Identity().ID)
				if !ok {
					return false
				}
				pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
				err := from.callMember(pctx, m, http.MethodGet, "/cluster/v1/members", nil, &membersBody{})
				cancel()
				if err != nil {
					return false
				}
			}
		}
		return true
	}, 30*time.Second, 50*time.Millisecond, "members never converged on one reachable key")
}

// CL-1: a join approved while a rotation is broadcasting receives the old
// key and is not a target of the broadcast.
func TestKeyRotationJoinDuringBroadcast(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	a, b := newGossipNode(t), newGossipNode(t)
	// B already holds the new key while A's hook runs; its gossip would
	// push that key to A (the CL-1 repair) and so end A's broadcast
	// window before the join below lands in it.
	b.gossipInterval = -1
	aAddr := freeAddr(t)
	token, err := a.Init([]Endpoint{{Kind: EndpointDirect, Addr: aAddr}})
	require.NoError(t, err)
	require.NoError(t, a.Start(aAddr))
	joinAndApprove(t, ctx, b, a, token)
	j := newGossipNode(t)
	a.rotateHook = func() { joinAndApprove(t, ctx, j, a, token) }

	_, errs, err := a.RotateKey(ctx)
	require.NoError(t, err)
	require.Empty(t, errs)
	require.Equal(t, 1, mustSnapshot(t, j).KeyVersion, "joiner should have received the pre-rotation key")

	requireLinked(t, ctx, a, b, j)
}

// CL-2: two rotations started concurrently on different nodes pick the
// same key version, so peers keep whichever arrived first while each
// issuer switches to its own key.
func TestKeyRotationConcurrentSameVersion(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	a, b, token, _ := startCluster(t, ctx)
	c := newGossipNode(t)
	joinAndApprove(t, ctx, c, a, token)
	requireLinked(t, ctx, a, b, c)

	var chosen sync.WaitGroup
	chosen.Add(2)
	barrier := func() {
		chosen.Done()
		chosen.Wait()
	}
	a.rotateStartHook = barrier
	b.rotateStartHook = barrier

	var rotated sync.WaitGroup
	for _, n := range []*Node{a, b} {
		rotated.Go(func() {
			_, _, err := n.RotateKey(ctx)
			require.NoError(t, err)
		})
	}
	rotated.Wait()
	require.Equal(t, 2, mustSnapshot(t, a).KeyVersion)
	require.Equal(t, 2, mustSnapshot(t, b).KeyVersion)

	requireLinked(t, ctx, a, b, c)
}

// CL-3: a member offline during a rotation trusts only the old key once
// it is back, so every member must reach it with that key.
func TestKeyRotationOfflineMemberCatchesUp(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	a, b, token, _ := startCluster(t, ctx)
	c := newGossipNode(t)
	joinAndApprove(t, ctx, c, a, token)
	requireLinked(t, ctx, a, b, c)

	cAddr := c.Listening()
	require.NoError(t, c.Stop(ctx))
	_, errs, err := a.RotateKey(ctx)
	require.NoError(t, err)
	require.Len(t, errs, 1)
	require.Equal(t, 1, mustSnapshot(t, c).KeyVersion)

	require.NoError(t, c.Start(cAddr))
	requireLinked(t, ctx, a, b, c)
}

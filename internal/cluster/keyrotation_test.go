package cluster

import (
	"context"
	"net/http"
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
				pctx, cancel := context.WithTimeout(ctx, time.Second)
				err := from.callMember(pctx, m, http.MethodGet, "/cluster/v1/members", nil, &membersBody{})
				cancel()
				if err != nil {
					return false
				}
			}
		}
		return true
	}, 10*time.Second, 50*time.Millisecond, "members never converged on one reachable key")
}

// CL-1: a join approved while a rotation is broadcasting receives the old
// key and is not a target of the broadcast.
func TestKeyRotationJoinDuringBroadcast(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	a, b, token, _ := startCluster(t, ctx)
	j := newGossipNode(t)
	a.rotateHook = func() { joinAndApprove(t, ctx, j, a, token) }

	_, errs, err := a.RotateKey(ctx)
	require.NoError(t, err)
	require.Empty(t, errs)
	require.Equal(t, 1, mustSnapshot(t, j).KeyVersion, "joiner should have received the pre-rotation key")

	requireLinked(t, ctx, a, b, j)
}

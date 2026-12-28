package cluster

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProxiedAPICarriesVerifiedCaller(t *testing.T) {
	nodes, _ := pairedTrio(t)
	var (
		mu  sync.Mutex
		got []string
	)
	nodes[1].SetAPIHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m, ok := CallerMember(r.Context()); ok {
			mu.Lock()
			got = append(got, m.NodeID+"/"+m.Name)
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	// Membership reaches the third node by gossip; until it does, node 1
	// rightly rejects node 2's certificate.
	require.Eventually(t, func() bool {
		st, err := nodes[1].store.Snapshot()
		if err != nil {
			return false
		}
		_, ok := st.Member(nodes[2].Identity().ID)
		return ok
	}, 10*time.Second, 10*time.Millisecond)
	ctx := context.Background()
	var out map[string]string
	for _, from := range []*Node{nodes[0], nodes[2]} {
		mem := memberByID(t, from, nodes[1].Identity().ID)
		require.NoError(t, from.CallAPI(ctx, mem, http.MethodGet, "/v1/version", &out))
	}
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{
		nodes[0].Identity().ID + "/" + nodes[0].Identity().Name,
		nodes[2].Identity().ID + "/" + nodes[2].Identity().Name,
	}, got)

	_, ok := CallerMember(context.Background())
	require.False(t, ok, "local requests have no caller")
}

package historysearch

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/embedding"
	"github.com/taigrr/crush/internal/message"
	"github.com/taigrr/crush/internal/session"
)

// gatedEmbedder blocks Reconcile until released so a test can finish a
// message while the indexer is still starting up.
type gatedEmbedder struct {
	embedding.Service
	reconciling chan struct{}
	release     chan struct{}
	embedded    chan string
	mu          sync.Mutex
	has         map[string]bool
}

func (g *gatedEmbedder) Enabled() bool { return true }

func (g *gatedEmbedder) Reconcile(context.Context) error {
	close(g.reconciling)
	<-g.release
	return nil
}

func (g *gatedEmbedder) HasVector(_ context.Context, _ embedding.SourceType, id string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.has[id], nil
}

func (g *gatedEmbedder) Embed(_ context.Context, _ embedding.SourceType, id, _ string, _ string) error {
	g.mu.Lock()
	g.has[id] = true
	g.mu.Unlock()
	g.embedded <- id
	return nil
}

// TestIndexerStartupWindow reproduces IDX-2: a message finished while the
// indexer is reconciling (before it used to subscribe) must still be
// embedded without a manual backfill.
func TestIndexerStartupWindow(t *testing.T) {
	t.Cleanup(db.ResetPool)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	conn, err := db.Connect(ctx, db.TempDataDir(t))
	require.NoError(t, err)
	q := db.New(conn)
	sessions := session.NewService(q, conn)
	messages := message.NewService(q)
	sess, err := sessions.Create(ctx, "s")
	require.NoError(t, err)

	emb := &gatedEmbedder{
		reconciling: make(chan struct{}),
		release:     make(chan struct{}),
		embedded:    make(chan string, 1),
		has:         map[string]bool{},
	}
	run := StartIndexer(ctx, messages, emb)
	go run()
	<-emb.reconciling

	msg, err := messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "hello"}, message.Finish{}},
	})
	require.NoError(t, err)
	close(emb.release)

	select {
	case id := <-emb.embedded:
		require.Equal(t, msg.ID, id)
	case <-time.After(10 * time.Second):
		t.Fatal("message finished during indexer startup was never embedded")
	}
}

package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/catwalk/pkg/catwalk"
	"github.com/taigrr/crush/internal/checkpoint"
	"github.com/taigrr/fantasy"
)

// orderingCheckpoints records whether the turn's model stream started
// before the pre-turn snapshot finished (CKPT-1).
type orderingCheckpoints struct {
	checkpoint.Service
	streamStarted chan struct{}
	snapshotDone  atomic.Bool
	streamFirst   atomic.Bool
}

func (c *orderingCheckpoints) IsEnabled() bool { return true }

func (c *orderingCheckpoints) CreateSnapshot(ctx context.Context, sessionID, messageID, description string) (*checkpoint.Snapshot, error) {
	select {
	case <-c.streamStarted:
		c.streamFirst.Store(true)
	case <-time.After(time.Second):
	}
	c.snapshotDone.Store(true)
	return &checkpoint.Snapshot{SessionID: sessionID, MessageID: messageID}, nil
}

type snapshotOrderModel struct {
	finishStreamModel
	ckpt        *orderingCheckpoints
	sawSnapshot atomic.Bool
}

func (m *snapshotOrderModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	m.sawSnapshot.Store(m.ckpt.snapshotDone.Load())
	select {
	case <-m.ckpt.streamStarted:
	default:
		close(m.ckpt.streamStarted)
	}
	return m.finishStreamModel.Stream(ctx, call)
}

func TestRunSnapshotsBeforeTurnStarts(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	ckpt := &orderingCheckpoints{streamStarted: make(chan struct{})}
	large := &snapshotOrderModel{finishStreamModel: finishStreamModel{text: "done"}, ckpt: ckpt}
	cfg := catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}
	sa := NewSessionAgent(SessionAgentOptions{
		LargeModel:  Model{Model: large, CatwalkCfg: cfg},
		SmallModel:  Model{Model: &finishStreamModel{text: "title"}, CatwalkCfg: cfg},
		IsYolo:      true,
		Sessions:    env.sessions,
		Messages:    env.messages,
		Checkpoints: ckpt,
	}).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "s")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "hi"})
	require.NoError(t, err)
	require.False(t, ckpt.streamFirst.Load(), "model stream (and its tools) started before the pre-turn snapshot completed")
	require.True(t, large.sawSnapshot.Load())
}

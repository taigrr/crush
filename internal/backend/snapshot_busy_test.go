package backend

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/app"
	"github.com/taigrr/crush/internal/checkpoint"
)

type restoreRecorder struct {
	checkpoint.Service
	restores atomic.Int32
}

func (r *restoreRecorder) IsEnabled() bool { return true }

func (r *restoreRecorder) RestoreSnapshot(context.Context, string, string) error {
	r.restores.Add(1)
	return nil
}

// TestRestoreSnapshotRefusedWhileBusy covers CKPT-3: restoring while an
// agent turn runs would interleave with that turn's tool writes.
func TestRestoreSnapshotRefusedWhileBusy(t *testing.T) {
	t.Parallel()
	b, _ := newTestBackend(t)
	ws, _, busy := insertBusyTestWorkspace(t, b, "/tmp/restore-busy")
	rec := &restoreRecorder{}
	ws.App = &app.App{Checkpoints: rec}

	busy.Store(true)
	require.ErrorIs(t, b.RestoreSnapshot(t.Context(), ws.ID, "snap"), ErrWorkspaceBusy)
	require.Zero(t, rec.restores.Load())

	busy.Store(false)
	require.NoError(t, b.RestoreSnapshot(t.Context(), ws.ID, "snap"))
	require.EqualValues(t, 1, rec.restores.Load())
}

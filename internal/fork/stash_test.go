package fork

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/checkpoint"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/session"
)

// TestPreForkStashCapturesCurrentState covers CKPT-5: every pre-fork stash
// used the constant message ID "pre-fork-stash" through CreateSnapshot.
// With foreign keys on, the insert always failed (no such message); without
// them the unique message index made every later fork reuse the first stash.
func TestPreForkStashCapturesCurrentState(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	conn, err := db.Connect(ctx, db.TempDataDir(t))
	require.NoError(t, err)
	q := db.New(conn)

	projectDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(projectDir, ".git"), 0o755))
	file := filepath.Join(projectDir, "f.txt")
	require.NoError(t, os.WriteFile(file, []byte("one"), 0o644))
	ckpts, err := checkpoint.NewService(checkpoint.ServiceConfig{Enabled: true, ProjectDir: projectDir}, q, conn)
	require.NoError(t, err)

	sessions := session.NewService(q, conn)
	first, err := sessions.Create(ctx, "a")
	require.NoError(t, err)
	second, err := sessions.Create(ctx, "b")
	require.NoError(t, err)
	svc := &service{queries: q, conn: conn, sessions: sessions, checkpoints: ckpts}

	stash1 := svc.createPreForkStash(ctx, first.ID)
	require.NotEmpty(t, stash1)
	require.NoError(t, os.WriteFile(file, []byte("two"), 0o644))
	stash2 := svc.createPreForkStash(ctx, second.ID)
	require.NotEmpty(t, stash2)
	require.NotEqual(t, stash1, stash2, "second fork reused the first fork's stash")
}

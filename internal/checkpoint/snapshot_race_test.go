package checkpoint

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/message"
	"github.com/taigrr/crush/internal/session"
)

// TestConcurrentCreateSnapshotKeepsWinnerRef covers CKPT-6: two
// CreateSnapshot calls for one message both pass the existence check and
// both write the ref; the loser's insert hits the unique index and its
// cleanup deleted the ref that the winner's row points at.
// Not parallel: it sets the package-level afterSnapshotRefHook.
func TestConcurrentCreateSnapshotKeepsWinnerRef(t *testing.T) {
	ctx := t.Context()
	conn, err := db.Connect(ctx, db.TempDataDir(t))
	require.NoError(t, err)
	q := db.New(conn)
	sess, err := session.NewService(q, conn).Create(ctx, "s")
	require.NoError(t, err)
	msg, err := message.NewService(q).Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "hi"}},
	})
	require.NoError(t, err)

	projectDir := newProjectDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "f.txt"), []byte("x"), 0o644))
	svcI, err := NewService(ServiceConfig{Enabled: true, ProjectDir: projectDir}, q, conn)
	require.NoError(t, err)
	svc := svcI.(*service)

	// Call A pauses after writing its ref; call B runs to completion (its
	// row wins), then A resumes, loses the insert and cleans up.
	bDone := make(chan error, 1)
	afterSnapshotRefHook = func() {
		afterSnapshotRefHook = nil
		go func() {
			_, err := svc.CreateSnapshot(ctx, sess.ID, msg.ID, "b")
			bDone <- err
		}()
		select {
		case err := <-bDone:
			bDone <- err
		case <-time.After(200 * time.Millisecond):
		}
	}
	t.Cleanup(func() { afterSnapshotRefHook = nil })

	_, errA := svc.CreateSnapshot(ctx, sess.ID, msg.ID, "a")
	errB := <-bDone
	require.False(t, errA != nil && errB != nil, "both calls failed: %v / %v", errA, errB)

	row, err := svc.GetSnapshotByMessage(ctx, msg.ID)
	require.NoError(t, err)
	ref, err := svc.repo.GetSnapshotRef(sess.ID, msg.ID)
	require.NoError(t, err, "snapshot row exists but its ref was deleted")
	require.Equal(t, row.GitCommitHash, ref)
}

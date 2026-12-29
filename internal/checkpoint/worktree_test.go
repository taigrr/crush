package checkpoint

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestSnapshotNotTornByToolWrite forces CKPT-2: a tool writes a.txt and
// b.txt (old -> new) after buildTree has read a.txt but before it reads
// b.txt. The snapshot must be all-old or all-new, never mixed.
// Not parallel: it sets the package-level afterBlobHook.
func TestSnapshotNotTornByToolWrite(t *testing.T) {
	dir := newProjectDir(t)
	write := func(name, content string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	write("a.txt", "old")
	write("b.txt", "old")
	repo, err := InitRepo(dir, nil)
	require.NoError(t, err)

	toolDone := make(chan struct{})
	afterBlobHook = func(relPath string) {
		if relPath != "a.txt" {
			return
		}
		afterBlobHook = nil
		go func() {
			defer close(toolDone)
			require.NoError(t, WriteFile(filepath.Join(dir, "a.txt"), []byte("new"), 0o644))
			require.NoError(t, WriteFile(filepath.Join(dir, "b.txt"), []byte("new"), 0o644))
		}()
		select {
		case <-toolDone:
		case <-time.After(200 * time.Millisecond):
		}
	}
	t.Cleanup(func() { afterBlobHook = nil })

	hash, err := repo.CreateSnapshot("s")
	require.NoError(t, err)
	<-toolDone

	out := t.TempDir()
	require.NoError(t, repo.RestoreSnapshot(hash, out))
	a, err := os.ReadFile(filepath.Join(out, "a.txt"))
	require.NoError(t, err)
	b, err := os.ReadFile(filepath.Join(out, "b.txt"))
	require.NoError(t, err)
	require.Equal(t, string(a), string(b), "torn snapshot: a=%s b=%s", a, b)
}

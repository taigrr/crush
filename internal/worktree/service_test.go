package worktree

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/taigrr/crush/internal/db"
)

// newGitProject creates a temp dir initialized as a git repo with one
// committed file, and returns its path. Tests that exercise the
// git-backed worktree service need a real repository.
func newGitProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	run := func(args ...string) {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(
			os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test",
		)
		out, err := cmd.CombinedOutput()
		require.NoErrorf(t, err, "git %v: %s", args, out)
	}

	run("init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644))
	run("add", ".")
	run("commit", "-m", "initial")
	return dir
}

func newWorktreeService(t *testing.T, projectDir string) Service {
	t.Helper()
	conn, err := sql.Open("sqlite", ":memory:?_pragma=foreign_keys(0)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE IF NOT EXISTS sessions (id TEXT PRIMARY KEY);
		CREATE TABLE IF NOT EXISTS worktrees (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			name TEXT NOT NULL,
			path TEXT NOT NULL,
			base_snapshot_id TEXT,
			is_active INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		);
	`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "INSERT INTO sessions (id) VALUES ('s1')")
	require.NoError(t, err)

	svc, err := NewService(ServiceConfig{Enabled: true, ProjectDir: projectDir}, db.New(conn), conn, nil)
	require.NoError(t, err)
	return svc
}

func TestService_CreateUsesRealGitWorktree(t *testing.T) {
	t.Parallel()
	projectDir := newGitProject(t)
	svc := newWorktreeService(t, projectDir)
	ctx := t.Context()

	wt, err := svc.Create(ctx, "s1", "feature-x", "")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(projectDir, ".crush", "worktrees", "feature-x"), wt.Path)

	// It must be a real linked worktree: the directory has a .git file
	// (not a dir) and git lists it.
	gitFile := filepath.Join(wt.Path, ".git")
	info, err := os.Stat(gitFile)
	require.NoError(t, err, "worktree must contain a .git link")
	require.False(t, info.IsDir(), ".git in a linked worktree is a file, not a directory")

	// The committed file is present (worktree checks out HEAD).
	_, err = os.Stat(filepath.Join(wt.Path, "README.md"))
	require.NoError(t, err)

	// git worktree list (from the project) includes the new path. Compare
	// by file identity: on Windows git prints forward slashes and long
	// names while temp paths may use 8.3 short names (RUNNER~1).
	out, err := exec.CommandContext(t.Context(), "git", "-C", projectDir, "worktree", "list", "--porcelain").CombinedOutput()
	require.NoError(t, err)
	want, err := os.Stat(wt.Path)
	require.NoError(t, err)
	listed := false
	for line := range strings.SplitSeq(string(out), "\n") {
		path, ok := strings.CutPrefix(strings.TrimSpace(line), "worktree ")
		if !ok {
			continue
		}
		if got, err := os.Stat(path); err == nil && os.SameFile(want, got) {
			listed = true
		}
	}
	require.True(t, listed, "git worktree list must include %s:\n%s", wt.Path, out)

	// A branch named after the worktree now exists.
	branchOut, err := exec.CommandContext(t.Context(), "git", "-C", projectDir, "branch", "--list", "feature-x").CombinedOutput()
	require.NoError(t, err)
	require.Contains(t, string(branchOut), "feature-x")
}

func TestService_CreateRejectsNonGitProject(t *testing.T) {
	t.Parallel()
	svc := newWorktreeService(t, t.TempDir()) // not a git repo
	_, err := svc.Create(t.Context(), "s1", "feature-x", "")
	require.ErrorIs(t, err, ErrNotGitRepo)
}

func TestService_DeleteRemovesGitWorktree(t *testing.T) {
	t.Parallel()
	projectDir := newGitProject(t)
	svc := newWorktreeService(t, projectDir)
	ctx := t.Context()

	wt, err := svc.Create(ctx, "s1", "feature-y", "")
	require.NoError(t, err)
	require.NoError(t, svc.Delete(ctx, wt.ID))

	// Directory gone.
	_, err = os.Stat(wt.Path)
	require.True(t, os.IsNotExist(err), "worktree dir should be removed")

	// git no longer tracks it.
	out, err := exec.CommandContext(t.Context(), "git", "-C", projectDir, "worktree", "list").CombinedOutput()
	require.NoError(t, err)
	require.NotContains(t, string(out), wt.Path)
}

func TestService_MergeBringsWorktreeCommitIntoTarget(t *testing.T) {
	t.Parallel()
	projectDir := newGitProject(t)
	svc := newWorktreeService(t, projectDir)
	ctx := t.Context()

	wt, err := svc.Create(ctx, "s1", "feature-z", "")
	require.NoError(t, err)

	// Commit a new file inside the worktree on its branch.
	newFile := filepath.Join(wt.Path, "feature.txt")
	require.NoError(t, os.WriteFile(newFile, []byte("from worktree\n"), 0o644))
	gitWT := func(args ...string) {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = wt.Path
		cmd.Env = append(
			os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test",
		)
		out, err := cmd.CombinedOutput()
		require.NoErrorf(t, err, "git %v: %s", args, out)
	}
	gitWT("add", ".")
	gitWT("commit", "-m", "add feature")

	// Merge feature-z into main.
	require.NoError(t, svc.Merge(ctx, wt.ID, "main", false))

	// The merged file now exists in the main project checkout, and we
	// were restored to main.
	_, err = os.Stat(filepath.Join(projectDir, "feature.txt"))
	require.NoError(t, err, "merge must bring the worktree commit into the main checkout")

	branch, err := exec.CommandContext(t.Context(), "git", "-C", projectDir, "rev-parse", "--abbrev-ref", "HEAD").CombinedOutput()
	require.NoError(t, err)
	require.Equal(t, "main", string(trimNL(branch)))
}

func TestService_MergeRefusesDirtyWorkingTree(t *testing.T) {
	t.Parallel()
	projectDir := newGitProject(t)
	svc := newWorktreeService(t, projectDir)
	ctx := t.Context()

	wt, err := svc.Create(ctx, "s1", "feature-d", "")
	require.NoError(t, err)

	// Dirty the main checkout.
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "README.md"), []byte("dirty\n"), 0o644))

	err = svc.Merge(ctx, wt.ID, "main", false)
	require.ErrorIs(t, err, ErrDirtyWorkingTree)
}

func trimNL(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}

// TestService_FromLinkedWorktreeStaysAtProjectRoot verifies that when a
// worktree service is constructed with the canonical project root as
// ProjectDir, managed worktrees land under <projectRoot>/.crush/worktrees/
// even when discovery happens from inside an already-existing linked
// worktree. This is the regression test for the "worktree creation
// nested inside another worktree" bug.
func TestService_FromLinkedWorktreeStaysAtProjectRoot(t *testing.T) {
	t.Parallel()
	projectDir := newGitProject(t)
	svc := newWorktreeService(t, projectDir)
	ctx := t.Context()

	first, err := svc.Create(ctx, "s1", "feature-a", "")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(projectDir, ".crush", "worktrees", "feature-a"), first.Path)

	// Simulate the user `cd`-ing into the linked worktree and launching
	// Crush there: the canonical project root must still be projectDir.
	resolvedProject, err := filepath.EvalSymlinks(projectDir)
	require.NoError(t, err)
	require.Equal(t, resolvedProject, configProjectRoot(t, first.Path))

	// A second worktree created with the project root as ProjectDir is
	// a sibling of the first, not nested inside it.
	second, err := svc.Create(ctx, "s1", "feature-b", "")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(projectDir, ".crush", "worktrees", "feature-b"), second.Path)

	nested := filepath.Join(first.Path, ".crush", "worktrees")
	_, err = os.Stat(nested)
	require.True(t, os.IsNotExist(err), "must not nest worktrees inside another worktree, got %s", nested)
}

// configProjectRoot is a thin shim so the test does not import
// internal/config (avoids a dependency cycle in tests).
func configProjectRoot(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "--path-format=absolute", "--git-common-dir")
	cmd.Dir = dir
	out, err := cmd.Output()
	require.NoError(t, err)
	return filepath.Dir(string(trimNL(out)))
}

// TestService_GetByPath_FindsContainingWorktree covers the path
// lookup used to auto-switch a session's active worktree based on the
// client's cwd. Three cases:
//   - exact match (cwd == worktree path)
//   - subdirectory inside a worktree
//   - cwd outside any managed worktree
func TestService_GetByPath_FindsContainingWorktree(t *testing.T) {
	t.Parallel()
	projectDir := newGitProject(t)
	svc := newWorktreeService(t, projectDir)
	ctx := t.Context()

	wt, err := svc.Create(ctx, "s1", "feat-q", "")
	require.NoError(t, err)

	// Exact match.
	got, err := svc.GetByPath(ctx, wt.Path)
	require.NoError(t, err)
	require.Equal(t, wt.ID, got.ID)

	// Subdirectory inside the worktree.
	sub := filepath.Join(wt.Path, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	got, err = svc.GetByPath(ctx, sub)
	require.NoError(t, err)
	require.Equal(t, wt.ID, got.ID)

	// Project root itself is *not* under a managed worktree.
	_, err = svc.GetByPath(ctx, projectDir)
	require.ErrorIs(t, err, ErrWorktreeNotFound)

	// Empty path is rejected.
	_, err = svc.GetByPath(ctx, "")
	require.ErrorIs(t, err, ErrWorktreeNotFound)
}

// TestService_ConcurrentCreateLeavesOneActive reproduces WT-1: two Creates
// on one session both deactivate before either inserts, so both insert an
// active row.
func TestService_ConcurrentCreateLeavesOneActive(t *testing.T) {
	t.Parallel()
	projectDir := newGitProject(t)
	svc := newWorktreeService(t, projectDir).(*service)
	ctx := t.Context()

	contended := make(chan struct{}, 1)
	svc.testHookActivationContended = func() { contended <- struct{}{} }

	secondDone := make(chan error, 1)
	var fired atomic.Bool
	svc.testHookAfterDeactivate = func() {
		if !fired.CompareAndSwap(false, true) {
			return
		}
		func() {
			go func() {
				_, err := svc.Create(ctx, "s1", "second", "")
				secondDone <- err
			}()
			// Either the second Create waits for this activation, or
			// (without serialization) it runs to completion first.
			select {
			case <-contended:
			case err := <-secondDone:
				secondDone <- err
			}
		}()
	}

	_, err := svc.Create(ctx, "s1", "first", "")
	require.NoError(t, err)
	require.NoError(t, <-secondDone)

	all, err := svc.List(ctx, "s1")
	require.NoError(t, err)
	require.Len(t, all, 2)
	activeCount := 0
	for _, wt := range all {
		if wt.IsActive {
			activeCount++
		}
	}
	require.Equal(t, 1, activeCount, "exactly one worktree must be active")
}

// TestService_SwitchToDeletedWorktreeFails reproduces WT-3: a Delete that
// lands between Switch's Get and its activation used to make Switch report
// success while leaving the session with no active worktree.
func TestService_SwitchToDeletedWorktreeFails(t *testing.T) {
	t.Parallel()
	projectDir := newGitProject(t)
	svc := newWorktreeService(t, projectDir).(*service)
	ctx := t.Context()

	target, err := svc.Create(ctx, "s1", "target", "")
	require.NoError(t, err)
	current, err := svc.Create(ctx, "s1", "current", "")
	require.NoError(t, err)

	svc.testHookSwitchAfterGet = func() {
		require.NoError(t, svc.Delete(ctx, target.ID))
	}

	err = svc.Switch(ctx, "s1", target.ID)
	require.ErrorIs(t, err, ErrWorktreeNotFound)

	active, err := svc.GetActive(ctx, "s1")
	require.NoError(t, err, "session must keep an active worktree")
	require.Equal(t, current.ID, active.ID)
}

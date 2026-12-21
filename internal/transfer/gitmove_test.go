package transfer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/db"
)

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}

func gitEnv(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	t.Setenv(LocalRemotesEnv, "1")
	t.Cleanup(db.ResetPool)
}

// gitFixture builds a bare "origin", a source clone with an unpushed
// commit, a local-only branch and assorted work-tree changes, and returns
// (origin, src, the pushed commit).
func gitFixture(t *testing.T) (string, string, string) {
	t.Helper()
	base := t.TempDir()
	origin := filepath.Join(base, "origin.git")
	seedDir := filepath.Join(base, "seed")
	gitOut(t, base, "init", "-q", "--bare", "-b", "main", origin)
	gitOut(t, base, "init", "-q", "-b", "main", seedDir)
	writeFile(t, filepath.Join(seedDir, "big.txt"), strings.Repeat("unchanged tracked content\n", 4000))
	writeFile(t, filepath.Join(seedDir, "edit.go"), "package a\n")
	writeFile(t, filepath.Join(seedDir, "gone.go"), "package a // deleted later\n")
	writeFile(t, filepath.Join(seedDir, ".gitignore"), ".crush/\n.env\n")
	gitOut(t, seedDir, "add", ".")
	gitOut(t, seedDir, "commit", "-qm", "base")
	gitOut(t, seedDir, "remote", "add", "origin", origin)
	gitOut(t, seedDir, "push", "-q", "origin", "main")
	pushed := gitOut(t, seedDir, "rev-parse", "HEAD")

	src := filepath.Join(base, "src")
	gitOut(t, base, "clone", "-q", origin, src)
	writeFile(t, filepath.Join(src, "unpushed.go"), "package a // unpushed commit\n")
	gitOut(t, src, "add", ".")
	gitOut(t, src, "commit", "-qm", "unpushed")
	gitOut(t, src, "branch", "side")
	writeFile(t, filepath.Join(src, "edit.go"), "package a // edited\n")
	writeFile(t, filepath.Join(src, "new.go"), "package a // untracked\n")
	writeFile(t, filepath.Join(src, ".env"), "SECRET=1\n")
	require.NoError(t, os.Remove(filepath.Join(src, "gone.go")))
	return origin, src, pushed
}

func srcDB(t *testing.T, root string) *sql.DB {
	t.Helper()
	conn := openDB(t, filepath.Join(root, ".crush"))
	seed(t, conn)
	writeFile(t, filepath.Join(root, ".crush", "git", "HEAD"), "ref: refs/heads/main\n")
	return conn
}

func bundleEntries(t *testing.T, data []byte) []string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	tr := tar.NewReader(gz)
	var names []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
}

func importInto(t *testing.T, data []byte, root string, plan Plan) (ImportResult, error) {
	t.Helper()
	t.Cleanup(func() { _ = db.Release(filepath.Join(root, ".crush")) })
	return Import(context.Background(), bytes.NewReader(data), ImportParams{
		Plan: plan,
		Root: root,
		OpenDB: func(ctx context.Context, dataDir string) (*sql.DB, func(), error) {
			c, err := db.Connect(ctx, dataDir)
			return c, func() {}, err
		},
	})
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	return string(data)
}

// requireSameWork checks dst reproduces src's HEAD, branch and changes.
func requireSameWork(t *testing.T, src, dst string) {
	t.Helper()
	require.Equal(t, gitOut(t, src, "rev-parse", "HEAD"), gitOut(t, dst, "rev-parse", "HEAD"))
	require.Equal(t, gitOut(t, src, "rev-parse", "--abbrev-ref", "HEAD"), gitOut(t, dst, "rev-parse", "--abbrev-ref", "HEAD"))
	require.Equal(t, gitOut(t, src, "status", "--porcelain", "--untracked-files=all"), gitOut(t, dst, "status", "--porcelain", "--untracked-files=all"))
	require.Equal(t, "package a // edited\n", readFile(t, filepath.Join(dst, "edit.go")))
	require.Equal(t, "package a // untracked\n", readFile(t, filepath.Join(dst, "new.go")))
	require.Equal(t, readFile(t, filepath.Join(src, "big.txt")), readFile(t, filepath.Join(dst, "big.txt")))
	require.NoFileExists(t, filepath.Join(dst, "gone.go"))
	require.NoFileExists(t, filepath.Join(dst, ".env"), "ignored files stay behind")
	require.Equal(t, gitOut(t, src, "rev-parse", "side"), gitOut(t, dst, "rev-parse", "side"), "local-only branches travel")
}

func TestReadGitStatePortable(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	_, src, _ := gitFixture(t)
	st := ReadGitState(ctx, src)
	require.NotNil(t, st)
	require.True(t, st.Portable)
	require.Equal(t, "main", st.Branch)
	require.NotEmpty(t, st.Remote)
	require.Contains(t, st.Refs, "refs/heads/side")

	sub := filepath.Join(src, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	require.False(t, ReadGitState(ctx, sub).Portable, "a root below the repository top is not portable")

	writeFile(t, filepath.Join(src, ".gitmodules"), "")
	require.False(t, ReadGitState(ctx, src).Portable, "submodules are not portable")
	require.NoError(t, os.Remove(filepath.Join(src, ".gitmodules")))

	writeFile(t, filepath.Join(src, ".gitattributes"), "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	gitOut(t, src, "add", ".gitattributes")
	require.False(t, ReadGitState(ctx, src).Portable, "LFS is not portable")
	writeFile(t, filepath.Join(src, ".gitattributes"), "*.txt text eol=lf\n")
	require.True(t, ReadGitState(ctx, src).Portable, "plain attributes are fine")
	writeFile(t, filepath.Join(src, "sub", ".gitattributes"), "*.x filter=crypt\n")
	gitOut(t, src, "add", "sub/.gitattributes")
	require.False(t, ReadGitState(ctx, src).Portable, "clean/smudge filters are not portable")

	shallow := filepath.Join(t.TempDir(), "shallow")
	gitOut(t, src, "clone", "-q", "--depth=1", "file://"+filepath.Join(filepath.Dir(src), "origin.git"), shallow)
	require.False(t, ReadGitState(ctx, shallow).Portable, "shallow clones are not portable")
}

func TestGitMoveOntoCheckoutBehind(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	origin, src, pushed := gitFixture(t)
	conn := srcDB(t, src)

	dst := filepath.Join(t.TempDir(), "dst")
	gitOut(t, src, "clone", "-q", origin, dst)
	require.Equal(t, pushed, gitOut(t, dst, "rev-parse", "HEAD"))

	srcGit := ReadGitState(ctx, src)
	dest, err := InspectDest(ctx, dst, ".crush")
	require.NoError(t, err)
	plan, err := Decide(dest, srcGit, dst, ConflictRefuse)
	require.NoError(t, err)
	require.Equal(t, PlanGit, plan, "a clean checkout at another commit is caught up through git")

	haves := GitHaves(ctx, dst)
	require.Contains(t, haves, pushed)

	var buf bytes.Buffer
	require.NoError(t, Export(ctx, &buf, ExportParams{
		DB: conn, Plan: PlanGit, GitHaves: haves,
		Manifest: Manifest{SessionID: "s1", Root: src, DataDirRel: ".crush", Git: srcGit},
	}))
	names := bundleEntries(t, buf.Bytes())
	require.Contains(t, names, gitBundleName)
	require.Contains(t, names, "tree/edit.go")
	require.Contains(t, names, "tree/new.go")
	require.Contains(t, names, "tree/.crush/")
	for _, n := range names {
		require.NotEqual(t, "tree/big.txt", n, "unchanged tracked files come from git")
		require.NotEqual(t, "tree/unpushed.go", n, "committed files come from the bundle")
		require.False(t, strings.HasPrefix(n, "tree/.git/"), "the repository itself is not copied: %s", n)
		require.False(t, strings.HasPrefix(n, "tree/.crush/git/"), "the checkout keeps its own snapshot repo: %s", n)
	}

	res, err := importInto(t, buf.Bytes(), dst, PlanGit)
	require.NoError(t, err)
	require.Equal(t, PlanGit, res.Plan)
	requireSameWork(t, src, dst)
	require.FileExists(t, filepath.Join(dst, ".crush", "crush.db"))
	require.NoFileExists(t, filepath.Join(dst, ".crush", "git", "HEAD"))
	require.Empty(t, gitOut(t, src, "for-each-ref", movePinRef), "the pin ref is cleaned up")
	entries, err := os.ReadDir(filepath.Dir(dst))
	require.NoError(t, err)
	for _, e := range entries {
		require.False(t, strings.HasPrefix(e.Name(), ".crush-incoming-"), "staging is removed")
	}
}

func TestGitMoveSameCommitSendsNoObjects(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	origin, src, _ := gitFixture(t)
	gitOut(t, src, "push", "-q", "origin", "main", "side")
	conn := srcDB(t, src)
	dst := filepath.Join(t.TempDir(), "dst")
	gitOut(t, src, "clone", "-q", origin, dst)

	srcGit := ReadGitState(ctx, src)
	dest, err := InspectDest(ctx, dst, ".crush")
	require.NoError(t, err)
	plan, err := Decide(dest, srcGit, dst, ConflictBackup)
	require.NoError(t, err)
	require.Equal(t, PlanGit, plan, "same commit uses git under any policy")

	var buf bytes.Buffer
	require.NoError(t, Export(ctx, &buf, ExportParams{
		DB: conn, Plan: PlanGit, GitHaves: GitHaves(ctx, dst),
		Manifest: Manifest{SessionID: "s1", Root: src, DataDirRel: ".crush", Git: srcGit},
	}))
	require.NotContains(t, bundleEntries(t, buf.Bytes()), gitBundleName, "nothing to bundle when the destination has every commit")
	_, err = importInto(t, buf.Bytes(), dst, PlanGit)
	require.NoError(t, err)
	requireSameWork(t, src, dst)
}

func TestGitMoveClonesFreshDestination(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	_, src, pushed := gitFixture(t)
	conn := srcDB(t, src)
	srcGit := ReadGitState(ctx, src)

	parent := t.TempDir()
	dst := filepath.Join(parent, "proj")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, "skeleton"), 0o755))
	haves, err := GitRemoteHaves(ctx, parent, srcGit.Remote)
	require.NoError(t, err)
	require.Equal(t, []string{pushed}, haves)

	var buf bytes.Buffer
	require.NoError(t, Export(ctx, &buf, ExportParams{
		DB: conn, Plan: PlanGit, GitHaves: haves, GitClone: true,
		Manifest: Manifest{SessionID: "s1", Root: src, DataDirRel: ".crush", Git: srcGit},
	}))
	names := bundleEntries(t, buf.Bytes())
	require.Contains(t, names, gitBundleName)
	require.Contains(t, names, "tree/.crush/git/HEAD", "a fresh destination gets Crush's snapshot repo")
	require.NotContains(t, names, "tree/big.txt")

	_, err = importInto(t, buf.Bytes(), dst, PlanGit)
	require.NoError(t, err)
	requireSameWork(t, src, dst)
	require.Equal(t, srcGit.Remote, gitOut(t, dst, "remote", "get-url", "origin"))
	require.FileExists(t, filepath.Join(dst, ".crush", "git", "HEAD"))
	require.DirExists(t, filepath.Join(dst, "skeleton"), "the mirrored skeleton is kept")
}

func TestGitMoveDetachedHead(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	_, src, _ := gitFixture(t)
	gitOut(t, src, "stash", "-q", "-u")
	gitOut(t, src, "checkout", "-q", "--detach", "HEAD~1")
	writeFile(t, filepath.Join(src, "x.txt"), "detached work\n")
	gitOut(t, src, "add", "x.txt")
	gitOut(t, src, "commit", "-qm", "detached only")
	conn := srcDB(t, src)
	srcGit := ReadGitState(ctx, src)
	require.Equal(t, "HEAD", srcGit.Branch)

	parent := t.TempDir()
	dst := filepath.Join(parent, "proj")
	haves, err := GitRemoteHaves(ctx, parent, srcGit.Remote)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, Export(ctx, &buf, ExportParams{
		DB: conn, Plan: PlanGit, GitHaves: haves, GitClone: true,
		Manifest: Manifest{SessionID: "s1", Root: src, DataDirRel: ".crush", Git: srcGit},
	}))
	_, err = importInto(t, buf.Bytes(), dst, PlanGit)
	require.NoError(t, err)
	require.Equal(t, srcGit.Head, gitOut(t, dst, "rev-parse", "HEAD"), "a commit reachable from no branch still travels")
	require.Equal(t, "HEAD", gitOut(t, dst, "rev-parse", "--abbrev-ref", "HEAD"))
	require.Equal(t, "detached work\n", readFile(t, filepath.Join(dst, "x.txt")))
}

func TestGitMoveRefusesDivergedBranch(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	origin, src, _ := gitFixture(t)
	conn := srcDB(t, src)
	dst := filepath.Join(t.TempDir(), "dst")
	gitOut(t, src, "clone", "-q", origin, dst)
	writeFile(t, filepath.Join(dst, "theirs.go"), "package a // only here\n")
	gitOut(t, dst, "add", ".")
	gitOut(t, dst, "commit", "-qm", "destination-only")
	before := gitOut(t, dst, "rev-parse", "HEAD")

	srcGit := ReadGitState(ctx, src)
	var buf bytes.Buffer
	require.NoError(t, Export(ctx, &buf, ExportParams{
		DB: conn, Plan: PlanGit, GitHaves: GitHaves(ctx, dst),
		Manifest: Manifest{SessionID: "s1", Root: src, DataDirRel: ".crush", Git: srcGit},
	}))
	_, err := importInto(t, buf.Bytes(), dst, PlanGit)
	var ce *ConflictError
	require.ErrorAs(t, err, &ce)
	require.Contains(t, ce.Reason, "branch main")
	require.Equal(t, before, gitOut(t, dst, "rev-parse", "HEAD"), "the destination is untouched")
	require.Empty(t, gitOut(t, dst, "status", "--porcelain"))
	require.NoFileExists(t, filepath.Join(dst, ".crush", "crush.db"))
}

func TestGitMoveRefusesUnrelatedOrDirtyCheckout(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	_, src, _ := gitFixture(t)
	conn := srcDB(t, src)
	srcGit := ReadGitState(ctx, src)

	unrelated := filepath.Join(t.TempDir(), "other")
	gitOut(t, src, "init", "-q", "-b", "main", unrelated)
	writeFile(t, filepath.Join(unrelated, "x"), "x")
	gitOut(t, unrelated, "add", ".")
	gitOut(t, unrelated, "commit", "-qm", "other project")

	var buf bytes.Buffer
	require.NoError(t, Export(ctx, &buf, ExportParams{
		DB: conn, Plan: PlanGit,
		Manifest: Manifest{SessionID: "s1", Root: src, DataDirRel: ".crush", Git: srcGit},
	}))
	_, err := importInto(t, buf.Bytes(), unrelated, PlanGit)
	var ce *ConflictError
	require.ErrorAs(t, err, &ce)
	require.Contains(t, ce.Reason, "unrelated")
	require.NoFileExists(t, filepath.Join(unrelated, "edit.go"))

	writeFile(t, filepath.Join(unrelated, "x"), "dirty")
	_, err = importInto(t, buf.Bytes(), unrelated, PlanGit)
	require.ErrorAs(t, err, &ce)
	require.Contains(t, ce.Reason, "changed during the transfer")
	require.Equal(t, "dirty", readFile(t, filepath.Join(unrelated, "x")))
}

func TestGitMovePlanMustMatchBundle(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	_, src, _ := gitFixture(t)
	conn := srcDB(t, src)
	var buf bytes.Buffer
	require.NoError(t, Export(ctx, &buf, ExportParams{
		DB: conn, Plan: PlanGit,
		Manifest: Manifest{SessionID: "s1", Root: src, DataDirRel: ".crush", Git: ReadGitState(ctx, src)},
	}))
	_, err := importInto(t, buf.Bytes(), filepath.Join(t.TempDir(), "p"), PlanFresh)
	require.ErrorIs(t, err, ErrFormat)
}

func TestApplyGitRejectsUnsafeDeletions(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	origin, src, _ := gitFixture(t)
	dst := filepath.Join(t.TempDir(), "dst")
	gitOut(t, src, "clone", "-q", origin, dst)
	before := gitOut(t, dst, "rev-parse", "HEAD")
	srcHead := gitOut(t, src, "rev-parse", "HEAD")
	gitOut(t, dst, "fetch", "-q", src, "main")
	outside := filepath.Join(filepath.Dir(dst), "victim")
	writeFile(t, outside, "keep")
	for _, bad := range []string{"../victim", "/etc/passwd", ".git/HEAD", ".GIT/index", "sub/.Git/config", "./edit.go", "not-tracked.go"} {
		err := applyGit(ctx, dst, "", t.TempDir(), ".crush", &GitMove{Head: srcHead, Branch: "main", Deleted: []string{bad}})
		require.ErrorIs(t, err, ErrFormat, bad)
		require.Equal(t, before, gitOut(t, dst, "rev-parse", "HEAD"), "refused before checkout: %s", bad)
	}
	require.FileExists(t, outside)
	require.FileExists(t, filepath.Join(dst, ".git", "HEAD"))
}

func TestApplyGitRollsBackOnLateFailure(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	origin, src, _ := gitFixture(t)
	dst := filepath.Join(t.TempDir(), "dst")
	gitOut(t, src, "clone", "-q", origin, dst)
	before := gitOut(t, dst, "rev-parse", "HEAD")
	srcHead := gitOut(t, src, "rev-parse", "HEAD")
	gitOut(t, dst, "fetch", "-q", src, "main", "side")

	// A staged directory where the new HEAD has a file makes the final
	// overlay fail after checkout and ref updates.
	files := t.TempDir()
	writeFile(t, filepath.Join(files, "big.txt", "inner"), "x")
	err := applyGit(ctx, dst, "", files, ".crush", &GitMove{
		Head: srcHead, Branch: "main",
		Refs: map[string]string{"refs/heads/main": srcHead, "refs/heads/side": srcHead},
	})
	require.ErrorContains(t, err, "not a directory", "the failure happens in the final overlay")
	require.Equal(t, before, gitOut(t, dst, "rev-parse", "HEAD"))
	require.Equal(t, "main", gitOut(t, dst, "rev-parse", "--abbrev-ref", "HEAD"))
	require.Equal(t, before, gitOut(t, dst, "rev-parse", "main"), "branch updates are undone")
	require.Empty(t, gitOut(t, dst, "for-each-ref", "refs/heads/side"), "created branches are removed")
	require.Empty(t, gitOut(t, dst, "status", "--porcelain", "--untracked-files=all"))
}

func TestGitMoveClonesWhenSourceIsBehindOrigin(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	origin, src, _ := gitFixture(t)
	other := filepath.Join(t.TempDir(), "other")
	gitOut(t, src, "clone", "-q", origin, other)
	writeFile(t, filepath.Join(other, "later.go"), "package a // pushed by someone else\n")
	gitOut(t, other, "add", ".")
	gitOut(t, other, "commit", "-qm", "later")
	gitOut(t, other, "push", "-q", "origin", "main")

	conn := srcDB(t, src)
	srcGit := ReadGitState(ctx, src)
	parent := t.TempDir()
	dst := filepath.Join(parent, "proj")
	haves, err := GitRemoteHaves(ctx, parent, srcGit.Remote)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, Export(ctx, &buf, ExportParams{
		DB: conn, Plan: PlanGit, GitHaves: haves, GitClone: true,
		Manifest: Manifest{SessionID: "s1", Root: src, DataDirRel: ".crush", Git: srcGit},
	}))
	_, err = importInto(t, buf.Bytes(), dst, PlanGit)
	require.NoError(t, err, "a diverged origin branch is not the destination's own work")
	requireSameWork(t, src, dst)
	require.NoFileExists(t, filepath.Join(dst, "later.go"))
}

func TestGitMoveParksDivergedSideBranch(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	origin, src, _ := gitFixture(t)
	conn := srcDB(t, src)
	dst := filepath.Join(t.TempDir(), "dst")
	gitOut(t, src, "clone", "-q", origin, dst)
	gitOut(t, dst, "checkout", "-q", "-b", "side")
	writeFile(t, filepath.Join(dst, "mine.go"), "package a // destination side work\n")
	gitOut(t, dst, "add", ".")
	gitOut(t, dst, "commit", "-qm", "dest side")
	destSide := gitOut(t, dst, "rev-parse", "HEAD")
	gitOut(t, dst, "checkout", "-q", "main")

	srcGit := ReadGitState(ctx, src)
	var buf bytes.Buffer
	require.NoError(t, Export(ctx, &buf, ExportParams{
		DB: conn, Plan: PlanGit, GitHaves: GitHaves(ctx, dst),
		Manifest: Manifest{SessionID: "s1", Root: src, DataDirRel: ".crush", Git: srcGit},
	}))
	_, err := importInto(t, buf.Bytes(), dst, PlanGit)
	require.NoError(t, err)
	require.Equal(t, srcGit.Head, gitOut(t, dst, "rev-parse", "HEAD"))
	require.Equal(t, destSide, gitOut(t, dst, "rev-parse", "side"), "the destination's diverged branch is kept")
	require.Equal(t, srcGit.Refs["refs/heads/side"], gitOut(t, dst, "rev-parse", "refs/crush/moved/heads/side"), "the source's tip is parked")
}

func TestGitMoveRefusesIgnoredCollision(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	origin, src, _ := gitFixture(t)
	// The source commits a file the destination keeps ignored.
	writeFile(t, filepath.Join(src, "local.cfg"), "from source\n")
	gitOut(t, src, "add", "local.cfg")
	gitOut(t, src, "commit", "-qm", "track local.cfg")
	conn := srcDB(t, src)
	dst := filepath.Join(t.TempDir(), "dst")
	gitOut(t, src, "clone", "-q", origin, dst)
	writeFile(t, filepath.Join(dst, ".git", "info", "exclude"), "local.cfg\n")
	writeFile(t, filepath.Join(dst, "local.cfg"), "precious\n")
	before := gitOut(t, dst, "rev-parse", "HEAD")

	var buf bytes.Buffer
	require.NoError(t, Export(ctx, &buf, ExportParams{
		DB: conn, Plan: PlanGit, GitHaves: GitHaves(ctx, dst),
		Manifest: Manifest{SessionID: "s1", Root: src, DataDirRel: ".crush", Git: ReadGitState(ctx, src)},
	}))
	_, err := importInto(t, buf.Bytes(), dst, PlanGit)
	var ce *ConflictError
	require.ErrorAs(t, err, &ce)
	require.Contains(t, ce.Reason, "local.cfg")
	require.Equal(t, "precious\n", readFile(t, filepath.Join(dst, "local.cfg")))
	require.Equal(t, before, gitOut(t, dst, "rev-parse", "HEAD"))
}

func TestGitMoveRefusesOrphanedDetachedHead(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	origin, src, _ := gitFixture(t)
	conn := srcDB(t, src)
	dst := filepath.Join(t.TempDir(), "dst")
	gitOut(t, src, "clone", "-q", origin, dst)
	gitOut(t, dst, "checkout", "-q", "--detach")
	writeFile(t, filepath.Join(dst, "orphan.go"), "package a\n")
	gitOut(t, dst, "add", ".")
	gitOut(t, dst, "commit", "-qm", "only on a detached HEAD")
	before := gitOut(t, dst, "rev-parse", "HEAD")

	var buf bytes.Buffer
	require.NoError(t, Export(ctx, &buf, ExportParams{
		DB: conn, Plan: PlanGit, GitHaves: GitHaves(ctx, dst),
		Manifest: Manifest{SessionID: "s1", Root: src, DataDirRel: ".crush", Git: ReadGitState(ctx, src)},
	}))
	_, err := importInto(t, buf.Bytes(), dst, PlanGit)
	var ce *ConflictError
	require.ErrorAs(t, err, &ce)
	require.Contains(t, ce.Reason, "detached")
	require.Equal(t, before, gitOut(t, dst, "rev-parse", "HEAD"))
}

func TestGitMoveShipsSkipWorktreeEdits(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	_, src, _ := gitFixture(t)
	gitOut(t, src, "update-index", "--skip-worktree", "big.txt")
	writeFile(t, filepath.Join(src, "big.txt"), "hidden local edit\n")
	unchanged, _, err := gitWorkChanges(ctx, src, gitOut(t, src, "rev-parse", "HEAD"))
	require.NoError(t, err)
	require.False(t, unchanged["big.txt"], "skip-worktree files always travel")
	require.True(t, unchanged[".gitignore"])
	require.False(t, unchanged["edit.go"])
}

func TestGitCloneable(t *testing.T) {
	t.Setenv(LocalRemotesEnv, "")
	for remote, want := range map[string]bool{
		"https://github.com/a/b.git": true,
		"ssh://git@host/a/b":         true,
		"git@github.com:a/b.git":     true,
		"git://host/a":               true,
		"file:///srv/repo.git":       false,
		"/srv/repo.git":              false,
		"../origin.git":              false,
		"ext::sh -c touch% /tmp/x":   false,
		"-uhelp":                     false,
		"":                           false,
		"./a:b":                      false,
	} {
		require.Equal(t, want, GitCloneable(remote), remote)
	}
	t.Setenv(LocalRemotesEnv, "1")
	require.True(t, GitCloneable("/srv/repo.git"))
	require.True(t, GitCloneable("file:///srv/repo.git"))
	require.False(t, GitCloneable("../origin.git"), "relative paths are never cloneable")
}

func TestApplyGitValidatesManifest(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	origin, src, _ := gitFixture(t)
	dst := filepath.Join(t.TempDir(), "dst")
	gitOut(t, src, "clone", "-q", origin, dst)
	head := gitOut(t, dst, "rev-parse", "HEAD")
	for name, gm := range map[string]*GitMove{
		"revision expression": {Head: "HEAD~1"},
		"option as head":      {Head: "--orphan=x"},
		"option as branch":    {Head: head, Branch: "-f", Refs: map[string]string{"refs/heads/-f": head}},
		"branch not in refs":  {Head: head, Branch: "main"},
		"branch elsewhere":    {Head: head, Branch: "main", Refs: map[string]string{"refs/heads/main": strings.Repeat("a", 40)}},
		"bad ref name":        {Head: head, Refs: map[string]string{"refs/heads/a..b": head}},
		"non-branch ref":      {Head: head, Refs: map[string]string{"refs/tags/v1": head}},
		"bad ref value":       {Head: head, Refs: map[string]string{"refs/heads/x": "main"}},
	} {
		require.ErrorIs(t, applyGit(ctx, dst, "", t.TempDir(), ".crush", gm), ErrFormat, name)
	}
	require.Equal(t, head, gitOut(t, dst, "rev-parse", "HEAD"))
}

func TestApplyGitRefusesHiddenDestinationEdits(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	origin, src, _ := gitFixture(t)
	dst := filepath.Join(t.TempDir(), "dst")
	gitOut(t, src, "clone", "-q", origin, dst)
	head := gitOut(t, dst, "rev-parse", "HEAD")
	gitOut(t, dst, "update-index", "--skip-worktree", "edit.go")
	writeFile(t, filepath.Join(dst, "edit.go"), "precious hidden edit\n")
	require.Empty(t, gitOut(t, dst, "status", "--porcelain"), "status hides the edit")
	err := applyGit(ctx, dst, "", t.TempDir(), ".crush", &GitMove{Head: head, Branch: "main", Refs: map[string]string{"refs/heads/main": head}})
	var ce *ConflictError
	require.ErrorAs(t, err, &ce)
	require.Contains(t, ce.Reason, "edit.go")
	require.Equal(t, "precious hidden edit\n", readFile(t, filepath.Join(dst, "edit.go")))
}

func TestOverlayNeverWritesIntoGitDir(t *testing.T) {
	t.Parallel()
	staging, root := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
	writeFile(t, filepath.Join(staging, ".GIT", "hooks", "post-checkout"), "#!/bin/sh\n")
	writeFile(t, filepath.Join(staging, ".git", "config"), "[core]\n")
	require.NoError(t, os.Symlink("/tmp", filepath.Join(staging, ".git", "link")))
	writeFile(t, filepath.Join(staging, "ok.txt"), "ok")
	require.NoError(t, overlay(staging, root, true))
	require.FileExists(t, filepath.Join(root, "ok.txt"))
	require.NoFileExists(t, filepath.Join(root, ".git", "config"))
	require.NoFileExists(t, filepath.Join(root, ".GIT", "hooks", "post-checkout"))
	_, err := os.Lstat(filepath.Join(root, ".git", "link"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestGitMoveCloneDropsBranchesSourceLacks(t *testing.T) {
	gitEnv(t)
	ctx := context.Background()
	_, src, _ := gitFixture(t)
	gitOut(t, src, "stash", "-q", "-u")
	gitOut(t, src, "checkout", "-q", "-b", "feature")
	gitOut(t, src, "branch", "-D", "main", "side")
	conn := srcDB(t, src)
	srcGit := ReadGitState(ctx, src)
	parent := t.TempDir()
	dst := filepath.Join(parent, "proj")
	haves, err := GitRemoteHaves(ctx, parent, srcGit.Remote)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, Export(ctx, &buf, ExportParams{
		DB: conn, Plan: PlanGit, GitHaves: haves, GitClone: true,
		Manifest: Manifest{SessionID: "s1", Root: src, DataDirRel: ".crush", Git: srcGit},
	}))
	_, err = importInto(t, buf.Bytes(), dst, PlanGit)
	require.NoError(t, err)
	require.Equal(t, "feature", gitOut(t, dst, "rev-parse", "--abbrev-ref", "HEAD"))
	require.Equal(t, "refs/heads/feature", gitOut(t, dst, "for-each-ref", "--format=%(refname)", "refs/heads"))
}

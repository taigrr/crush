package gitsync

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return string(out)
}

func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitT(t, dir, "init", "-q", "-b", "main")
	return dir
}

func commit(t *testing.T, dir, file string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(file), 0o644))
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-qm", file)
}

type node struct {
	id   string
	root string
}

// Node IDs are UUIDs; these are fixed so failures are readable.
const (
	idA = "aaaaaaaa-0000-4000-8000-000000000000"
	idB = "bbbbbbbb-0000-4000-8000-000000000000"
	idC = "cccccccc-0000-4000-8000-000000000000"
)

const testRepo = "code/proj"

var (
	keysMu sync.Mutex
	keys   = map[string]ed25519.PrivateKey{}
)

func keyOf(id string) ed25519.PrivateKey {
	keysMu.Lock()
	defer keysMu.Unlock()
	if k, ok := keys[id]; ok {
		return k
	}
	_, k, _ := ed25519.GenerateKey(nil)
	keys[id] = k
	return k
}

func signer(id string) Signer {
	return func(p []byte) []byte { return ed25519.Sign(keyOf(id), p) }
}

func verify(origin string, p, sig []byte) bool {
	return ed25519.Verify(keyOf(origin).Public().(ed25519.PublicKey), p, sig)
}

func refresh(t *testing.T, ctx context.Context, n node) State {
	t.Helper()
	st, _, err := Refresh(ctx, n.root, n.id, testRepo, signer(n.id), 0)
	require.NoError(t, err)
	return st
}

func apply(ctx context.Context, n node, up Update) (bool, error) {
	return Apply(ctx, n.root, n.id, testRepo, up, verify)
}

// exchange pushes everything a is ahead on to b, as the backend would.
func exchange(t *testing.T, ctx context.Context, a, b node) int {
	t.Helper()
	sa := refresh(t, ctx, a)
	sb := refresh(t, ctx, b)
	peerHas := SummaryOf(sb)
	applied := 0
	for _, origin := range Pending(sa, b.id, peerHas) {
		up := wire(t, ctx, a.root, sa, origin, Exclude(sa, peerHas))
		ok, err := apply(ctx, b, up)
		if errors.Is(err, ErrMissingObjects) {
			up = wire(t, ctx, a.root, sa, origin, nil)
			ok, err = apply(ctx, b, up)
		}
		require.NoError(t, err)
		if ok {
			applied++
		}
	}
	return applied
}

// wire builds an update and passes it through Encode and Decode.
func wire(t *testing.T, ctx context.Context, root string, st State, origin string, exclude []string) Update {
	t.Helper()
	up, err := Build(ctx, root, st, origin, exclude)
	require.NoError(t, err)
	defer up.Close()
	var buf bytes.Buffer
	require.NoError(t, Encode(&buf, up))
	got, err := Decode(&buf, 1<<30)
	require.NoError(t, err)
	t.Cleanup(got.Close)
	return got
}

func remoteHead(t *testing.T, dir, origin, branch string) string {
	t.Helper()
	heads, err := listRefs(context.Background(), dir, RemotePrefix+origin+"/")
	require.NoError(t, err)
	return heads[branch]
}

func TestRelayConverges(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a, b, c := node{idA, newRepo(t)}, node{idB, newRepo(t)}, node{idC, newRepo(t)}
	commit(t, a.root, "a1")
	commit(t, b.root, "b1")

	require.Equal(t, 1, exchange(t, ctx, a, b))
	require.Equal(t, 2, exchange(t, ctx, b, c), "b relays a's branches")
	require.Equal(t, 0, exchange(t, ctx, c, b), "nothing bounces back")
	require.Equal(t, 1, exchange(t, ctx, c, a), "c relays b's branches to a")

	aHead := gitT(t, a.root, "rev-parse", "main")
	require.Equal(t, aHead[:40], remoteHead(t, c.root, idA, "main"))
	require.Equal(t, gitT(t, b.root, "rev-parse", "main")[:40], remoteHead(t, a.root, idB, "main"))

	commit(t, a.root, "a2")
	require.Equal(t, 1, exchange(t, ctx, a, b))
	require.Equal(t, 1, exchange(t, ctx, b, c))
	require.Equal(t, 0, exchange(t, ctx, a, c), "c already has a's newest snapshot")
	require.Equal(t, gitT(t, a.root, "rev-parse", "main")[:40], remoteHead(t, c.root, idA, "main"))
}

func TestDeletedBranchDisappears(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a, b := node{idA, newRepo(t)}, node{idB, newRepo(t)}
	commit(t, a.root, "a1")
	gitT(t, a.root, "branch", "feature")
	exchange(t, ctx, a, b)
	require.NotEmpty(t, remoteHead(t, b.root, idA, "feature"))

	gitT(t, a.root, "branch", "-D", "feature")
	require.Equal(t, 1, exchange(t, ctx, a, b))
	require.Empty(t, remoteHead(t, b.root, idA, "feature"))
	require.NotEmpty(t, remoteHead(t, b.root, idA, "main"))
}

func TestStaleAndDuplicateUpdatesIgnored(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a, b := node{idA, newRepo(t)}, node{idB, newRepo(t)}
	commit(t, a.root, "a1")
	st1 := refresh(t, ctx, a)
	old := wire(t, ctx, a.root, st1, idA, nil)

	commit(t, a.root, "a2")
	st2, changed, err := Refresh(ctx, a.root, a.id, testRepo, signer(a.id), 0)
	require.NoError(t, err)
	require.True(t, changed)
	cur := wire(t, ctx, a.root, st2, idA, nil)

	ok, err := apply(ctx, b, cur)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = apply(ctx, b, cur)
	require.NoError(t, err)
	require.False(t, ok, "duplicate")
	ok, err = apply(ctx, b, old)
	require.NoError(t, err)
	require.False(t, ok, "stale")
	require.Equal(t, gitT(t, a.root, "rev-parse", "main")[:40], remoteHead(t, b.root, idA, "main"))
}

func TestApplyLeavesLocalStateAlone(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a, b := node{idA, newRepo(t)}, node{idB, newRepo(t)}
	commit(t, a.root, "shared")
	commit(t, b.root, "local")
	require.NoError(t, os.WriteFile(filepath.Join(b.root, "dirty"), []byte("x"), 0o644))
	before := gitT(t, b.root, "rev-parse", "main")

	exchange(t, ctx, a, b)
	require.Equal(t, before, gitT(t, b.root, "rev-parse", "main"))
	require.FileExists(t, filepath.Join(b.root, "dirty"))
	require.NoFileExists(t, filepath.Join(b.root, "shared"))

	own := Update{Origin: idB, Snapshot: Snapshot{Version: 1 << 62}}
	ok, err := apply(ctx, b, own)
	require.NoError(t, err)
	require.False(t, ok, "a node never accepts snapshots of itself")
}

func TestIsRepoRoot(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	repo := newRepo(t)
	sub := filepath.Join(repo, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	require.True(t, IsRepoRoot(ctx, repo))
	require.False(t, IsRepoRoot(ctx, sub))
	require.False(t, IsRepoRoot(ctx, t.TempDir()))
	commit(t, repo, "f")
	wt := filepath.Join(t.TempDir(), "wt")
	gitT(t, repo, "worktree", "add", "-q", wt)
	require.False(t, IsRepoRoot(ctx, wt), "linked worktree")
}

func TestMissingObjectsFallsBackToFull(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a, b := node{idA, newRepo(t)}, node{idB, newRepo(t)}
	commit(t, a.root, "a1")
	st := refresh(t, ctx, a)
	base := st.Origins[idA].Heads["main"]
	commit(t, a.root, "a2")
	st = refresh(t, ctx, a)

	// b claims to hold a1 but does not (e.g. it was pruned).
	up := wire(t, ctx, a.root, st, idA, []string{base})
	_, err := apply(ctx, b, up)
	require.ErrorIs(t, err, ErrMissingObjects)
	require.Empty(t, remoteHead(t, b.root, idA, "main"), "no ref points at a missing commit")

	ok, err := apply(ctx, b, wire(t, ctx, a.root, st, idA, nil))
	require.NoError(t, err)
	require.True(t, ok)
}

func TestBootstrap(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a := node{idA, newRepo(t)}
	commit(t, a.root, "a1")
	gitT(t, a.root, "remote", "add", "origin", "https://example.invalid/repo.git")
	st := refresh(t, ctx, a)

	dst := filepath.Join(t.TempDir(), "x", "proj")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, "empty", "dirs"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".crush"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dst, ".crush", "crush.db"), []byte("replica"), 0o644))
	require.False(t, CanBootstrap(ctx, dst))
	require.True(t, CanBootstrap(ctx, dst, ".crush"))
	require.NoError(t, Bootstrap(ctx, dst, idB, testRepo, wire(t, ctx, a.root, st, idA, nil), verify, Branch(ctx, a.root), OriginURL(ctx, a.root), ".crush"))
	require.FileExists(t, filepath.Join(dst, ".crush", "crush.db"))
	require.FileExists(t, filepath.Join(dst, "a1"))
	require.Equal(t, gitT(t, a.root, "rev-parse", "main"), gitT(t, dst, "rev-parse", "main"))
	require.Equal(t, "https://example.invalid/repo.git", OriginURL(ctx, dst))
	require.True(t, IsRepoRoot(ctx, dst))

	other := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(other, "f"), nil, 0o644))
	require.Error(t, Bootstrap(ctx, other, idB, testRepo, wire(t, ctx, a.root, st, idA, nil), verify, "main", ""))

	// A forged snapshot never reaches the disk.
	forged := wire(t, ctx, a.root, st, idA, nil)
	forged.Snapshot.Version++
	empty := filepath.Join(t.TempDir(), "forged")
	require.ErrorIs(t, Bootstrap(ctx, empty, idB, testRepo, forged, verify, "main", ""), ErrInvalidSnapshot)
	require.NoDirExists(t, empty)
}

func TestForgedAndInjectedSnapshotsRejected(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a, b := node{idA, newRepo(t)}, node{idB, newRepo(t)}
	commit(t, a.root, "a1")
	commit(t, b.root, "b1")
	bMain := gitT(t, b.root, "rev-parse", "main")
	st := refresh(t, ctx, a)
	good := wire(t, ctx, a.root, st, idA, nil)
	sha := st.Origins[idA].Heads["main"]

	resign := func(up Update, as string) Update {
		up.Snapshot.Sig = signer(as)(payload(up.Origin, up.Snapshot))
		return up
	}
	cases := map[string]Update{}
	{
		up := good
		up.Snapshot.Version = 1 << 62
		cases["version raised without a signature"] = up
	}
	{
		up := good
		up.Origin = idC
		cases["relayer claims another origin"] = resign(up, idB)
	}
	{
		up := good
		up.Snapshot.Repo = "code/other"
		cases["replayed into another repository"] = resign(up, idA)
	}
	{
		up := good
		up.Snapshot.Heads = map[string]string{"x " + sha + "\nupdate refs/heads/main " + sha: sha}
		cases["newline in a branch name"] = resign(up, idA)
	}
	for _, bad := range []string{"-x", "a..b", "a b", "x.lock", ".hidden", "a\x00b", "@", "a@{1}", "a/", "a//b"} {
		up := good
		up.Snapshot.Heads = map[string]string{bad: sha}
		cases[fmt.Sprintf("branch %q", bad)] = resign(up, idA)
	}
	{
		up := good
		up.Snapshot.Heads = map[string]string{"main": "HEAD"}
		cases["object id that is not a sha"] = resign(up, idA)
	}
	{
		up := good
		up.Origin = "../../heads"
		cases["origin that is not a node id"] = up
	}
	for name, up := range cases {
		_, err := apply(ctx, b, up)
		require.ErrorIs(t, err, ErrInvalidSnapshot, name)
	}
	require.Equal(t, bMain, gitT(t, b.root, "rev-parse", "main"))
	out := gitT(t, b.root, "for-each-ref", "--format=%(refname)")
	require.NotContains(t, out, "crush-", "nothing was written")

	ok, err := apply(ctx, b, good)
	require.NoError(t, err)
	require.True(t, ok, "the genuine snapshot still applies")
}

func TestBranchRenamedIntoDirectory(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a, b := node{idA, newRepo(t)}, node{idB, newRepo(t)}
	commit(t, a.root, "a1")
	gitT(t, a.root, "branch", "foo")
	exchange(t, ctx, a, b)
	require.NotEmpty(t, remoteHead(t, b.root, idA, "foo"))

	gitT(t, a.root, "branch", "-m", "foo", "foo/bar")
	require.Equal(t, 1, exchange(t, ctx, a, b))
	require.Empty(t, remoteHead(t, b.root, idA, "foo"))
	require.NotEmpty(t, remoteHead(t, b.root, idA, "foo/bar"))
}

func TestLargeHeaderDecodes(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a, b := node{idA, newRepo(t)}, node{idB, newRepo(t)}
	commit(t, a.root, "a1")
	var stdin strings.Builder
	head := gitT(t, a.root, "rev-parse", "main")[:40]
	for i := range 300 {
		fmt.Fprintf(&stdin, "create refs/heads/feature/branch-number-%04d %s\n", i, head)
	}
	cmd := exec.Command("git", "-C", a.root, "update-ref", "--stdin")
	cmd.Stdin = strings.NewReader(stdin.String())
	require.NoError(t, cmd.Run())

	require.Equal(t, 1, exchange(t, ctx, a, b))
	require.Equal(t, head, remoteHead(t, b.root, idA, "feature/branch-number-0299"))
}

func TestDecodeLimit(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a := node{idA, newRepo(t)}
	commit(t, a.root, "a1")
	up, err := Build(ctx, a.root, refresh(t, ctx, a), idA, nil)
	require.NoError(t, err)
	defer up.Close()
	var buf bytes.Buffer
	require.NoError(t, Encode(&buf, up))
	_, err = Decode(bytes.NewReader(buf.Bytes()), int64(buf.Len()/2))
	require.ErrorIs(t, err, ErrTooLarge)
	got, err := Decode(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err)
	got.Close()
}

func TestLostStateNeverReusesAVersion(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a := node{idA, newRepo(t)}
	commit(t, a.root, "a1")
	held := refresh(t, ctx, a).Origins[idA].Version

	gitDir := filepath.Join(a.root, ".git")
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, stateFile), []byte("{not json"), 0o644))
	// Peers report holding a version far ahead of this node's clock.
	st, changed, err := Refresh(ctx, a.root, a.id, testRepo, signer(a.id), held+1_000_000)
	require.NoError(t, err)
	require.True(t, changed)
	require.Greater(t, st.Origins[idA].Version, held+1_000_000)
	require.FileExists(t, filepath.Join(gitDir, stateFile+".corrupt"))
}

func TestValidRemoteURL(t *testing.T) {
	for _, ok := range []string{"https://github.com/x/y.git", "ssh://git@host/x", "git@github.com:x/y.git", "git://host/x"} {
		require.True(t, ValidRemoteURL(ok), ok)
	}
	for _, bad := range []string{"", "ext::sh -c touch% /tmp/pwned", "fd::17", "file:///etc", "/srv/repo", "../repo", "-uhttps://x", "https://", "a@b:c::d"} {
		require.False(t, ValidRemoteURL(bad), bad)
	}
}

func TestBootstrapRefusesNestingAndCleansUp(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a := node{idA, newRepo(t)}
	commit(t, a.root, "a1")
	st := refresh(t, ctx, a)

	parent := newRepo(t)
	nested := filepath.Join(parent, "sub", "proj")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	require.False(t, CanBootstrap(ctx, nested))
	require.Error(t, Bootstrap(ctx, nested, idB, testRepo, wire(t, ctx, a.root, st, idA, nil), verify, "main", ""))
	require.NoDirExists(t, filepath.Join(nested, ".git"))

	// A bootstrap that fails after git init leaves no repository behind,
	// so the next attempt bootstraps again instead of skipping the
	// checkout.
	dst := filepath.Join(t.TempDir(), "proj")
	partial := wire(t, ctx, a.root, st, idA, []string{st.Origins[idA].Heads["main"]})
	require.ErrorIs(t, Bootstrap(ctx, dst, idB, testRepo, partial, verify, "main", ""), ErrMissingObjects)
	require.NoDirExists(t, filepath.Join(dst, ".git"))
	require.True(t, CanBootstrap(ctx, dst))
	require.NoError(t, Bootstrap(ctx, dst, idB, testRepo, wire(t, ctx, a.root, st, idA, nil), verify, "main", ""))
	require.FileExists(t, filepath.Join(dst, "a1"))
}

func TestClampFloor(t *testing.T) {
	now := time.Now()
	require.Zero(t, ClampFloor(-1, now))
	require.Zero(t, ClampFloor(math.MaxInt64, now), "absurd floors from peers are ignored")
	require.Zero(t, ClampFloor(now.Add(30*24*time.Hour).UnixMilli(), now))
	ahead := now.Add(time.Hour).UnixMilli()
	require.Equal(t, ahead, ClampFloor(ahead, now))

	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a := node{idA, newRepo(t)}
	commit(t, a.root, "a1")
	st, _, err := Refresh(ctx, a.root, a.id, testRepo, signer(a.id), math.MaxInt64)
	require.NoError(t, err)
	v := st.Origins[idA].Version
	require.Positive(t, v)
	_, changed, err := Refresh(ctx, a.root, a.id, testRepo, signer(a.id), math.MaxInt64)
	require.NoError(t, err)
	require.False(t, changed, "a lying floor never makes this node re-sign every pass")
}

func TestTruncatedBundleIsNotMissingObjects(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a := node{idA, newRepo(t)}
	commit(t, a.root, "a1")
	up, err := Build(ctx, a.root, refresh(t, ctx, a), idA, nil)
	require.NoError(t, err)
	defer up.Close()
	var buf bytes.Buffer
	require.NoError(t, Encode(&buf, up))
	cut := buf.Bytes()[:buf.Len()-10]
	_, err = Decode(bytes.NewReader(cut), 1<<30)
	require.ErrorIs(t, err, ErrTruncated)
	require.NotErrorIs(t, err, ErrMissingObjects)
}

func TestDamagedBundleIsBadNotMissing(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a, b := node{idA, newRepo(t)}, node{idB, newRepo(t)}
	commit(t, a.root, "a1")
	up := wire(t, ctx, a.root, refresh(t, ctx, a), idA, nil)
	data, err := os.ReadFile(up.BundlePath)
	require.NoError(t, err)
	for i := len(data) / 2; i < len(data); i++ {
		data[i] ^= 0xff
	}
	require.NoError(t, os.WriteFile(up.BundlePath, data, 0o644))
	_, err = apply(ctx, b, up)
	require.ErrorIs(t, err, ErrBadBundle)
	require.NotErrorIs(t, err, ErrMissingObjects)
}

func TestFailedCheckoutLeavesRootBootstrappable(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := context.Background()
	a := node{idA, newRepo(t)}
	commit(t, a.root, "a1")
	st := refresh(t, ctx, a)
	dst := filepath.Join(t.TempDir(), "new", "proj")
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	require.Error(t, Bootstrap(cctx, dst, idB, testRepo, wire(t, ctx, a.root, st, idA, nil), verify, "main", ""))
	require.NoDirExists(t, filepath.Dir(dst), "directories created for the bootstrap are removed")
	require.NoError(t, Bootstrap(ctx, dst, idB, testRepo, wire(t, ctx, a.root, st, idA, nil), verify, "main", ""))
	require.FileExists(t, filepath.Join(dst, "a1"))
}

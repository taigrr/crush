package backend

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/gitsync"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/registry"
)

// gitPeerBridge connects a backend to one peer backend in-process. The
// two nodes have different home directories (as macOS and Linux do), so
// the peer resolves every root under its own home while it serves a
// call. Tests using it must not run in parallel.
type gitPeerBridge struct {
	id, peerID string
	peer       *Backend
	srcHome    string
	dstHome    string
	summaries  int
	sends      int
}

// asPeer runs fn with the peer's home as this process's home.
func (g *gitPeerBridge) asPeer(fn func()) {
	transferHome = func() string { return g.dstHome }
	defer func() { transferHome = func() string { return g.srcHome } }()
	fn()
}

const (
	gitNodeA = "aaaaaaaa-0000-4000-8000-000000000000"
	gitNodeB = "bbbbbbbb-0000-4000-8000-000000000000"
)

var (
	gitKeysMu sync.Mutex
	gitKeys   = map[string]ed25519.PrivateKey{}
)

func gitKey(id string) ed25519.PrivateKey {
	gitKeysMu.Lock()
	defer gitKeysMu.Unlock()
	if k, ok := gitKeys[id]; ok {
		return k
	}
	_, k, _ := ed25519.GenerateKey(nil)
	gitKeys[id] = k
	return k
}

func (g *gitPeerBridge) SignGitSnapshot(p []byte) []byte { return ed25519.Sign(gitKey(g.id), p) }

func (g *gitPeerBridge) VerifyGitSnapshot(origin string, p, sig []byte) bool {
	return ed25519.Verify(gitKey(origin).Public().(ed25519.PublicKey), p, sig)
}

func (g *gitPeerBridge) NodeID() string                        { return g.id }
func (g *gitPeerBridge) NodeName() string                      { return g.id }
func (g *gitPeerBridge) PublishAttention(proto.AttentionEvent) {}
func (g *gitPeerBridge) SwarmLookup(context.Context, string) ([]SwarmLookupResult, error) {
	return nil, nil
}

func (g *gitPeerBridge) SwarmSend(context.Context, SwarmLookupResult, proto.SwarmMessage, proto.PermissionPolicy) (SwarmSendResult, error) {
	return SwarmSendResult{}, nil
}

func (g *gitPeerBridge) RemoteOverviews(context.Context) RemoteOverviews {
	return RemoteOverviews{Reachable: map[string]bool{g.peerID: true}}
}

func (g *gitPeerBridge) GitSyncSummary(ctx context.Context, _ string, req proto.GitSyncSummaryRequest) (out proto.GitSyncSummaryResponse, err error) {
	g.summaries++
	g.asPeer(func() { out = g.peer.GitSyncSummary(ctx, req) })
	return out, nil
}

func (g *gitPeerBridge) GitSyncSend(ctx context.Context, _ string, req GitSyncSendRequest, body io.Reader) (out proto.GitSyncSendResponse, err error) {
	g.sends++
	g.asPeer(func() { out, err = g.peer.GitSyncReceive(ctx, g.id, req, body) })
	return out, err
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}

func TestGitSyncBootstrapsAndUpdatesPeer(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := t.Context()
	srcHome, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dstHome, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	orig := transferHome
	transferHome = func() string { return srcHome }
	t.Cleanup(func() { transferHome = orig })
	srcBase := filepath.Join(srcHome, "code")
	dstBase := filepath.Join(dstHome, "code")

	src, _ := newTestBackend(t)
	src.registryPtr.Store(registry.NewWithPath(filepath.Join(t.TempDir(), "src.jsonl")))
	dst, _ := newTestBackend(t)
	dst.registryPtr.Store(registry.NewWithPath(filepath.Join(t.TempDir(), "dst.jsonl")))
	dst.SetClusterBridge(&gitPeerBridge{id: gitNodeB, peerID: gitNodeA})

	repo := filepath.Join(srcBase, "proj")
	plain := filepath.Join(srcBase, "notes")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	require.NoError(t, os.MkdirAll(plain, 0o755))
	gitOut(t, repo, "init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n"), 0o644))
	gitOut(t, repo, "add", ".")
	gitOut(t, repo, "commit", "-qm", "init")
	for _, r := range []string{repo, plain} {
		require.NoError(t, src.reg().Add(registry.Entry{Root: r, DataDir: filepath.Join(r, ".crush")}))
	}

	// Session replication may already have created the skeleton.
	mirror := filepath.Join(dstBase, "proj")
	require.NoError(t, os.MkdirAll(filepath.Join(mirror, ".crush"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(mirror, ".crush", "crush.db"), []byte("replica"), 0o644))

	bridge := &gitPeerBridge{id: gitNodeA, peerID: gitNodeB, peer: dst, srcHome: srcHome, dstHome: dstHome}
	src.SetClusterBridge(bridge)
	s := newGitSyncer()

	var entries []registry.Entry
	src.gitSyncOnce(ctx, s)
	require.FileExists(t, filepath.Join(mirror, "main.go"))
	require.Equal(t, gitOut(t, repo, "rev-parse", "main"), gitOut(t, mirror, "rev-parse", "main"))
	require.Equal(t, gitOut(t, repo, "rev-parse", "main"), gitOut(t, mirror, "rev-parse", "refs/remotes/crush-"+gitNodeA+"/main"))
	require.NoDirExists(t, filepath.Join(dstBase, "notes"), "plain folders are never synced")
	entries, err = dst.reg().List()
	require.NoError(t, err)
	require.Len(t, entries, 1)

	// Idle: no traffic at all.
	summaries, sends := bridge.summaries, bridge.sends
	src.gitSyncOnce(ctx, s)
	require.Equal(t, summaries, bridge.summaries)
	require.Equal(t, sends, bridge.sends)

	// A regular commit is pushed into a/'s namespace only.
	peerMain := gitOut(t, mirror, "rev-parse", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "b.go"), []byte("package main\n"), 0o644))
	gitOut(t, repo, "add", ".")
	gitOut(t, repo, "commit", "-qm", "two")
	src.gitSyncOnce(ctx, s)
	require.Equal(t, gitOut(t, repo, "rev-parse", "main"), gitOut(t, mirror, "rev-parse", "refs/remotes/crush-"+gitNodeA+"/main"))
	require.Equal(t, peerMain, gitOut(t, mirror, "rev-parse", "main"), "the peer's own branch is untouched")
	require.NoFileExists(t, filepath.Join(mirror, "b.go"), "the peer's working tree is untouched")
}

func TestGitSyncReceiveRefusesNonRepo(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	b, _ := newTestBackend(t)
	b.registryPtr.Store(registry.NewWithPath(filepath.Join(t.TempDir(), "r.jsonl")))
	b.SetClusterBridge(&gitPeerBridge{id: gitNodeB})
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "file"), []byte("x"), 0o644))
	resp := b.GitSyncSummary(t.Context(), proto.GitSyncSummaryRequest{Roots: []proto.GitSyncRoot{{Root: root}}})
	require.Equal(t, proto.GitSyncUnsupported, resp.Repos[root].Status)
	_, err := b.GitSyncReceive(t.Context(), gitNodeA, GitSyncSendRequest{Root: root, Bootstrap: true}, strings.NewReader(`{"origin":"`+gitNodeA+`","snapshot":{"version":1}}`+"\n"))
	require.ErrorIs(t, err, ErrGitSyncConflict)
}

func TestGitSyncReceiveRequiresAuthenticatedSender(t *testing.T) {
	b, _ := newTestBackend(t)
	b.SetClusterBridge(&gitPeerBridge{id: gitNodeB})
	_, err := b.GitSyncReceive(t.Context(), "", GitSyncSendRequest{Root: t.TempDir()}, strings.NewReader("{}\n"))
	require.ErrorIs(t, err, ErrGitSyncUnauthenticated)
}

func TestGitSyncDestRootMapsHome(t *testing.T) {
	orig := transferHome
	t.Cleanup(func() { transferHome = orig })
	transferHome = func() string { return "/home/me" }
	require.Equal(t, filepath.FromSlash("/home/me/code/proj"), gitSyncDestRoot("/Users/me/code/proj", "code/proj"))
	require.Equal(t, filepath.FromSlash("/srv/proj"), gitSyncDestRoot("/srv/proj", ""))
	require.Equal(t, filepath.FromSlash("/srv/proj"), gitSyncDestRoot("/srv/proj", "../../etc"), "escaping home falls back to the absolute root")
}

func TestGitSyncRefusesRootsOutsideHome(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	orig := transferHome
	transferHome = func() string { return home }
	t.Cleanup(func() { transferHome = orig })

	b, _ := newTestBackend(t)
	b.registryPtr.Store(registry.NewWithPath(filepath.Join(t.TempDir(), "r.jsonl")))
	b.SetClusterBridge(&gitPeerBridge{id: gitNodeB})

	outside, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	target := filepath.Join(outside, "victim")
	resp := b.GitSyncSummary(t.Context(), proto.GitSyncSummaryRequest{Roots: []proto.GitSyncRoot{{Root: target}}})
	require.Equal(t, proto.GitSyncUnsupported, resp.Repos[target].Status, "no bootstrap outside home")
	_, err = b.GitSyncReceive(t.Context(), gitNodeA, GitSyncSendRequest{Root: target, Bootstrap: true}, strings.NewReader("{}\n"))
	require.ErrorIs(t, err, ErrGitSyncConflict)
	require.NoDirExists(t, target)

	// home_rel that climbs out of home is ignored, falling back to the
	// absolute root, which is refused the same way.
	_, err = b.GitSyncReceive(t.Context(), gitNodeA, GitSyncSendRequest{Root: target, HomeRel: "../../" + filepath.Base(outside), Bootstrap: true}, strings.NewReader("{}\n"))
	require.ErrorIs(t, err, ErrGitSyncConflict)

	// Under home, a project is only offered for bootstrap once session
	// replication mirrored its workspace skeleton.
	inside := filepath.Join(home, "code", "proj")
	ask := func(rel string) proto.GitSyncRepoStatus {
		root := "/Users/me/" + rel
		return b.GitSyncSummary(t.Context(), proto.GitSyncSummaryRequest{Roots: []proto.GitSyncRoot{{Root: root, HomeRel: rel}}}).Repos[root].Status
	}
	require.Equal(t, proto.GitSyncUnsupported, ask("code/proj"), "not mirrored yet")
	require.NoDirExists(t, inside, "a summary never creates anything")
	require.NoError(t, os.MkdirAll(filepath.Join(inside, ".crush"), 0o755))
	require.Equal(t, proto.GitSyncMissing, ask("code/proj"))

	// Hidden locations are never written, even when mirrored.
	for _, rel := range []string{".config/autostart", ".ssh/x", "code/.hidden/proj"} {
		require.NoError(t, os.MkdirAll(filepath.Join(home, rel, ".crush"), 0o755))
		require.Equal(t, proto.GitSyncUnsupported, ask(rel), rel)
		_, err = b.GitSyncReceive(t.Context(), gitNodeA, GitSyncSendRequest{Root: "/Users/me/" + rel, HomeRel: rel, Bootstrap: true}, strings.NewReader("{}\n"))
		require.ErrorIs(t, err, ErrGitSyncConflict, rel)
	}

	// A symlink under home cannot lead a write outside it.
	escape := filepath.Join(outside, "escape")
	require.NoError(t, os.MkdirAll(filepath.Join(escape, "proj", ".crush"), 0o755))
	require.NoError(t, os.Symlink(escape, filepath.Join(home, "link")))
	require.Equal(t, proto.GitSyncUnsupported, ask("link/proj"))
	_, err = b.GitSyncReceive(t.Context(), gitNodeA, GitSyncSendRequest{Root: "/Users/me/link/proj", HomeRel: "link/proj", Bootstrap: true}, strings.NewReader("{}\n"))
	require.ErrorIs(t, err, ErrGitSyncConflict)
	require.NoDirExists(t, filepath.Join(escape, "proj", ".git"))
}

func TestGitSyncRecoversFromLostState(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := t.Context()
	srcHome, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dstHome, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	orig := transferHome
	transferHome = func() string { return srcHome }
	t.Cleanup(func() { transferHome = orig })

	src, _ := newTestBackend(t)
	src.registryPtr.Store(registry.NewWithPath(filepath.Join(t.TempDir(), "src.jsonl")))
	dst, _ := newTestBackend(t)
	dst.registryPtr.Store(registry.NewWithPath(filepath.Join(t.TempDir(), "dst.jsonl")))
	dst.SetClusterBridge(&gitPeerBridge{id: gitNodeB, peerID: gitNodeA})
	bridge := &gitPeerBridge{id: gitNodeA, peerID: gitNodeB, peer: dst, srcHome: srcHome, dstHome: dstHome}
	src.SetClusterBridge(bridge)

	repo := filepath.Join(srcHome, "code", "proj")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	gitOut(t, repo, "init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "f"), []byte("1"), 0o644))
	gitOut(t, repo, "add", ".")
	gitOut(t, repo, "commit", "-qm", "one")
	require.NoError(t, src.reg().Add(registry.Entry{Root: repo, DataDir: filepath.Join(repo, ".crush")}))
	mirror := filepath.Join(dstHome, "code", "proj")
	// Session replication mirrors the workspace skeleton first.
	require.NoError(t, os.MkdirAll(filepath.Join(mirror, ".crush"), 0o755))
	src.gitSyncOnce(ctx, newGitSyncer())
	ref := "refs/remotes/crush-" + gitNodeA + "/main"
	require.Equal(t, gitOut(t, repo, "rev-parse", "main"), gitOut(t, mirror, "rev-parse", ref))

	// The peer holds a genuine snapshot of ours far ahead of the clock
	// (signed before a clock reset), and this node then loses its state.
	future := time.Now().Add(24 * time.Hour).UnixMilli()
	up, err := gitsync.Build(ctx, repo, mustRefresh(t, ctx, src, bridge, repo, future), gitNodeA, nil)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, gitsync.Encode(&buf, up))
	up.Close()
	bridge.asPeer(func() {
		_, err = dst.GitSyncReceive(ctx, gitNodeA, GitSyncSendRequest{Root: repo, HomeRel: "code/proj"}, &buf)
	})
	require.NoError(t, err)
	st, err := gitsync.Load(ctx, mirror)
	require.NoError(t, err)
	held := st.Origins[gitNodeA].Version
	require.Greater(t, held, future)
	require.NoError(t, os.Remove(filepath.Join(repo, ".git", "crush-sync.json")))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "f"), []byte("2"), 0o644))
	gitOut(t, repo, "commit", "-qam", "two")

	s := newGitSyncer()
	// First pass: the new local version is below the peer's, so nothing
	// is pending for it; its summary exposes that and this node re-signs
	// above it. The second pass sends the new snapshot.
	src.gitSyncOnce(ctx, s)
	require.NotEqual(t, gitOut(t, repo, "rev-parse", "main"), gitOut(t, mirror, "rev-parse", ref), "the peer ignored the lower version")
	src.gitSyncOnce(ctx, s)
	require.Equal(t, gitOut(t, repo, "rev-parse", "main"), gitOut(t, mirror, "rev-parse", ref))
	st, err = gitsync.Load(ctx, mirror)
	require.NoError(t, err)
	require.Greater(t, st.Origins[gitNodeA].Version, held)
}

// mustRefresh signs root's branches at a version above atLeast.
func mustRefresh(t *testing.T, ctx context.Context, b *Backend, gb GitSyncBridge, root string, atLeast int64) gitsync.State {
	t.Helper()
	st, _, err := gitsync.Refresh(ctx, root, b.clusterBridge().NodeID(), gitSyncRepoKey(root, gitSyncHomeRel(root)), gb.SignGitSnapshot, atLeast)
	require.NoError(t, err)
	return st
}

// countingBridge refuses every update as invalid and counts the sends.
type countingBridge struct {
	*gitPeerBridge
	sends int
}

func (c *countingBridge) GitSyncSend(context.Context, string, GitSyncSendRequest, io.Reader) (proto.GitSyncSendResponse, error) {
	c.sends++
	return proto.GitSyncSendResponse{}, gitsync.ErrInvalidSnapshot
}

func (c *countingBridge) GitSyncSummary(context.Context, string, proto.GitSyncSummaryRequest) (proto.GitSyncSummaryResponse, error) {
	return proto.GitSyncSummaryResponse{Repos: map[string]proto.GitSyncRepoState{}}, nil
}

func TestGitSyncDoesNotResendRefusedVersion(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	ctx := t.Context()
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	orig := transferHome
	transferHome = func() string { return home }
	t.Cleanup(func() { transferHome = orig })

	b, _ := newTestBackend(t)
	b.registryPtr.Store(registry.NewWithPath(filepath.Join(t.TempDir(), "r.jsonl")))
	repo := filepath.Join(home, "code", "proj")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	gitOut(t, repo, "init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "f"), []byte("1"), 0o644))
	gitOut(t, repo, "add", ".")
	gitOut(t, repo, "commit", "-qm", "one")
	require.NoError(t, b.reg().Add(registry.Entry{Root: repo, DataDir: filepath.Join(repo, ".crush")}))

	cb := &countingBridge{gitPeerBridge: &gitPeerBridge{id: gitNodeA, peerID: gitNodeB}}
	s := newGitSyncer()
	// The peer reports the repository present but holding nothing, so
	// this node's snapshot is pending; the peer refuses it every time.
	resp := func() proto.GitSyncSummaryResponse {
		return proto.GitSyncSummaryResponse{Repos: map[string]proto.GitSyncRepoState{repo: {Status: proto.GitSyncPresent}}}
	}
	present := &presentBridge{countingBridge: cb, resp: resp}
	b.SetClusterBridge(present)
	for range 5 {
		b.gitSyncOnce(ctx, s)
	}
	require.Equal(t, 1, cb.sends, "a refused version is sent once")

	require.NoError(t, os.WriteFile(filepath.Join(repo, "f"), []byte("2"), 0o644))
	gitOut(t, repo, "commit", "-qam", "two")
	b.gitSyncOnce(ctx, s)
	require.Equal(t, 2, cb.sends, "a new version is offered again")
}

type presentBridge struct {
	*countingBridge
	resp func() proto.GitSyncSummaryResponse
}

func (p *presentBridge) GitSyncSummary(context.Context, string, proto.GitSyncSummaryRequest) (proto.GitSyncSummaryResponse, error) {
	return p.resp(), nil
}

func TestGitSyncRepoKeyMatchesThroughSymlinkedHome(t *testing.T) {
	real, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	link := filepath.Join(t.TempDir(), "home")
	require.NoError(t, os.Symlink(real, link))
	orig := transferHome
	t.Cleanup(func() { transferHome = orig })

	proj := filepath.Join(real, "code", "proj")
	require.NoError(t, os.MkdirAll(proj, 0o755))
	// The sender's home is reached through a symlink; the receiver uses
	// the resolved path. Both must name the repository the same way.
	transferHome = func() string { return link }
	senderKey := gitSyncRepoKey(filepath.Join(link, "code", "proj"), gitSyncHomeRel(filepath.Join(link, "code", "proj")))
	transferHome = func() string { return real }
	receiverKey := gitSyncRepoKey(proj, gitSyncHomeRel(proj))
	require.Equal(t, "~/code/proj", senderKey)
	require.Equal(t, senderKey, receiverKey)
}

package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/taigrr/crush/internal/gitsync"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/registry"
	"github.com/taigrr/crush/internal/transfer"
)

// GitSyncBridge is the part of [ClusterBridge] that syncs git branches.
type GitSyncBridge interface {
	GitSyncSummary(ctx context.Context, nodeID string, req proto.GitSyncSummaryRequest) (proto.GitSyncSummaryResponse, error)
	GitSyncSend(ctx context.Context, nodeID string, req GitSyncSendRequest, body io.Reader) (proto.GitSyncSendResponse, error)
	// SignGitSnapshot signs payload with this node's key.
	SignGitSnapshot(payload []byte) []byte
	// VerifyGitSnapshot reports whether sig is the member origin's
	// signature over payload, under the key in its member record.
	VerifyGitSnapshot(origin string, payload, sig []byte) bool
}

// GitSyncSendRequest describes a branch update streamed to a peer.
type GitSyncSendRequest struct {
	// Root is the sender's path; HomeRel is it relative to the sender's
	// home, mapped under the receiver's home (see [proto.GitSyncRoot]).
	Root    string
	HomeRel string
	// Bootstrap asks the peer to create the repository when it has none,
	// checking out Branch and using OriginURL as its "origin" remote.
	Bootstrap bool
	Branch    string
	OriginURL string
}

// ErrGitSyncConflict is returned when a root holds something that git
// sync must not touch, or is a path this node does not sync.
var ErrGitSyncConflict = errors.New("destination is not a git checkout git sync can update")

// ErrGitSyncUnauthenticated is returned when a branch update does not
// come from an authenticated cluster member.
var ErrGitSyncUnauthenticated = errors.New("git sync updates must come from a cluster member")

const (
	// gitSyncInterval is how often local branches are checked for
	// changes. A check is a for-each-ref per repository; peers are only
	// contacted when something is pending for them.
	gitSyncInterval = 30 * time.Second
	// gitSyncRecheck bounds how long a peer's cached summary is trusted,
	// so a peer that lost a repository is noticed.
	gitSyncRecheck = 30 * time.Minute
	// gitSyncTimeout bounds one exchange with one peer. Peers are synced
	// in parallel, so a stalled one delays nobody else.
	gitSyncTimeout = 10 * time.Minute
	// GitSyncMaxUpdate bounds one received update (header and bundle).
	GitSyncMaxUpdate = 8 << 30
	// GitSyncMaxRoots bounds the roots one summary request may ask about.
	GitSyncMaxRoots = 4096
)

// gitPeerView is this node's cached knowledge of one peer.
type gitPeerView struct {
	fetched time.Time
	repos   map[string]proto.GitSyncRepoState
	// refused records, per root and origin, the snapshot version a peer
	// permanently rejected; it is not offered again until the local
	// version changes.
	refused map[gitRefusal]int64
	// retryAt delays the next attempt after a transient failure, with
	// failures counting the consecutive ones for the backoff.
	retryAt  time.Time
	failures int
}

type gitRefusal struct{ root, origin string }

// gitSyncPermanent reports whether err means the peer will refuse this
// exact update again, so resending it is pointless. A bundle the peer
// could not store ([gitsync.ErrBadBundle]) is not permanent: it covers
// local trouble on the peer such as a full disk, so it is retried with
// backoff instead.
func gitSyncPermanent(err error) bool {
	return errors.Is(err, gitsync.ErrInvalidSnapshot) || errors.Is(err, gitsync.ErrTooLarge) ||
		errors.Is(err, ErrGitSyncConflict)
}

// gitSyncBackoff is the wait after n consecutive transient failures:
// one interval doubling per failure, capped at the recheck period.
func gitSyncBackoff(n int) time.Duration {
	d := gitSyncInterval
	for range min(n, 8) {
		d *= 2
	}
	return min(d, gitSyncRecheck)
}

// gitSyncer runs the background branch sync. Each peer's view is only
// touched by that peer's goroutine during a pass; mu guards the maps.
type gitSyncer struct {
	mu    sync.Mutex
	peers map[string]*gitPeerView
	// selfSeen is, per root, the highest version of this node's own
	// snapshot any peer reports holding. A new snapshot is always newer,
	// even after the local state file was lost or the clock went back.
	selfSeen map[string]int64
}

func newGitSyncer() *gitSyncer {
	return &gitSyncer{peers: map[string]*gitPeerView{}, selfSeen: map[string]int64{}}
}

func (s *gitSyncer) peer(node string) *gitPeerView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peers[node]
}

func (s *gitSyncer) setPeer(node string, v *gitPeerView) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v == nil {
		delete(s.peers, node)
		return
	}
	s.peers[node] = v
}

func (s *gitSyncer) seeSelf(root string, version int64) bool {
	version = gitsync.ClampFloor(version, time.Now())
	s.mu.Lock()
	defer s.mu.Unlock()
	if version <= s.selfSeen[root] {
		return false
	}
	s.selfSeen[root] = version
	return true
}

func (s *gitSyncer) selfFloor(root string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selfSeen[root]
}

// gitRootLocks serializes incoming updates per resolved destination
// root, so two peers cannot race to bootstrap the same directory (under
// any spelling of it) while unrelated roots proceed in parallel.
var gitRootLocks sync.Map

func lockGitRoot(root string) func() {
	m, _ := gitRootLocks.LoadOrStore(root, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// StartGitSync starts the background branch sync and returns a function
// that stops it and waits for it to exit. Call it after attaching the
// cluster bridge.
func (b *Backend) StartGitSync() (stop func()) {
	parent := b.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.runGitSync(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// runGitSync periodically pushes branch snapshots to reachable peers.
func (b *Backend) runGitSync(ctx context.Context) {
	s := newGitSyncer()
	timer := time.NewTimer(30*time.Second + rand.N(30*time.Second))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		b.gitSyncOnce(ctx, s)
		timer.Reset(gitSyncInterval + rand.N(gitSyncInterval/5))
	}
}

// gitSyncRoots lists the local repositories that take part in sync.
func (b *Backend) gitSyncRoots(ctx context.Context) []string {
	reg := b.registry
	if reg == nil {
		return nil
	}
	entries, err := reg.List()
	if err != nil {
		slog.Warn("Git sync could not read the workspace registry", "error", err)
		return nil
	}
	var roots []string
	for _, e := range entries {
		root := filepath.Clean(e.Root)
		if !filepath.IsAbs(root) || !servableRoot(root) || slices.Contains(roots, root) {
			continue
		}
		if gitsync.IsRepoRoot(ctx, root) {
			roots = append(roots, root)
		}
	}
	slices.Sort(roots)
	return roots
}

// gitSyncRepoKey names root's repository the same way on every node: its
// path relative to the home directory, or its absolute path outside it.
// Snapshots are signed over it, so one cannot be replayed into another
// repository.
func gitSyncRepoKey(root, homeRel string) string {
	if homeRel != "" {
		return "~/" + filepath.ToSlash(homeRel)
	}
	return filepath.ToSlash(root)
}

// refreshRoot records this node's branches of root, signed, never at a
// version below what peers report holding.
func (b *Backend) refreshRoot(ctx context.Context, gb GitSyncBridge, s *gitSyncer, self, root string) (gitsync.State, error) {
	st, _, err := gitsync.Refresh(ctx, root, self, gitSyncRepoKey(root, gitSyncHomeRel(root)), gb.SignGitSnapshot, s.selfFloor(root))
	return st, err
}

func (b *Backend) gitSyncOnce(ctx context.Context, s *gitSyncer) {
	cb := b.clusterBridge()
	if cb == nil {
		return
	}
	gb, ok := cb.(GitSyncBridge)
	if !ok {
		return
	}
	self := cb.NodeID()
	states := map[string]gitsync.State{}
	for _, root := range b.gitSyncRoots(ctx) {
		st, err := b.refreshRoot(ctx, gb, s, self, root)
		if err != nil {
			slog.Debug("Git sync could not read branches", "root", root, "error", err)
			continue
		}
		if len(st.Origins) > 0 {
			states[root] = st
		}
	}
	reachable := cb.RemoteOverviews(ctx).Reachable
	s.mu.Lock()
	for node := range s.peers {
		if !reachable[node] {
			delete(s.peers, node)
		}
	}
	s.mu.Unlock()
	if len(states) == 0 {
		return
	}
	roots := slices.Sorted(maps.Keys(states))
	var wg sync.WaitGroup
	for _, node := range slices.Sorted(maps.Keys(reachable)) {
		if node == self {
			continue
		}
		wg.Go(func() {
			pctx, cancel := context.WithTimeout(ctx, gitSyncTimeout)
			defer cancel()
			b.gitSyncPeer(pctx, gb, s, self, node, roots, states)
		})
	}
	wg.Wait()
}

// gitSyncPeer brings node up to date with every root in states. The
// peer is asked for its summary only when the cached one is missing,
// old, or suggests something is pending, so an idle cluster exchanges
// nothing. states is shared between peers and only read here.
func (b *Backend) gitSyncPeer(ctx context.Context, gb GitSyncBridge, s *gitSyncer, self, node string, roots []string, states map[string]gitsync.State) {
	view := s.peer(node)
	if view != nil && time.Now().Before(view.retryAt) {
		return
	}
	needs := func(v *gitPeerView) bool {
		if v == nil || time.Since(v.fetched) > gitSyncRecheck {
			return true
		}
		for _, root := range roots {
			rs, ok := v.repos[root]
			if !ok {
				return true
			}
			st := states[root]
			_, mine := st.Origins[self]
			if rs.Status == proto.GitSyncMissing && mine && v.refused[gitRefusal{root, self}] != st.Origins[self].Version {
				return true
			}
			if rs.Status != proto.GitSyncPresent {
				continue
			}
			for _, origin := range gitsync.Pending(st, node, rs.Versions) {
				if v.refused[gitRefusal{root, origin}] != st.Origins[origin].Version {
					return true
				}
			}
		}
		return false
	}
	if !needs(view) {
		return
	}
	refused := map[gitRefusal]int64{}
	failures := 0
	if view != nil {
		maps.Copy(refused, view.refused)
		failures = view.failures
	}
	req := proto.GitSyncSummaryRequest{}
	for _, root := range roots {
		req.Roots = append(req.Roots, proto.GitSyncRoot{Root: root, HomeRel: gitSyncHomeRel(root)})
	}
	resp, err := gb.GitSyncSummary(ctx, node, req)
	if err != nil {
		failures++
		s.setPeer(node, &gitPeerView{refused: refused, failures: failures, retryAt: time.Now().Add(gitSyncBackoff(failures))})
		slog.Debug("Git sync summary failed", "node", node, "error", err)
		return
	}
	view = &gitPeerView{fetched: time.Now(), repos: map[string]proto.GitSyncRepoState{}, refused: refused}
	maps.Copy(view.repos, resp.Repos)
	transient := false
	defer func() {
		if transient {
			view.failures = failures + 1
			view.retryAt = time.Now().Add(gitSyncBackoff(view.failures))
			view.fetched = time.Time{}
		}
		s.setPeer(node, view)
	}()
	// fail records a send error: a permanent refusal is remembered for
	// this exact version, anything else backs the peer off.
	fail := func(root, origin string, version int64, err error) {
		if gitSyncPermanent(err) {
			view.refused[gitRefusal{root, origin}] = version
			slog.Warn("Git sync update refused; not resending this version", "root", root, "node", node, "origin", origin, "error", err)
			return
		}
		transient = true
		slog.Debug("Git sync update failed", "root", root, "node", node, "origin", origin, "error", err)
	}
	for _, root := range roots {
		if ctx.Err() != nil {
			return
		}
		rs, ok := view.repos[root]
		if !ok {
			rs = proto.GitSyncRepoState{Status: proto.GitSyncUnsupported}
		}
		st := states[root]
		if mine, ok := st.Origins[self]; ok && rs.Versions[self] > mine.Version && s.seeSelf(root, rs.Versions[self]) {
			// The peer holds a snapshot of ours newer than the local one:
			// the state file was lost or the clock went back.
			// Re-sign above it; the next pass sends it.
			slog.Warn("Git sync found a newer snapshot of this node on a peer; re-signing", "root", root, "node", node)
			if _, err := b.refreshRoot(ctx, gb, s, self, root); err != nil {
				slog.Debug("Git sync could not re-sign branches", "root", root, "error", err)
			}
			view.fetched = time.Time{}
			continue
		}
		switch rs.Status {
		case proto.GitSyncMissing:
			mine, ok := st.Origins[self]
			if !ok || view.refused[gitRefusal{root, self}] == mine.Version {
				continue
			}
			req := GitSyncSendRequest{Root: root, HomeRel: gitSyncHomeRel(root), Bootstrap: true, Branch: gitsync.Branch(ctx, root), OriginURL: gitsync.OriginURL(ctx, root)}
			res, err := b.gitSyncSend(ctx, gb, node, req, st, self, nil)
			if err != nil {
				fail(root, self, mine.Version, err)
				continue
			}
			if res.Applied {
				slog.Info("Git sync bootstrapped repository", "root", root, "node", node)
			}
			rs = proto.GitSyncRepoState{Status: proto.GitSyncPresent, Versions: gitsync.Summary{self: mine.Version}}
			view.repos[root] = rs
			fallthrough
		case proto.GitSyncPresent:
			versions := map[string]int64{}
			maps.Copy(versions, rs.Versions)
			for _, origin := range gitsync.Pending(st, node, versions) {
				version := st.Origins[origin].Version
				if view.refused[gitRefusal{root, origin}] == version {
					continue
				}
				exclude := gitsync.Exclude(st, versions)
				_, err := b.gitSyncSend(ctx, gb, node, GitSyncSendRequest{Root: root, HomeRel: gitSyncHomeRel(root)}, st, origin, exclude)
				if err != nil {
					fail(root, origin, version, err)
					if !gitSyncPermanent(err) {
						break
					}
					continue
				}
				versions[origin] = version
			}
			view.repos[root] = proto.GitSyncRepoState{Status: proto.GitSyncPresent, Versions: versions}
		}
	}
	if !transient {
		view.failures = 0
	}
}

// gitSyncHomeRel returns root relative to this node's home, comparing
// paths with every symlink resolved on both sides, or "" when root is
// not inside home. Sender and receiver both use it, so the repository
// key they sign and check is the same even when a home directory is
// reached through a symlink (/var -> /private/var on macOS, an
// automounted /home).
func gitSyncHomeRel(root string) string {
	resolved, ok := resolveRoot(root)
	if !ok {
		return ""
	}
	rel, ok := homeRelOf(resolved)
	if !ok {
		return ""
	}
	return filepath.ToSlash(rel)
}

// gitSyncDestRoot maps a sender's root to this node's path for it.
func gitSyncDestRoot(root, homeRel string) string {
	return filepath.Clean(transfer.DestRoot(root, homeRel, transferHome()))
}

// gitSyncSend streams origin's snapshot of root to node, retrying with a
// full bundle when the peer lacks objects the delta assumed.
func (b *Backend) gitSyncSend(ctx context.Context, gb GitSyncBridge, node string, req GitSyncSendRequest, st gitsync.State, origin string, exclude []string) (proto.GitSyncSendResponse, error) {
	send := func(exclude []string) (proto.GitSyncSendResponse, error) {
		up, err := gitsync.Build(ctx, req.Root, st, origin, exclude)
		if err != nil {
			return proto.GitSyncSendResponse{}, err
		}
		defer up.Close()
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(gitsync.Encode(pw, up)) }()
		res, err := gb.GitSyncSend(ctx, node, req, pr)
		_ = pr.Close()
		return res, err
	}
	res, err := send(exclude)
	if errors.Is(err, gitsync.ErrMissingObjects) && exclude != nil {
		res, err = send(nil)
	}
	return res, err
}

// gitSyncKeep lists the top-level entries a bootstrap may find at root:
// the Crush data directory session replication creates.
func (b *Backend) gitSyncKeep(root string) []string {
	keep := []string{".crush"}
	if reg := b.registry; reg != nil {
		if entries, err := reg.List(); err == nil {
			for _, e := range entries {
				if filepath.Clean(e.Root) != root {
					continue
				}
				if rel, ok := dataDirRel(root, e.DataDir); ok && filepath.Dir(filepath.FromSlash(rel)) == "." {
					keep = append(keep, rel)
				}
			}
		}
	}
	return keep
}

// resolveRoot resolves every symlink in root, including in ancestors
// that exist when root itself does not yet, so checks run on the path
// git would really touch.
func resolveRoot(root string) (string, bool) {
	dir, rest := filepath.Clean(root), ""
	for {
		if _, err := os.Lstat(dir); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false
	}
	return filepath.Join(real, rest), true
}

// homeRelOf returns resolved (already free of symlinks) relative to this
// node's resolved home, or false when it is not strictly inside it.
func homeRelOf(resolved string) (string, bool) {
	home := transferHome()
	if home == "" {
		return "", false
	}
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(realHome, resolved)
	if err != nil || rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// visibleProject reports whether a path relative to home names a
// project: no component is hidden, so peers can never write into
// dotfile locations such as ~/.config/autostart or ~/.ssh.
func visibleProject(rel string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		if part == "" || strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

// registered reports whether root is a workspace this node knows.
func (b *Backend) registered(roots ...string) bool {
	if b.registry == nil {
		return false
	}
	entries, err := b.registry.List()
	if err != nil {
		return false
	}
	return slices.ContainsFunc(entries, func(e registry.Entry) bool {
		return slices.Contains(roots, filepath.Clean(e.Root))
	})
}

// gitSyncTarget is where a peer's root lands on this node.
type gitSyncTarget struct {
	// root is the resolved path; every operation uses it.
	root string
	// writable: a peer may update branch refs in a repository here.
	writable bool
	// bootstrappable: a peer may create a repository here, once it is
	// empty apart from the workspace skeleton.
	bootstrappable bool
}

// gitSyncTargetFor maps a sender's root to this node and decides what a
// peer may do there. A peer may update refs in a visible project under
// this node's home or in a workspace registered here, and may only
// create a repository where session replication already mirrored the
// workspace (its directory and data directory exist) or that is
// registered. Symlinks are resolved first, so none can lead outside home.
func (b *Backend) gitSyncTargetFor(root, homeRel string) gitSyncTarget {
	mapped := gitSyncDestRoot(root, homeRel)
	if !filepath.IsAbs(mapped) || !servableRoot(mapped) {
		return gitSyncTarget{}
	}
	resolved, ok := resolveRoot(mapped)
	if !ok || !servableRoot(resolved) {
		return gitSyncTarget{}
	}
	t := gitSyncTarget{root: resolved}
	isReg := b.registered(mapped, resolved)
	rel, inHome := homeRelOf(resolved)
	project := inHome && visibleProject(rel)
	t.writable = project || isReg
	if !t.writable {
		return t
	}
	mirrored := false
	for _, keep := range b.gitSyncKeep(resolved) {
		if fi, err := os.Stat(filepath.Join(resolved, keep)); err == nil && fi.IsDir() {
			mirrored = true
		}
	}
	t.bootstrappable = isReg || (project && mirrored)
	return t
}

// GitSyncSummary reports, for each root, whether this node holds a
// checkout that takes branch updates and which versions it has.
func (b *Backend) GitSyncSummary(ctx context.Context, req proto.GitSyncSummaryRequest) proto.GitSyncSummaryResponse {
	out := proto.GitSyncSummaryResponse{Repos: map[string]proto.GitSyncRepoState{}}
	for i, r := range req.Roots {
		if i >= GitSyncMaxRoots {
			break
		}
		target := b.gitSyncTargetFor(r.Root, r.HomeRel)
		root := target.root
		state := proto.GitSyncRepoState{Status: proto.GitSyncUnsupported}
		switch {
		case !target.writable:
		case gitsync.IsRepoRoot(ctx, root):
			if st, err := gitsync.Load(ctx, root); err == nil {
				state = proto.GitSyncRepoState{Status: proto.GitSyncPresent, Versions: gitsync.SummaryOf(st)}
			}
		case target.bootstrappable && gitsync.CanBootstrap(ctx, root, b.gitSyncKeep(root)...):
			state.Status = proto.GitSyncMissing
		}
		out.Repos[r.Root] = state
	}
	return out
}

// GitSyncReceive applies a branch update streamed by the cluster member
// from, which the caller must have authenticated (see
// [cluster.CallerMember]), creating the repository first when req asks
// for a bootstrap and the root has none. The snapshot itself must be
// signed by its origin, so a relaying member cannot forge one.
func (b *Backend) GitSyncReceive(ctx context.Context, from string, req GitSyncSendRequest, r io.Reader) (proto.GitSyncSendResponse, error) {
	if from == "" {
		return proto.GitSyncSendResponse{}, ErrGitSyncUnauthenticated
	}
	target := b.gitSyncTargetFor(req.Root, req.HomeRel)
	if !target.writable {
		return proto.GitSyncSendResponse{}, ErrGitSyncConflict
	}
	root := target.root
	cb := b.clusterBridge()
	gb, ok := cb.(GitSyncBridge)
	if cb == nil || !ok {
		return proto.GitSyncSendResponse{}, ErrNoCluster
	}
	self := cb.NodeID()
	up, err := gitsync.Decode(r, GitSyncMaxUpdate)
	if err != nil {
		return proto.GitSyncSendResponse{}, err
	}
	defer up.Close()
	if up.Origin == self {
		return proto.GitSyncSendResponse{}, errors.New("refusing a snapshot of this node's own branches")
	}
	if req.Bootstrap && up.Origin != from {
		return proto.GitSyncSendResponse{}, errors.New("a bootstrap must carry the sender's own branches")
	}
	// The repository key comes from this node's own mapping of root, with
	// symlinks resolved the same way the sender resolves its own, so a
	// snapshot signed for another repository never matches.
	repo := gitSyncRepoKey(root, gitSyncHomeRel(root))
	defer lockGitRoot(root)()
	if gitsync.IsRepoRoot(ctx, root) {
		ok, err := gitsync.Apply(ctx, root, self, repo, up, gb.VerifyGitSnapshot)
		return proto.GitSyncSendResponse{Applied: ok}, err
	}
	keep := b.gitSyncKeep(root)
	if !req.Bootstrap || !target.bootstrappable || !gitsync.CanBootstrap(ctx, root, keep...) {
		return proto.GitSyncSendResponse{}, ErrGitSyncConflict
	}
	if err := gitsync.Bootstrap(ctx, root, self, repo, up, gb.VerifyGitSnapshot, req.Branch, req.OriginURL, keep...); err != nil {
		return proto.GitSyncSendResponse{}, fmt.Errorf("bootstrap %s: %w", root, err)
	}
	if reg := b.registry; reg != nil {
		dataDir := filepath.Join(root, ".crush")
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			slog.Warn("Failed to create data directory for synced repository", "root", root, "error", err)
		}
		if err := reg.Add(registry.Entry{Root: root, DataDir: dataDir}); err != nil {
			slog.Warn("Failed to register synced repository", "root", root, "error", err)
		}
	}
	slog.Info("Git sync created repository", "root", root, "from", from)
	return proto.GitSyncSendResponse{Applied: true, Bootstrapped: true}, nil
}

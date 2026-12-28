// Package gitsync keeps the branches of a git repository in sync across
// cluster nodes without touching any working tree.
//
// Every node owns its own branches (refs/heads/*). Peers hold a copy of
// them under refs/remotes/crush-<node>/*, which only updates from the
// owner's snapshots ever write. Each owner stamps its snapshots with a
// version only it can advance, so updates can be relayed through any
// node: a receiver applies a snapshot only when it is newer than the one
// it holds. The outcome is the same whatever the relay order, and an
// update never bounces back.
package gitsync

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// RemotePrefix is the ref namespace holding another node's branches.
const RemotePrefix = "refs/remotes/crush-"

const stateFile = "crush-sync.json"

// ErrBadBundle is returned by [Apply] when a bundle is damaged or could
// not be stored (for example, the disk is full).
var ErrBadBundle = errors.New("bundle could not be applied")

// ErrStateReset is returned once when a repository's sync state file
// was unreadable; the file is set aside and the next call starts fresh.
var ErrStateReset = errors.New("git sync state was reset")

// ErrMissingObjects is returned by [Apply] when the bundle did not carry
// every object the snapshot needs; the sender should retry with a full
// bundle.
var ErrMissingObjects = errors.New("bundle is missing objects")

// Snapshot is the full set of one origin's branches at a version,
// signed by the origin over the repository it belongs to.
type Snapshot struct {
	Version int64             `json:"version"`
	Heads   map[string]string `json:"heads"`
	// Repo identifies the repository the snapshot was signed for (its
	// root relative to the owner's home, or its absolute root), so a
	// signed snapshot cannot be replayed into another repository.
	Repo string `json:"repo"`
	Sig  []byte `json:"sig"`
}

// Signer signs a snapshot payload with this node's key.
type Signer func(payload []byte) []byte

// Verifier reports whether sig is origin's signature over payload.
type Verifier func(origin string, payload, sig []byte) bool

// ErrInvalidSnapshot is returned by [Apply] for an update whose origin,
// branch names, object IDs, repository, or signature are not valid.
var ErrInvalidSnapshot = errors.New("invalid branch snapshot")

// payload is the byte string an origin signs for snap. Every field is
// validated to hold no separators before it is signed or checked.
func payload(origin string, snap Snapshot) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "crush-gitsync-v1\n%s\n%s\n%d\n", origin, snap.Repo, snap.Version)
	for _, name := range slices.Sorted(maps.Keys(snap.Heads)) {
		fmt.Fprintf(&b, "%s %s\n", name, snap.Heads[name])
	}
	return b.Bytes()
}

// validSnapshot checks every field an update carries from the network.
func validSnapshot(origin string, snap Snapshot) bool {
	if !ValidOrigin(origin) || snap.Version <= 0 || snap.Repo == "" || strings.ContainsAny(snap.Repo, "\x00\n\r") {
		return false
	}
	for name, sha := range snap.Heads {
		if !ValidBranch(name) || !validSHA(sha) {
			return false
		}
	}
	return true
}

// State is what a repository holds: its own snapshot and the newest
// snapshot of every other origin it has received.
type State struct {
	Self        string              `json:"self"`
	Fingerprint string              `json:"fingerprint"`
	Origins     map[string]Snapshot `json:"origins"`
}

// Summary maps each origin to the snapshot version held.
type Summary map[string]int64

// Update carries one origin's snapshot and the objects a receiver needs.
// BundlePath is empty when the receiver already has every object; it
// names a local file and never travels in the header.
type Update struct {
	Origin     string   `json:"origin"`
	Snapshot   Snapshot `json:"snapshot"`
	BundlePath string   `json:"-"`
}

// Close removes the update's bundle file.
func (u Update) Close() {
	if u.BundlePath != "" {
		_ = os.Remove(u.BundlePath)
	}
}

// ValidOrigin reports whether id is a node ID (a lowercase UUID).
func ValidOrigin(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range id {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}

func validSHA(sha string) bool {
	if len(sha) != 40 && len(sha) != 64 {
		return false
	}
	for _, c := range sha {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ValidBranch reports whether name is a branch name (the part after
// refs/heads/) that git accepts, under the rules of
// git-check-ref-format. Anything else is refused, so a name can never
// smuggle extra commands or options into a git invocation.
func ValidBranch(name string) bool {
	if name == "" || name == "@" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") ||
		strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") {
		return false
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f || strings.ContainsRune(" ~^:?*[\\", c) {
			return false
		}
	}
	for part := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

var locks sync.Map

func lockRepo(dir string) func() {
	m, _ := locks.LoadOrStore(dir, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func run(ctx context.Context, root string, stdin []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// IsRepoRoot reports whether root is the top level of a non-shallow,
// non-bare main git checkout. Directories inside a repository, such as
// a workspace opened in a subdirectory, and linked worktrees (which
// share the main checkout's refs) do not count.
func IsRepoRoot(ctx context.Context, root string) bool {
	top, err := run(ctx, root, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return false
	}
	want, err1 := filepath.EvalSymlinks(root)
	got, err2 := filepath.EvalSymlinks(top)
	if err1 != nil || err2 != nil || filepath.Clean(want) != filepath.Clean(got) {
		return false
	}
	shallow, err := run(ctx, root, nil, "rev-parse", "--is-shallow-repository")
	if err != nil || shallow != "false" {
		return false
	}
	dirs, err := run(ctx, root, nil, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	gitDir, common, ok := strings.Cut(dirs, "\n")
	return err == nil && ok && filepath.Clean(gitDir) == filepath.Clean(common)
}

func commonDir(ctx context.Context, root string) (string, error) {
	dir, err := run(ctx, root, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	return dir, nil
}

func listRefs(ctx context.Context, root, prefix string) (map[string]string, error) {
	out, err := run(ctx, root, nil, "for-each-ref", "--format=%(objectname) %(refname)", prefix)
	if err != nil {
		return nil, err
	}
	heads := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		sha, ref, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		name := strings.TrimPrefix(ref, prefix)
		if ValidBranch(name) && validSHA(sha) {
			heads[name] = sha
		}
	}
	return heads, nil
}

func fingerprint(heads map[string]string) string {
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(heads)) {
		fmt.Fprintf(h, "%s %s\n", name, heads[name])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func loadState(dir string) (State, error) {
	var st State
	data, err := os.ReadFile(filepath.Join(dir, stateFile))
	if errors.Is(err, os.ErrNotExist) {
		return State{Origins: map[string]Snapshot{}}, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(data, &st); err != nil {
		// Keep the damaged file for inspection instead of silently
		// starting over; versions are then rebuilt from peers.
		bad := filepath.Join(dir, stateFile+".corrupt")
		_ = os.Rename(filepath.Join(dir, stateFile), bad)
		return State{}, fmt.Errorf("%w: %s was unreadable and moved to %s", ErrStateReset, stateFile, bad)
	}
	if st.Origins == nil {
		st.Origins = map[string]Snapshot{}
	}
	return st, nil
}

func saveState(dir string, st State) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, stateFile+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, stateFile))
}

// Refresh records self's current branches, advancing and re-signing
// its snapshot when they changed (or when repo or the signature is
// missing), and returns the repository's state. A new version is above
// both the previous one and atLeast, which callers set from what peers
// report holding, so a lost state file or a clock behind the old
// version never yields a version peers already hold.
func Refresh(ctx context.Context, root, self, repo string, sign Signer, atLeast int64) (State, bool, error) {
	if !ValidOrigin(self) {
		return State{}, false, fmt.Errorf("invalid node id %q", self)
	}
	dir, err := commonDir(ctx, root)
	if err != nil {
		return State{}, false, err
	}
	defer lockRepo(dir)()
	st, err := loadState(dir)
	if errors.Is(err, ErrStateReset) {
		st, err = State{Origins: map[string]Snapshot{}}, nil
	}
	if err != nil {
		return State{}, false, err
	}
	heads, err := listRefs(ctx, root, "refs/heads/")
	if err != nil {
		return State{}, false, err
	}
	fp := fingerprint(heads)
	cur, ok := st.Origins[self]
	atLeast = ClampFloor(atLeast, time.Now())
	fresh := ok && st.Self == self && st.Fingerprint == fp && cur.Repo == repo && len(cur.Sig) > 0 && cur.Version > atLeast
	if fresh || (!ok && len(heads) == 0) {
		return st, false, nil
	}
	st.Self, st.Fingerprint = self, fp
	snap := Snapshot{Version: max(cur.Version+1, atLeast+1, time.Now().UnixMilli()), Heads: heads, Repo: repo}
	snap.Sig = sign(payload(self, snap))
	st.Origins[self] = snap
	return st, true, saveState(dir, st)
}

// maxFloorAhead bounds how far a version floor learned from peers may
// sit ahead of this node's clock. Peers' summaries are not signed, so a
// larger value is ignored rather than trusted: a lying peer can then
// delay a recovery by at most this much clock time, never stall it.
const maxFloorAhead = 7 * 24 * time.Hour

// ClampFloor bounds a version floor reported by peers: negative values
// become 0, and values more than maxFloorAhead past now are ignored.
func ClampFloor(atLeast int64, now time.Time) int64 {
	if atLeast <= 0 || atLeast > now.Add(maxFloorAhead).UnixMilli() {
		return 0
	}
	return atLeast
}

// SummaryOf returns the versions held in st.
func SummaryOf(st State) Summary {
	s := Summary{}
	for origin, snap := range st.Origins {
		s[origin] = snap.Version
	}
	return s
}

// Pending lists the origins in st that peer is behind on, never
// including peer itself.
func Pending(st State, peer string, peerHas Summary) []string {
	var out []string
	for origin, snap := range st.Origins {
		if origin != peer && snap.Version > peerHas[origin] {
			out = append(out, origin)
		}
	}
	slices.Sort(out)
	return out
}

func refPrefix(st State, origin string) string {
	if origin == st.Self {
		return "refs/heads/"
	}
	return RemotePrefix + origin + "/"
}

// Build creates the update for origin. Commits reachable from exclude
// (tips the receiver is known to hold) are left out of the bundle when
// this repository has them; pass nil for a full bundle.
func Build(ctx context.Context, root string, st State, origin string, exclude []string) (Update, error) {
	snap, ok := st.Origins[origin]
	if !ok {
		return Update{}, fmt.Errorf("no snapshot for %s", origin)
	}
	up := Update{Origin: origin, Snapshot: snap}
	var tips []string
	for _, sha := range snap.Heads {
		tips = append(tips, sha)
	}
	if len(tips) == 0 {
		return up, nil
	}
	have := map[string]bool{}
	for _, sha := range exclude {
		if _, err := run(ctx, root, nil, "cat-file", "-e", sha+"^{commit}"); err == nil {
			have[sha] = true
		}
	}
	args := []string{"rev-list", "--count"}
	args = append(args, tips...)
	for sha := range have {
		args = append(args, "^"+sha)
	}
	count, err := run(ctx, root, nil, args...)
	if err != nil {
		return Update{}, err
	}
	if count == "0" {
		return up, nil
	}
	tmp, err := os.CreateTemp("", "crush-sync-*.bundle")
	if err != nil {
		return Update{}, err
	}
	path := tmp.Name()
	_ = tmp.Close()
	var stdin bytes.Buffer
	prefix := refPrefix(st, origin)
	for name := range snap.Heads {
		fmt.Fprintf(&stdin, "%s%s\n", prefix, name)
	}
	for sha := range have {
		fmt.Fprintf(&stdin, "^%s\n", sha)
	}
	if _, err := run(ctx, root, stdin.Bytes(), "bundle", "create", "--quiet", path, "--stdin"); err != nil {
		_ = os.Remove(path)
		return Update{}, err
	}
	up.BundlePath = path
	return up, nil
}

// Apply stores up in the repository rooted at root, whose repository
// key is repo. It returns false without changes when the snapshot is not
// newer than the one held, or when up is this node's own. The snapshot
// must be origin's signature over repo, checked with verify, and every
// branch name and object ID must be valid. refs/remotes/crush-<origin>/*
// is then made to match the snapshot exactly; no other ref, the index,
// and the working tree are never touched, and no ref is ever left
// pointing at a missing object.
func Apply(ctx context.Context, root, self, repo string, up Update, verify Verifier) (bool, error) {
	if up.Origin == self {
		return false, nil
	}
	if !validSnapshot(up.Origin, up.Snapshot) || up.Snapshot.Repo != repo {
		return false, ErrInvalidSnapshot
	}
	if verify == nil || !verify(up.Origin, payload(up.Origin, up.Snapshot), up.Snapshot.Sig) {
		return false, fmt.Errorf("%w: bad signature from %s", ErrInvalidSnapshot, up.Origin)
	}
	dir, err := commonDir(ctx, root)
	if err != nil {
		return false, err
	}
	defer lockRepo(dir)()
	st, err := loadState(dir)
	if errors.Is(err, ErrStateReset) {
		st, err = State{Origins: map[string]Snapshot{}}, nil
	}
	if err != nil {
		return false, err
	}
	if held, ok := st.Origins[up.Origin]; ok && held.Version >= up.Snapshot.Version {
		return false, nil
	}
	if up.BundlePath != "" {
		// Only a missing prerequisite means "send a full bundle". It is
		// decided from the bundle's own header, not git's (localized)
		// messages; any other failure is a damaged bundle or a local
		// problem, and is never answered with a full resend.
		prereqs, err := bundlePrerequisites(up.BundlePath)
		if err != nil {
			return false, fmt.Errorf("%w: %v", ErrBadBundle, err)
		}
		for _, sha := range prereqs {
			if _, err := run(ctx, root, nil, "cat-file", "-e", sha+"^{commit}"); err != nil {
				return false, fmt.Errorf("%w: lacks %s", ErrMissingObjects, sha)
			}
		}
		if _, err := run(ctx, root, nil, "bundle", "unbundle", "--", up.BundlePath); err != nil {
			return false, fmt.Errorf("%w: %v", ErrBadBundle, err)
		}
	}
	for _, sha := range up.Snapshot.Heads {
		if _, err := run(ctx, root, nil, "cat-file", "-e", sha+"^{commit}"); err != nil {
			return false, ErrMissingObjects
		}
	}
	prefix := RemotePrefix + up.Origin + "/"
	current, err := listAllRefs(ctx, root, prefix)
	if err != nil {
		return false, err
	}
	var dels, ups bytes.Buffer
	for _, name := range slices.Sorted(maps.Keys(current)) {
		if _, keep := up.Snapshot.Heads[name]; !keep {
			fmt.Fprintf(&dels, "delete %s%s\x00\x00", prefix, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(up.Snapshot.Heads)) {
		fmt.Fprintf(&ups, "update %s%s\x00%s\x00\x00", prefix, name, up.Snapshot.Heads[name])
	}
	tx := func(body ...[]byte) error {
		in := append([]byte("start\x00"), bytes.Join(body, nil)...)
		in = append(in, "prepare\x00commit\x00"...)
		_, err := run(ctx, root, in, "update-ref", "-z", "--stdin")
		return err
	}
	if err := tx(dels.Bytes(), ups.Bytes()); err != nil {
		// A branch renamed into a directory (foo -> foo/bar) conflicts
		// with its old ref inside one files-backend transaction; remove
		// the old refs first, then add the new ones. Any other failure is
		// returned untouched, leaving the namespace as it was.
		if dels.Len() == 0 || !isRefConflict(err) {
			return false, err
		}
		if err := tx(dels.Bytes()); err != nil {
			return false, err
		}
		if err := tx(ups.Bytes()); err != nil {
			return false, err
		}
	}
	st.Origins[up.Origin] = up.Snapshot
	return true, saveState(dir, st)
}

// isRefConflict reports whether err is git refusing a transaction over a
// directory/file conflict between ref names.
func isRefConflict(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "exists; cannot create") || (strings.Contains(msg, "cannot process") && strings.Contains(msg, "at the same time"))
}

// bundlePrerequisites reads the prerequisite commits ("-<sha>" lines)
// from the header of the git bundle at path, which ends at the first
// empty line.
func bundlePrerequisites(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	br := bufio.NewReaderSize(io.LimitReader(f, 64<<20), 64<<10)
	first, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(first, "# v") || !strings.HasSuffix(first, " git bundle\n") {
		return nil, errors.New("not a git bundle")
	}
	var prereqs []string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, errors.New("bundle header is truncated")
		}
		line = strings.TrimSuffix(line, "\n")
		if line == "" {
			return prereqs, nil
		}
		if rest, ok := strings.CutPrefix(line, "-"); ok {
			sha, _, _ := strings.Cut(rest, " ")
			if !validSHA(sha) {
				return nil, fmt.Errorf("bad prerequisite %q", sha)
			}
			prereqs = append(prereqs, sha)
		}
	}
}

// listAllRefs lists every ref under prefix by its name after the
// prefix, including names [listRefs] would skip, so stray refs in a
// synced namespace are removed rather than kept forever.
func listAllRefs(ctx context.Context, root, prefix string) (map[string]bool, error) {
	out, err := run(ctx, root, nil, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil {
		return nil, err
	}
	refs := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		if name, ok := strings.CutPrefix(line, prefix); ok && name != "" && !strings.ContainsAny(name, "\x00") {
			refs[name] = true
		}
	}
	return refs, nil
}

// Exclude returns commits a receiver whose summary is peerHas is known
// to hold: the tips of every snapshot it has at the version held here.
func Exclude(st State, peerHas Summary) []string {
	var out []string
	for o, snap := range st.Origins {
		if peerHas[o] >= snap.Version {
			for _, sha := range snap.Heads {
				out = append(out, sha)
			}
		}
	}
	return out
}

// Load returns the sync state of the repository rooted at root without
// refreshing it.
func Load(ctx context.Context, root string) (State, error) {
	dir, err := commonDir(ctx, root)
	if err != nil {
		return State{}, err
	}
	defer lockRepo(dir)()
	st, err := loadState(dir)
	if errors.Is(err, ErrStateReset) {
		return State{Origins: map[string]Snapshot{}}, nil
	}
	return st, err
}

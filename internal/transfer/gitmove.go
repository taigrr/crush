package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// PlanGit moves a git work tree through git itself: the destination
// fetches (or clones) from the shared remote, the sender bundles only the
// commits the destination still lacks, and only files that differ from
// the source HEAD (modified, untracked) travel as tree entries.
const PlanGit Plan = "git"

const (
	gitBundleName = "git/move.bundle"
	// gitFetchBudget bounds the destination's preflight fetch; a slow or
	// unreachable remote only means more objects travel in the bundle.
	gitFetchBudget = 30 * time.Second
	// gitRemoteBudget bounds the reachability probe of a fresh clone.
	gitRemoteBudget = 15 * time.Second
	// maxGitHaves keeps the preflight answer small; a commit left off
	// the list only means its objects may travel again.
	maxGitHaves = 5000
)

// GitMove describes how the receiver reconstructs the repository.
type GitMove struct {
	// Clone is set when the destination has no checkout: it clones
	// Remote and then applies the bundle and files.
	Clone  bool   `json:"clone,omitempty"`
	Remote string `json:"remote,omitempty"`
	// Head is the commit to check out; Branch is the branch HEAD points
	// at on the source ("HEAD" or empty when detached).
	Head   string `json:"head"`
	Branch string `json:"branch,omitempty"`
	// Refs are the source's local branches (full ref name to commit).
	Refs map[string]string `json:"refs,omitempty"`
	// Deleted lists tracked paths removed from the source work tree.
	Deleted []string `json:"deleted,omitempty"`
	// Bundle reports whether a git bundle entry precedes the tree.
	Bundle bool `json:"bundle,omitempty"`
}

// gitCmd runs git in dir without ever prompting for credentials.
func gitCmd(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	// Repository hooks and fsmonitor never run on Crush's behalf.
	base := []string{"-C", dir, "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS=true")
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func splitZ(out []byte) []string {
	var list []string
	for p := range bytes.SplitSeq(out, []byte{0}) {
		if len(p) > 0 {
			list = append(list, string(p))
		}
	}
	return list
}

func samePath(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

// gitPortable reports whether the repository at root can be rebuilt on
// another node from its commits plus changed files: root is the top of a
// regular (non-linked, non-shallow) work tree without submodules or LFS.
func gitPortable(ctx context.Context, root, top string) bool {
	if !samePath(root, top) {
		return false
	}
	gitDir, err := gitCmd(ctx, root, nil, "rev-parse", "--absolute-git-dir", "--is-shallow-repository")
	if err != nil {
		return false
	}
	lines := strings.Split(strings.TrimSpace(string(gitDir)), "\n")
	if len(lines) != 2 || lines[1] != "false" || !samePath(lines[0], filepath.Join(root, ".git")) {
		return false
	}
	if _, err := os.Lstat(filepath.Join(root, ".gitmodules")); err == nil {
		return false
	}
	attrs, err := gitCmd(ctx, root, nil, "ls-files", "-z", "--", ":(glob)**/.gitattributes")
	if err != nil {
		return false
	}
	for _, rel := range splitZ(attrs) {
		data, err := os.ReadFile(joinRel(root, rel))
		// Clean/smudge filters (LFS included) make the checked-out bytes
		// depend on the destination's configuration.
		if err == nil && bytes.Contains(data, []byte("filter=")) {
			return false
		}
	}
	return true
}

// LocalRemotesEnv, set to 1, lets destinations clone local-path remotes
// (shared filesystems, tests). By default nodes only clone network
// remotes: a local path means something else (or nothing) on another
// machine, and a peer must not make this node copy arbitrary local
// repositories.
const LocalRemotesEnv = "CRUSH_GIT_MOVE_LOCAL_REMOTES"

func allowLocalRemotes() bool { return os.Getenv(LocalRemotesEnv) == "1" }

// GitCloneable reports whether a destination may clone remote.
func GitCloneable(remote string) bool {
	// "<transport>::<address>" runs a remote helper (ext:: runs commands).
	if remote == "" || strings.HasPrefix(remote, "-") || strings.Contains(remote, "::") {
		return false
	}
	if scheme, _, ok := strings.Cut(remote, "://"); ok {
		switch strings.ToLower(scheme) {
		case "https", "http", "ssh", "git":
			return true
		case "file":
			return allowLocalRemotes()
		}
		return false
	}
	// scp-like host:path, with no slash before the colon.
	if i := strings.Index(remote, ":"); i > 0 && !strings.Contains(remote[:i], "/") {
		return true
	}
	return allowLocalRemotes() && filepath.IsAbs(remote)
}

func remoteEnv() []string {
	if allowLocalRemotes() {
		return nil
	}
	return []string{"-c", "protocol.file.allow=never", "-c", "protocol.ext.allow=never"}
}

// gitRemote is the URL of origin, or of the only remote.
func gitRemote(ctx context.Context, root string) string {
	if out, err := gitCmd(ctx, root, nil, "remote", "get-url", "origin"); err == nil {
		return strings.TrimSpace(string(out))
	}
	out, err := gitCmd(ctx, root, nil, "remote")
	if err != nil {
		return ""
	}
	names := strings.Fields(string(out))
	if len(names) != 1 {
		return ""
	}
	if out, err := gitCmd(ctx, root, nil, "remote", "get-url", names[0]); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}

func gitBranches(ctx context.Context, root string) map[string]string {
	out, err := gitCmd(ctx, root, nil, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads")
	if err != nil {
		return nil
	}
	refs := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if name, sha, ok := strings.Cut(line, " "); ok {
			refs[name] = sha
		}
	}
	return refs
}

// GitHaves lists the commits a destination checkout at root already has
// (every ref tip plus HEAD), after topping it up with a fetch from its
// remote. The fetch only updates remote-tracking refs.
func GitHaves(ctx context.Context, root string) []string {
	if remote := gitRemote(ctx, root); remote != "" {
		fctx, cancel := context.WithTimeout(ctx, gitFetchBudget)
		_, _ = gitCmd(fctx, root, nil, "fetch", "--quiet", "--no-tags", "--all")
		cancel()
	}
	out, err := gitCmd(ctx, root, nil, "for-each-ref", "--sort=-committerdate", fmt.Sprintf("--count=%d", maxGitHaves), "--format=%(objectname)")
	if err != nil {
		return nil
	}
	var haves []string
	if head, err := gitCmd(ctx, root, nil, "rev-parse", "HEAD"); err == nil {
		haves = append(haves, strings.TrimSpace(string(head)))
	}
	haves = append(haves, strings.Fields(string(out))...)
	return dedupe(haves)
}

// GitRemoteHaves probes remote from the destination (dir is any existing
// directory to run git in) and returns its branch and tag tips, or an
// error when the destination cannot reach it.
func GitRemoteHaves(ctx context.Context, dir, remote string) ([]string, error) {
	if !GitCloneable(remote) {
		return nil, fmt.Errorf("remote %q cannot be cloned from another node", remote)
	}
	rctx, cancel := context.WithTimeout(ctx, gitRemoteBudget)
	defer cancel()
	out, err := gitCmd(rctx, dir, nil, append(remoteEnv(), "ls-remote", "--heads", "--tags", "--", remote)...)
	if err != nil {
		return nil, err
	}
	var haves []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if sha, _, ok := strings.Cut(line, "\t"); ok && len(haves) < maxGitHaves {
			haves = append(haves, sha)
		}
	}
	return dedupe(haves), nil
}

func dedupe(list []string) []string {
	seen := map[string]bool{}
	out := list[:0]
	for _, s := range list {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// gitWorkChanges lists, relative to root, the tracked paths unchanged
// since HEAD (which the receiver gets from git) and the tracked paths
// deleted from the work tree.
func gitWorkChanges(ctx context.Context, root, head string) (unchanged map[string]bool, deleted []string, err error) {
	tracked, err := gitCmd(ctx, root, nil, "ls-tree", "-r", "-z", "--name-only", "--full-tree", head)
	if err != nil {
		return nil, nil, err
	}
	changed, err := gitCmd(ctx, root, nil, "diff", "--name-only", "-z", "--no-renames", head, "--")
	if err != nil {
		return nil, nil, err
	}
	del, err := gitCmd(ctx, root, nil, "diff", "--name-only", "-z", "--no-renames", "--diff-filter=D", head, "--")
	if err != nil {
		return nil, nil, err
	}
	unchanged = map[string]bool{}
	for _, p := range splitZ(tracked) {
		unchanged[p] = true
	}
	for _, p := range splitZ(changed) {
		delete(unchanged, p)
	}
	// Files flagged assume-unchanged or skip-worktree hide their edits
	// from diff, so they always travel.
	flags, err := gitCmd(ctx, root, nil, "ls-files", "-v", "-z")
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range splitZ(flags) {
		tag, p, ok := strings.Cut(entry, " ")
		if ok && tag != "H" {
			delete(unchanged, p)
		}
	}
	return unchanged, splitZ(del), nil
}

// gitBundle writes to out a bundle with the source HEAD and refs minus
// everything reachable from haves. It reports false (and writes nothing)
// when the destination already has every commit.
func gitBundle(ctx context.Context, root string, refs []string, haves []string, out string) (bool, error) {
	known, err := gitKnownCommits(ctx, root, haves)
	if err != nil {
		return false, err
	}
	var in bytes.Buffer
	for _, r := range refs {
		in.WriteString(r + "\n")
	}
	in.WriteString("--not\n")
	for _, h := range known {
		in.WriteString(h + "\n")
	}
	count, err := gitCmd(ctx, root, in.Bytes(), "rev-list", "--count", "--stdin")
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(count)) == "0" {
		return false, nil
	}
	if _, err := gitCmd(ctx, root, in.Bytes(), "bundle", "create", "--quiet", out, "--stdin"); err != nil {
		return false, err
	}
	return true, nil
}

// gitKnownCommits keeps the haves that exist locally as commits (or tags).
func gitKnownCommits(ctx context.Context, root string, haves []string) ([]string, error) {
	if len(haves) == 0 {
		return nil, nil
	}
	out, err := gitCmd(ctx, root, []byte(strings.Join(haves, "\n")+"\n"), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	var known []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		sha, typ, _ := strings.Cut(line, " ")
		if typ == "commit" || typ == "tag" {
			known = append(known, sha)
		}
	}
	return known, nil
}

// prepareGitMove snapshots the repository at root for [PlanGit]: its
// HEAD, branches and deletions, the tracked files the receiver gets from
// git, and a bundle at bundlePath with the commits haves lack.
func prepareGitMove(ctx context.Context, root string, haves []string, bundlePath string) (*GitMove, map[string]bool, error) {
	st := ReadGitState(ctx, root)
	if st == nil || !st.Portable {
		return nil, nil, errors.New("the project is not a portable git checkout")
	}
	unchanged, deleted, err := gitWorkChanges(ctx, root, st.Head)
	if err != nil {
		return nil, nil, err
	}
	gm := &GitMove{Remote: st.Remote, Head: st.Head, Branch: st.Branch, Refs: st.Refs, Deleted: deleted}
	// Bundles need named refs; pin them to the commits recorded above so
	// a concurrent commit cannot make the manifest and objects disagree.
	if _, err := gitCmd(ctx, root, nil, "update-ref", "--no-deref", movePinRef, gm.Head); err != nil {
		return nil, nil, err
	}
	defer func() { _, _ = gitCmd(context.WithoutCancel(ctx), root, nil, "update-ref", "-d", movePinRef) }()
	revs := []string{movePinRef}
	for name := range gm.Refs {
		revs = append(revs, name)
	}
	if gm.Bundle, err = gitBundle(ctx, root, revs, haves, bundlePath); err != nil {
		return nil, nil, err
	}
	return gm, unchanged, nil
}

const movePinRef = "refs/crush/move-head"

func gitHasCommit(ctx context.Context, repo, sha string) bool {
	_, err := gitCmd(ctx, repo, nil, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

func gitIsAncestor(ctx context.Context, repo, a, b string) bool {
	_, err := gitCmd(ctx, repo, nil, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// applyGit rebuilds the source state in repo: it applies the bundle (if
// any), moves the branches and HEAD, removes deleted paths and finally
// overlays the changed files staged under files. Everything that could
// refuse (missing commits, unrelated or diverged history, a dirty
// checkout, ignored destination files in the way, unsafe paths) is
// checked before the work tree is touched, and a failure after that
// restores the original HEAD and refs. dataRel is the Crush data dir,
// whose files are expected to be replaced.
func applyGit(ctx context.Context, repo, bundle, files, dataRel string, gm *GitMove) error {
	if err := validateGitMove(ctx, repo, gm); err != nil {
		return err
	}
	if !gm.Clone {
		status, err := gitCmd(ctx, repo, nil, "status", "--porcelain", "--untracked-files=normal")
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(status)) > 0 {
			return &ConflictError{Path: repo, Reason: "files changed during the transfer"}
		}
	}
	if bundle != "" {
		if _, err := gitCmd(ctx, repo, nil, "bundle", "unbundle", bundle); err != nil {
			return fmt.Errorf("%w: apply git objects: %v", ErrFormat, err)
		}
	}
	need := []string{gm.Head}
	for _, sha := range gm.Refs {
		need = append(need, sha)
	}
	for _, sha := range need {
		if !gitHasCommit(ctx, repo, sha) {
			return fmt.Errorf("%w: commit %s did not arrive; retry the move", ErrFormat, short(sha))
		}
	}
	tree, err := gitCmd(ctx, repo, nil, "ls-tree", "-r", "-z", "--name-only", "--full-tree", gm.Head)
	if err != nil {
		return err
	}
	tracked := map[string]bool{}
	for _, p := range splitZ(tree) {
		tracked[p] = true
	}
	for _, rel := range gm.Deleted {
		if !safeRel(rel) || !tracked[rel] {
			return fmt.Errorf("%w: unsafe deletion %q", ErrFormat, rel)
		}
	}

	origHead, origBranch := "", ""
	if !gm.Clone {
		if out, err := gitCmd(ctx, repo, nil, "rev-parse", "HEAD"); err == nil {
			origHead = strings.TrimSpace(string(out))
		}
		if out, err := gitCmd(ctx, repo, nil, "symbolic-ref", "-q", "--short", "HEAD"); err == nil {
			origBranch = strings.TrimSpace(string(out))
		}
		if _, err := gitCmd(ctx, repo, nil, "merge-base", "HEAD", gm.Head); err != nil {
			return &ConflictError{Path: repo, Reason: "its git history is unrelated to the source's"}
		}
		if origBranch == "" && !gitIsAncestor(ctx, repo, origHead, gm.Head) {
			if out, _ := gitCmd(ctx, repo, nil, "for-each-ref", "--count=1", "--contains", origHead, "--format=x"); len(bytes.TrimSpace(out)) == 0 {
				return &ConflictError{Path: repo, Reason: "its detached HEAD has commits no branch holds"}
			}
		}
		// status hides edits to assume-unchanged and skip-worktree files,
		// which a checkout or overlay could then overwrite.
		flags, err := gitCmd(ctx, repo, nil, "ls-files", "-v", "-z")
		if err != nil {
			return err
		}
		for _, entry := range splitZ(flags) {
			if tag, p, ok := strings.Cut(entry, " "); ok && tag != "H" {
				return &ConflictError{Path: repo, Reason: fmt.Sprintf("%s is marked assume-unchanged or skip-worktree", p)}
			}
		}
		if err := checkIgnoredCollisions(ctx, repo, files, dataRel, tracked); err != nil {
			return err
		}
	}

	// Plan ref updates: create missing branches and fast-forward the
	// rest. The checked-out branch must not lose commits; other diverged
	// branches keep their tips and the source's are parked under
	// refs/crush/moved/. A fresh clone's branches are just the remote's,
	// so they are simply set.
	type update struct{ name, sha, old string }
	var updates []update
	branchRef := ""
	if gm.Branch != "" && gm.Branch != "HEAD" {
		branchRef = "refs/heads/" + gm.Branch
	}
	elsewhere := checkedOutElsewhere(ctx, repo)
	for name, sha := range gm.Refs {
		if !strings.HasPrefix(name, "refs/heads/") {
			continue
		}
		old := ""
		if out, err := gitCmd(ctx, repo, nil, "rev-parse", "--verify", "--quiet", name); err == nil {
			old = strings.TrimSpace(string(out))
		}
		switch {
		case old == sha:
		case elsewhere[name]:
			if name == branchRef {
				return &ConflictError{Path: repo, Reason: fmt.Sprintf("branch %s is checked out in another worktree", gm.Branch)}
			}
			updates = append(updates, update{"refs/crush/moved/" + strings.TrimPrefix(name, "refs/"), sha, ""})
		case gm.Clone || old == "" || gitIsAncestor(ctx, repo, old, sha):
			updates = append(updates, update{name, sha, old})
		case name == branchRef:
			return &ConflictError{Path: repo, Reason: fmt.Sprintf("branch %s has commits here that the source lacks", gm.Branch)}
		default:
			updates = append(updates, update{"refs/crush/moved/" + strings.TrimPrefix(name, "refs/"), sha, ""})
		}
	}
	var drops []update
	if gm.Clone {
		// The clone made a local branch the source may not have.
		for name, sha := range gitBranches(ctx, repo) {
			if _, ok := gm.Refs[name]; !ok {
				drops = append(drops, update{name, "", sha})
			}
		}
	}

	var applied []update
	rollback := func(cause error) error {
		if gm.Clone {
			return cause
		}
		bg := context.WithoutCancel(ctx)
		for _, u := range applied {
			if u.old == "" {
				_, _ = gitCmd(bg, repo, nil, "update-ref", "-d", u.name)
			} else {
				_, _ = gitCmd(bg, repo, nil, "update-ref", u.name, u.old)
			}
		}
		target := []string{"checkout", "--quiet", "--force"}
		if origBranch != "" {
			target = append(target, origBranch, "--")
		} else {
			target = append(target, "--detach", origHead)
		}
		_, _ = gitCmd(bg, repo, nil, target...)
		// Remove only the files this move added; the checkout above
		// restored every tracked one.
		origTracked := map[string]bool{}
		if out, err := gitCmd(bg, repo, nil, "ls-tree", "-r", "-z", "--name-only", "--full-tree", origHead); err == nil {
			for _, p := range splitZ(out) {
				origTracked[p] = true
			}
		}
		for _, rel := range stagedFiles(files) {
			if !origTracked[rel] && !underDir(rel, filepath.ToSlash(dataRel)) {
				_ = os.Remove(joinRel(repo, rel))
			}
		}
		for rel := range tracked {
			if !origTracked[rel] && !underDir(rel, filepath.ToSlash(dataRel)) {
				_ = os.Remove(joinRel(repo, rel))
			}
		}
		return cause
	}
	if _, err := gitCmd(ctx, repo, nil, "checkout", "--quiet", "--detach", gm.Head); err != nil {
		return rollback(&ConflictError{Path: repo, Reason: fmt.Sprintf("checking out %s failed: %v", short(gm.Head), err)})
	}
	for _, u := range updates {
		if _, err := gitCmd(ctx, repo, nil, "update-ref", "-m", "crush: session move", u.name, u.sha, u.old); err != nil {
			return rollback(err)
		}
		applied = append(applied, u)
	}
	for _, u := range drops {
		if _, err := gitCmd(ctx, repo, nil, "update-ref", "-d", u.name, u.old); err != nil {
			return rollback(err)
		}
	}
	if branchRef != "" {
		if _, err := gitCmd(ctx, repo, nil, "checkout", "--quiet", gm.Branch, "--"); err != nil {
			return rollback(err)
		}
	}
	guard := &extractor{dest: repo}
	for _, rel := range gm.Deleted {
		dst := joinRel(repo, rel)
		if err := guard.noSymlinkParents(dst); err != nil {
			return rollback(err)
		}
		if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return rollback(err)
		}
	}
	if err := overlay(files, repo, true); err != nil {
		return rollback(err)
	}
	return nil
}

// safeRel reports whether rel is a clean relative path inside a work
// tree and outside its .git directory (compared case-insensitively, for
// case-insensitive filesystems).
func safeRel(rel string) bool {
	clean := path.Clean(rel)
	if clean != rel || path.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return false
	}
	for part := range strings.SplitSeq(clean, "/") {
		if strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// checkedOutElsewhere lists branches checked out in linked worktrees of
// repo, which must not be moved under them.
func checkedOutElsewhere(ctx context.Context, repo string) map[string]bool {
	out, err := gitCmd(ctx, repo, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return nil
	}
	set := map[string]bool{}
	first := true
	for block := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n\n") {
		if first {
			first = false // The main worktree is repo itself.
			continue
		}
		for line := range strings.SplitSeq(block, "\n") {
			if ref, ok := strings.CutPrefix(line, "branch "); ok {
				set[ref] = true
			}
		}
	}
	return set
}

// checkIgnoredCollisions refuses when checking out the new HEAD or
// placing the staged files would overwrite files the destination keeps
// git-ignored (git treats those as expendable). Only the Crush data dir,
// whose files a move is meant to replace, is exempt.
func checkIgnoredCollisions(ctx context.Context, repo, files, dataRel string, tracked map[string]bool) error {
	out, err := gitCmd(ctx, repo, nil, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return err
	}
	ignored := splitZ(out)
	if len(ignored) == 0 {
		return nil
	}
	dataRel = filepath.ToSlash(dataRel)
	targets := stagedFiles(files)
	for p := range tracked {
		targets = append(targets, p)
	}
	slices.Sort(targets)
	for _, ig := range ignored {
		ig = strings.TrimSuffix(ig, "/")
		if underDir(ig, dataRel) {
			continue
		}
		// ig itself, anything below it, or (for an ignored file standing
		// where a directory must go) a path inside it.
		i, found := slices.BinarySearch(targets, ig)
		if found || (i < len(targets) && strings.HasPrefix(targets[i], ig+"/")) {
			return &ConflictError{Path: repo, Reason: fmt.Sprintf("its ignored %s would be overwritten", ig)}
		}
	}
	return nil
}

func underDir(rel, dir string) bool {
	return dir != "" && (rel == dir || strings.HasPrefix(rel, dir+"/"))
}

// stagedFiles lists the non-directory entries under dir, slash-separated
// and relative to it.
func stagedFiles(dir string) []string {
	var list []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if rel, err := filepath.Rel(dir, p); err == nil {
				list = append(list, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	return list
}

var hexID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// validateGitMove rejects manifests whose object IDs or ref names could
// be read by git as revision expressions or options.
func validateGitMove(ctx context.Context, repo string, gm *GitMove) error {
	if !hexID.MatchString(gm.Head) {
		return fmt.Errorf("%w: invalid head %q", ErrFormat, gm.Head)
	}
	for name, sha := range gm.Refs {
		if !hexID.MatchString(sha) || !strings.HasPrefix(name, "refs/heads/") {
			return fmt.Errorf("%w: invalid ref %q", ErrFormat, name)
		}
		if _, err := gitCmd(ctx, repo, nil, "check-ref-format", name); err != nil {
			return fmt.Errorf("%w: invalid ref %q", ErrFormat, name)
		}
	}
	if gm.Branch == "" || gm.Branch == "HEAD" {
		return nil
	}
	if strings.HasPrefix(gm.Branch, "-") || gm.Refs["refs/heads/"+gm.Branch] != gm.Head {
		return fmt.Errorf("%w: invalid branch %q", ErrFormat, gm.Branch)
	}
	return nil
}

package gitsync

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// maxHeader bounds the JSON header of an encoded update.
const maxHeader = 16 << 20

// Encode writes up to w as a JSON header line followed by the raw
// bundle, if any.
func Encode(w io.Writer, up Update) error {
	var size int64
	if up.BundlePath != "" {
		fi, err := os.Stat(up.BundlePath)
		if err != nil {
			return err
		}
		size = fi.Size()
	}
	hdr, err := json.Marshal(struct {
		Update
		HasBundle  bool  `json:"has_bundle"`
		BundleSize int64 `json:"bundle_size,omitempty"`
	}{up, up.BundlePath != "", size})
	if err != nil {
		return err
	}
	if _, err := w.Write(append(hdr, '\n')); err != nil {
		return err
	}
	if up.BundlePath == "" {
		return nil
	}
	f, err := os.Open(up.BundlePath)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// ErrTruncated is returned by [Decode] when an update's bundle is shorter
// than its header says.
var ErrTruncated = errors.New("update truncated")

// ErrTooLarge is returned by [Decode] when an update exceeds its limit.
var ErrTooLarge = errors.New("update too large")

// Decode reads an update written by [Encode], spooling its bundle to a
// temporary file, and refuses one larger than limit bytes in total. Call
// Close on the result when done.
func Decode(r io.Reader, limit int64) (Update, error) {
	lr := &io.LimitedReader{R: r, N: limit + 1}
	br := bufio.NewReader(lr)
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		// frag aliases br's buffer, which the next read overwrites, so
		// it is copied before reading again.
		line = append(line, frag...)
		if len(line) > maxHeader {
			return Update{}, fmt.Errorf("%w: header over %d bytes", ErrTooLarge, maxHeader)
		}
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			if lr.N <= 0 {
				return Update{}, fmt.Errorf("%w: over %d bytes", ErrTooLarge, limit)
			}
			return Update{}, fmt.Errorf("read update header: %w", err)
		}
	}
	var hdr struct {
		Update
		HasBundle  bool  `json:"has_bundle"`
		BundleSize int64 `json:"bundle_size"`
	}
	if err := json.Unmarshal(line, &hdr); err != nil {
		return Update{}, fmt.Errorf("decode update header: %w", err)
	}
	up := hdr.Update
	up.BundlePath = ""
	if !hdr.HasBundle {
		return up, nil
	}
	if hdr.BundleSize <= 0 || hdr.BundleSize > limit {
		return Update{}, fmt.Errorf("%w: bad bundle size %d", ErrTruncated, hdr.BundleSize)
	}
	f, err := os.CreateTemp("", "crush-sync-*.bundle")
	if err != nil {
		return Update{}, err
	}
	up.BundlePath = f.Name()
	n, err := io.Copy(f, io.LimitReader(br, hdr.BundleSize))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != hdr.BundleSize {
		// The stream ended early: the sender failed or the connection
		// dropped. Report it as such, never as missing objects, so the
		// sender does not answer a cut stream with a full bundle.
		err = fmt.Errorf("%w: got %d of %d bundle bytes", ErrTruncated, n, hdr.BundleSize)
	}
	if err == nil && lr.N <= 0 {
		err = fmt.Errorf("%w: over %d bytes", ErrTooLarge, limit)
	}
	if err != nil {
		up.Close()
		return Update{}, err
	}
	return up, nil
}

// ValidRemoteURL reports whether u is a remote URL safe to record as a
// bootstrapped repository's origin: https, http, ssh, or git URLs, or
// scp-like user@host:path. Transport helpers (ext::, fd::), file URLs,
// and local paths are refused, since git runs them on a later fetch.
func ValidRemoteURL(u string) bool {
	if u == "" || strings.HasPrefix(u, "-") || strings.ContainsAny(u, "\x00\n\r \t") {
		return false
	}
	for _, scheme := range []string{"https://", "http://", "ssh://", "git://"} {
		if strings.HasPrefix(u, scheme) && len(u) > len(scheme) {
			return true
		}
	}
	user, rest, ok := strings.Cut(u, "@")
	host, path, ok2 := strings.Cut(rest, ":")
	return ok && ok2 && user != "" && host != "" && path != "" &&
		!strings.ContainsAny(user, "/:") && !strings.Contains(host, "/") && !strings.Contains(u, "::")
}

// Bootstrap creates a repository at root from a full, verified update
// and checks out branch from it as a local branch. root must be missing
// or hold only empty directories, apart from the top-level entries named
// in keep (such as Crush's data directory, which session replication may
// have created first). originURL, when valid (see [ValidRemoteURL]),
// becomes the "origin" remote so tags and other refs can come from
// there.
func Bootstrap(ctx context.Context, root, self, repo string, up Update, verify Verifier, branch, originURL string, keep ...string) error {
	if branch != "" && !ValidBranch(branch) {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	if up.Origin == self || !validSnapshot(up.Origin, up.Snapshot) || up.Snapshot.Repo != repo ||
		verify == nil || !verify(up.Origin, payload(up.Origin, up.Snapshot), up.Snapshot.Sig) {
		return ErrInvalidSnapshot
	}
	// Every check runs before anything is created, so a refused
	// bootstrap leaves no trace.
	if !CanBootstrap(ctx, root, keep...) {
		return errors.New("destination is not empty or is inside a repository")
	}
	created, err := mkdirAllTracked(root)
	if err != nil {
		return err
	}
	before := map[string]bool{}
	if entries, err := os.ReadDir(root); err == nil {
		for _, e := range entries {
			before[e.Name()] = true
		}
	}
	if _, err := run(ctx, root, nil, "init", "-q"); err != nil {
		removeNew(root, before, created)
		return err
	}
	ok := false
	defer func() {
		// Never leave a half-built repository or a partial checkout
		// behind: the next attempt would see a repository, or a tree that
		// is not empty, and could never bootstrap again.
		if !ok {
			removeNew(root, before, created)
		}
	}()
	if ValidRemoteURL(originURL) {
		if _, err := run(ctx, root, nil, "remote", "add", "--", "origin", originURL); err != nil {
			return err
		}
	}
	if _, err := Apply(ctx, root, self, repo, up, verify); err != nil {
		return err
	}
	sha, found := up.Snapshot.Heads[branch]
	if !found {
		ok = true
		return nil
	}
	if _, err := run(ctx, root, nil, "checkout", "-q", "-b", branch, sha, "--"); err != nil {
		return err
	}
	ok = true
	return nil
}

// mkdirAllTracked creates dir and its missing parents, returning the
// directories it created, outermost first.
func mkdirAllTracked(dir string) ([]string, error) {
	var missing []string
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(d); err == nil {
			break
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	slices.Reverse(missing)
	return missing, nil
}

// removeNew undoes a failed bootstrap: it removes every entry of root
// that was not there before, then the directories created for it.
func removeNew(root string, before map[string]bool, created []string) {
	if entries, err := os.ReadDir(root); err == nil {
		for _, e := range entries {
			if !before[e.Name()] {
				_ = os.RemoveAll(filepath.Join(root, e.Name()))
			}
		}
	}
	for i := len(created) - 1; i >= 0; i-- {
		_ = os.Remove(created[i])
	}
}

// CanBootstrap reports whether [Bootstrap] may create a repository at
// root: it is not, and is not inside, a repository, and holds nothing
// but empty directories and the entries in keep.
func CanBootstrap(ctx context.Context, root string, keep ...string) bool {
	if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
		return false
	}
	return onlyEmptyDirs(root, keep) && !insideRepo(ctx, root)
}

// insideRepo reports whether root, or its nearest existing ancestor, is
// inside a git working tree, where a new repository would nest.
func insideRepo(ctx context.Context, root string) bool {
	dir := root
	for {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
	_, err := run(ctx, dir, nil, "rev-parse", "--show-toplevel")
	return err == nil
}

func onlyEmptyDirs(root string, keep []string) bool {
	empty := true
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) && p == root {
			return filepath.SkipAll
		}
		if err == nil && d.IsDir() && filepath.Dir(p) == root && slices.Contains(keep, d.Name()) {
			return filepath.SkipDir
		}
		if err != nil || !d.IsDir() {
			empty = false
			return filepath.SkipAll
		}
		return nil
	})
	return empty
}

// Branch returns the branch checked out at root, or "" when detached.
func Branch(ctx context.Context, root string) string {
	b, err := run(ctx, root, nil, "symbolic-ref", "-q", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return b
}

// OriginURL returns the URL of root's "origin" remote, if any.
func OriginURL(ctx context.Context, root string) string {
	u, _ := run(ctx, root, nil, "remote", "get-url", "origin")
	return u
}

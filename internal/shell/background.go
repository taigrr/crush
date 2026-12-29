package shell

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/taigrr/crush/internal/csync"
)

const (
	claimNone int32 = iota
	claimExited
	claimKilled
)

const (
	// MaxBackgroundJobs is the maximum number of concurrent background jobs allowed
	MaxBackgroundJobs = 50
	// CompletedJobRetentionMinutes is how long to keep completed jobs before auto-cleanup (8 hours)
	CompletedJobRetentionMinutes = 8 * 60
	// KillGracePeriod is how long to wait for a graceful shutdown before abandoning.
	// We cannot forcefully kill processes spawned by mvdan.cc/sh since we don't have
	// direct access to their PIDs, but we avoid blocking the caller forever.
	KillGracePeriod = 5 * time.Second
	// maxRetainedCompletedJobs bounds how many finished jobs are kept for
	// job_output before the oldest are reaped.
	maxRetainedCompletedJobs = 200
	// DefaultMaxBackgroundJobDuration is the default wall-clock cap for a
	// background job.
	DefaultMaxBackgroundJobDuration = 24 * time.Hour
)

var maxJobDuration atomic.Int64

func init() { maxJobDuration.Store(int64(DefaultMaxBackgroundJobDuration)) }

// SetMaxBackgroundJobDuration sets the wall-clock cap after which a
// background job and its process groups are killed. Zero or negative
// disables the cap.
func SetMaxBackgroundJobDuration(d time.Duration) { maxJobDuration.Store(int64(d)) }

// syncBuffer is a thread-safe wrapper around bytes.Buffer.
type syncBuffer struct {
	buf bytes.Buffer
	mu  sync.RWMutex
}

func (sb *syncBuffer) Write(p []byte) (n int, err error) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.buf.Write(p)
}

func (sb *syncBuffer) WriteString(s string) (n int, err error) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.buf.WriteString(s)
}

func (sb *syncBuffer) String() string {
	sb.mu.RLock()
	defer sb.mu.RUnlock()
	return sb.buf.String()
}

// BackgroundShell represents a shell running in the background.
type BackgroundShell struct {
	ID          string
	Command     string
	Description string
	Shell       *Shell
	WorkingDir  string
	ctx         context.Context
	cancel      context.CancelFunc
	stdout      *syncBuffer
	stderr      *syncBuffer
	done        chan struct{}
	exitErr     error
	completedAt atomic.Int64 // Unix timestamp when job completed (0 if still running)
	// claim settles the job's outcome exactly once: the command exiting
	// on its own, or a kill claiming it before cancelling. It is set
	// before done is closed, so anyone woken by done sees the final value.
	claim     atomic.Int32
	sessionID atomic.Pointer[string]
	startedAt time.Time
	groups    *groupRegistry
}

// PIDs returns the process group IDs still alive for this job, including
// groups whose leader already exited but left children behind.
func (bs *BackgroundShell) PIDs() []int {
	if bs.groups == nil {
		return nil
	}
	return bs.groups.pgids(bs.ID, false)
}

// SetSessionID records the session that owns this shell once it has been
// moved to the background, so the session can report it is backgrounded.
func (bs *BackgroundShell) SetSessionID(id string) {
	bs.sessionID.Store(&id)
	if id != "" {
		notifySessionJobsChanged()
	}
}

// sessionJobsChanged is called whenever the set of sessions owning a
// running background shell may have changed.
var sessionJobsChanged atomic.Pointer[func()]

// OnSessionJobsChanged registers fn to be called whenever a session-owned
// background shell starts, finishes, or is killed. It replaces any
// previously registered callback; nil clears it.
func OnSessionJobsChanged(fn func()) {
	if fn == nil {
		sessionJobsChanged.Store(nil)
		return
	}
	sessionJobsChanged.Store(&fn)
}

func notifySessionJobsChanged() {
	if fn := sessionJobsChanged.Load(); fn != nil {
		(*fn)()
	}
}

// SessionID returns the owning session recorded by SetSessionID, or "".
func (bs *BackgroundShell) SessionID() string {
	if p := bs.sessionID.Load(); p != nil {
		return *p
	}
	return ""
}

// BackgroundShellManager manages background shell instances.
type BackgroundShellManager struct {
	shells *csync.Map[string, *BackgroundShell]
	groups *groupRegistry
}

var idCounter atomic.Uint64

// afterExecHook, when set by tests, runs right after a background
// command's outcome is settled, to force interleavings with Kill.
var afterExecHook func(*BackgroundShell)

// newBackgroundShellManager creates a new BackgroundShellManager instance.
func newBackgroundShellManager() *BackgroundShellManager {
	return &BackgroundShellManager{
		shells: csync.NewMap[string, *BackgroundShell](),
		groups: processGroups,
	}
}

// GetBackgroundShellManager returns the singleton background shell manager.
var GetBackgroundShellManager = sync.OnceValue(newBackgroundShellManager)

// Start creates and starts a new background shell with the given command.
func (m *BackgroundShellManager) Start(ctx context.Context, workingDir string, blockFuncs []BlockFunc, command string, description string) (*BackgroundShell, error) {
	// Check job limit
	m.reapCompleted()
	if m.running() >= MaxBackgroundJobs {
		return nil, fmt.Errorf("maximum number of background jobs (%d) reached. Please terminate or wait for some jobs to complete", MaxBackgroundJobs)
	}

	id := fmt.Sprintf("%03X", idCounter.Add(1))

	shell := NewShell(&Options{
		WorkingDir: workingDir,
		BlockFuncs: blockFuncs,
	})

	shellCtx, cancel := context.WithCancel(ctx)
	if d := time.Duration(maxJobDuration.Load()); d > 0 {
		var cancelTimeout context.CancelFunc
		shellCtx, cancelTimeout = context.WithTimeout(shellCtx, d)
		parentCancel := cancel
		cancel = func() { cancelTimeout(); parentCancel() }
	}
	shellCtx = withJob(shellCtx, id, m.groups)

	bgShell := &BackgroundShell{
		ID:          id,
		Command:     command,
		Description: description,
		WorkingDir:  workingDir,
		Shell:       shell,
		ctx:         shellCtx,
		cancel:      cancel,
		stdout:      &syncBuffer{},
		stderr:      &syncBuffer{},
		done:        make(chan struct{}),
		startedAt:   time.Now(),
		groups:      m.groups,
	}

	m.shells.Set(id, bgShell)

	go func() {
		defer func() {
			if bgShell.SessionID() != "" {
				notifySessionJobsChanged()
			}
		}()
		defer close(bgShell.done)

		err := shell.ExecStream(shellCtx, command, bgShell.stdout, bgShell.stderr)
		bgShell.claim.CompareAndSwap(claimNone, claimExited)
		if hook := afterExecHook; hook != nil {
			hook(bgShell)
		}

		if shellCtx.Err() != nil {
			// Cancelled, killed, or timed out: take any surviving
			// process groups down with the job.
			m.groups.kill(id, false)
		}
		bgShell.exitErr = err
		bgShell.completedAt.Store(time.Now().Unix())
	}()

	return bgShell, nil
}

// Get retrieves a background shell by ID.
func (m *BackgroundShellManager) Get(id string) (*BackgroundShell, bool) {
	return m.shells.Get(id)
}

// Remove removes a background shell from the manager without terminating it.
// This is useful when a shell has already completed and you just want to clean up tracking.
func (m *BackgroundShellManager) Remove(id string) error {
	shell, ok := m.shells.Take(id)
	if !ok {
		return fmt.Errorf("background shell not found: %s", id)
	}
	if shell.SessionID() != "" && !shell.IsDone() {
		notifySessionJobsChanged()
	}
	return nil
}

// Kill terminates a background shell by ID: it cancels the job, which
// sends SIGTERM and then SIGKILL to every process group the job started,
// and waits up to KillGracePeriod for the interpreter to return.
func (m *BackgroundShellManager) Kill(id string) error {
	_, err := m.KillJob(id)
	return err
}

// KillJob is Kill, additionally reporting whether the kill is what ended
// the job. It returns false when the job had already exited on its own;
// that outcome is reported by the job's completion notice, so callers
// must not also report a termination. Surviving process groups are
// killed either way.
func (m *BackgroundShellManager) KillJob(id string) (bool, error) {
	shell, ok := m.shells.Take(id)
	if !ok {
		return false, fmt.Errorf("background shell not found: %s", id)
	}
	killed := shell.claim.CompareAndSwap(claimNone, claimKilled)
	m.stop(shell, KillGracePeriod)
	return killed, nil
}

func (m *BackgroundShellManager) stop(shell *BackgroundShell, grace time.Duration) {
	shell.cancel()
	m.groups.kill(shell.ID, false)
	select {
	case <-shell.done:
	case <-time.After(grace):
		slog.Warn(
			"Background shell did not exit within grace period",
			"id", shell.ID,
			"command", shell.Command,
			"grace_period", grace,
		)
	}
	if shell.SessionID() != "" {
		notifySessionJobsChanged()
	}
}

// KillSession terminates every background shell owned by sessionID and
// returns the IDs that were killed.
func (m *BackgroundShellManager) KillSession(ctx context.Context, sessionID string) []string {
	return m.KillSessions(ctx, []string{sessionID})
}

// KillSessions terminates every background shell owned by any of the
// given sessions.
func (m *BackgroundShellManager) KillSessions(ctx context.Context, sessionIDs []string) []string {
	set := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		if id != "" {
			set[id] = true
		}
	}
	if len(set) == 0 {
		return nil
	}
	return m.killMatching(ctx, func(sh *BackgroundShell) bool { return set[sh.SessionID()] })
}

func (m *BackgroundShellManager) killMatching(ctx context.Context, match func(*BackgroundShell) bool) []string {
	var victims []*BackgroundShell
	for sh := range m.shells.Seq() {
		if match(sh) {
			if taken, ok := m.shells.Take(sh.ID); ok {
				victims = append(victims, taken)
			}
		}
	}
	grace := KillGracePeriod
	if deadline, ok := ctx.Deadline(); ok {
		grace = min(grace, time.Until(deadline))
	}
	var wg sync.WaitGroup
	ids := make([]string, 0, len(victims))
	for _, sh := range victims {
		ids = append(ids, sh.ID)
		sh.claim.CompareAndSwap(claimNone, claimKilled)
		wg.Go(func() { m.stop(sh, grace) })
	}
	wg.Wait()
	slices.Sort(ids)
	return ids
}

// JobInfo describes a background job for status reporting.
type JobInfo struct {
	ID          string `json:"id"`
	Command     string `json:"command"`
	Description string `json:"description,omitempty"`
	WorkingDir  string `json:"working_dir,omitempty"`
	Running     bool   `json:"running"`
	// PIDs are the live process group IDs the job owns.
	PIDs []int `json:"pids,omitempty"`
	// StartedAt is unix seconds.
	StartedAt int64 `json:"started_at"`
}

// SessionJobs returns the background jobs owned by sessionID, oldest first.
func (m *BackgroundShellManager) SessionJobs(sessionID string) []JobInfo {
	var out []JobInfo
	for sh := range m.shells.Seq() {
		if sessionID == "" || sh.SessionID() != sessionID {
			continue
		}
		out = append(out, JobInfo{
			ID:          sh.ID,
			Command:     sh.Command,
			Description: sh.Description,
			WorkingDir:  sh.WorkingDir,
			Running:     !sh.IsDone(),
			PIDs:        sh.PIDs(),
			StartedAt:   sh.startedAt.Unix(),
		})
	}
	slices.SortFunc(out, func(a, b JobInfo) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func (m *BackgroundShellManager) running() int {
	n := 0
	for sh := range m.shells.Seq() {
		if !sh.IsDone() {
			n++
		}
	}
	return n
}

// reapCompleted drops the oldest finished jobs beyond the retention cap so
// finished jobs never pile up.
func (m *BackgroundShellManager) reapCompleted() {
	var done []*BackgroundShell
	for sh := range m.shells.Seq() {
		if sh.IsDone() {
			done = append(done, sh)
		}
	}
	if len(done) <= maxRetainedCompletedJobs {
		return
	}
	slices.SortFunc(done, func(a, b *BackgroundShell) int {
		return cmp.Compare(a.completedAt.Load(), b.completedAt.Load())
	})
	for _, sh := range done[:len(done)-maxRetainedCompletedJobs] {
		m.shells.Del(sh.ID)
	}
}

// BackgroundShellInfo contains information about a background shell.
type BackgroundShellInfo struct {
	ID          string
	Command     string
	Description string
}

// List returns all background shell IDs.
func (m *BackgroundShellManager) List() []string {
	ids := make([]string, 0, m.shells.Len())
	for id := range m.shells.Seq2() {
		ids = append(ids, id)
	}
	return ids
}

// ActiveSessions returns the IDs of sessions that own at least one
// background shell that is still running.
func (m *BackgroundShellManager) ActiveSessions() map[string]bool {
	active := make(map[string]bool)
	for sh := range m.shells.Seq() {
		if id := sh.SessionID(); id != "" && !sh.IsDone() {
			active[id] = true
		}
	}
	return active
}

// Cleanup removes completed jobs that have been finished for more than the retention period
func (m *BackgroundShellManager) Cleanup() int {
	now := time.Now().Unix()
	retentionSeconds := int64(CompletedJobRetentionMinutes * 60)

	var toRemove []string
	for shell := range m.shells.Seq() {
		completedAt := shell.completedAt.Load()
		if completedAt > 0 && now-completedAt > retentionSeconds {
			toRemove = append(toRemove, shell.ID)
		}
	}

	for _, id := range toRemove {
		m.Remove(id)
	}

	return len(toRemove)
}

// KillAll terminates all background shells. The provided context bounds how
// long the function waits for each shell to exit.
func (m *BackgroundShellManager) KillAll(ctx context.Context) {
	shells := slices.Collect(m.shells.Seq())
	m.shells.Reset(map[string]*BackgroundShell{})

	var wg sync.WaitGroup
	for _, shell := range shells {
		wg.Go(func() {
			shell.claim.CompareAndSwap(claimNone, claimKilled)
			shell.cancel()
			m.groups.kill(shell.ID, false)
			select {
			case <-shell.done:
			case <-ctx.Done():
			}
		})
	}
	wg.Wait()
	// Also kill groups left behind by jobs that were already removed
	// (e.g. foreground commands that backgrounded children with &).
	m.groups.kill("", true)
}

// GetOutput returns the current output of a background shell.
func (bs *BackgroundShell) GetOutput() (stdout string, stderr string, done bool, err error) {
	select {
	case <-bs.done:
		return bs.stdout.String(), bs.stderr.String(), true, bs.exitErr
	default:
		return bs.stdout.String(), bs.stderr.String(), false, nil
	}
}

// IsDone checks if the background shell has finished execution.
func (bs *BackgroundShell) IsDone() bool {
	select {
	case <-bs.done:
		return true
	default:
		return false
	}
}

// Killed reports whether a kill claimed the shell before its command
// exited on its own. The claim, not the exit error, decides: a cancel that
// lands after a natural exit does not make it a kill, and a killed process
// on Windows reports a plain non-zero exit status.
func (bs *BackgroundShell) Killed() bool {
	return bs.claim.Load() == claimKilled
}

// Wait blocks until the background shell completes.
func (bs *BackgroundShell) Wait() {
	<-bs.done
}

func (bs *BackgroundShell) WaitContext(ctx context.Context) bool {
	select {
	case <-bs.done:
		return true
	case <-ctx.Done():
		return false
	}
}

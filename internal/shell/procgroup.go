package shell

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// persistedGroup is a process group recorded on disk so that a later run
// can kill groups orphaned by a crash. StartTime is the group leader's
// creation time in unix milliseconds; it guards against killing an
// unrelated process that recycled the PID.
type persistedGroup struct {
	Pgid      int    `json:"pgid"`
	StartTime int64  `json:"start_time"`
	Command   string `json:"command"`
	JobID     string `json:"job_id,omitempty"`
}

// groupRegistry tracks every process group started by Crush's shell
// so they can be killed as a unit even after the group leader exits.
type groupRegistry struct {
	mu        sync.Mutex
	groups    map[int]persistedGroup
	stateFile string
}

func newGroupRegistry() *groupRegistry {
	return &groupRegistry{groups: make(map[int]persistedGroup)}
}

// processGroups is the registry used by shells that are not attached to a
// background job (and the default for the singleton manager).
var processGroups = newGroupRegistry()

// SetProcessGroupStateFile records every live process group in path so a
// later run can reap orphans with [ReapOrphanGroups]. Call it after
// reaping the previous run's file.
func SetProcessGroupStateFile(path string) {
	processGroups.setStateFile(path)
}

func (r *groupRegistry) setStateFile(path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stateFile = path
	r.persistLocked()
}

func (r *groupRegistry) track(pgid int, jobID, command string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.groups[pgid] = persistedGroup{
		Pgid:      pgid,
		StartTime: processStartTime(pgid),
		Command:   command,
		JobID:     jobID,
	}
	r.persistLocked()
}

func (r *groupRegistry) untrack(pgid int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.groups[pgid]; !ok {
		return
	}
	delete(r.groups, pgid)
	r.persistLocked()
}

// pgids returns the live groups owned by jobID, or every live group when
// jobID is empty. Groups that no longer exist are dropped.
func (r *groupRegistry) pgids(jobID string, all bool) []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []int
	changed := false
	for pgid, g := range r.groups {
		if !groupAlive(pgid) {
			delete(r.groups, pgid)
			changed = true
			continue
		}
		if all || g.JobID == jobID {
			out = append(out, pgid)
		}
	}
	if changed {
		r.persistLocked()
	}
	slices.Sort(out)
	return out
}

// kill terminates the groups owned by jobID (every group when all is set)
// and waits for them to exit.
func (r *groupRegistry) kill(jobID string, all bool) {
	pgids := r.pgids(jobID, all)
	terminateGroups(pgids, killTimeout)
	for _, pgid := range pgids {
		if !groupAlive(pgid) {
			r.untrack(pgid)
		}
	}
}

func (r *groupRegistry) persistLocked() {
	if r.stateFile == "" {
		return
	}
	list := make([]persistedGroup, 0, len(r.groups))
	for _, g := range r.groups {
		list = append(list, g)
	}
	if err := writeGroupState(r.stateFile, list); err != nil {
		slog.Warn("Failed to persist process groups", "path", r.stateFile, "error", err)
	}
}

func readGroupState(path string) ([]persistedGroup, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var list []persistedGroup
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	return list, nil
}

func writeGroupState(path string, list []persistedGroup) error {
	data, err := json.Marshal(list)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func appendGroupState(path string, g persistedGroup) error {
	list, err := readGroupState(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeGroupState(path, append(list, g))
}

// ReapOrphanGroups kills process groups recorded in path by a previous
// run that are still alive, then removes the file. A group is only
// killed when its leader's start time still matches the recorded one, so
// a recycled PID is never signalled. It returns the number of groups
// killed.
func ReapOrphanGroups(path string) int {
	list, err := readGroupState(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("Failed to read process group state", "path", path, "error", err)
		}
		return 0
	}
	var victims []int
	for _, g := range list {
		if g.Pgid <= 1 || g.StartTime == 0 || !groupAlive(g.Pgid) {
			continue
		}
		if processStartTime(g.Pgid) != g.StartTime || !isGroupLeader(g.Pgid) {
			slog.Info("Skipping recorded process group; PID was recycled", "pgid", g.Pgid, "command", g.Command)
			continue
		}
		slog.Warn("Killing orphaned process group from previous run", "pgid", g.Pgid, "command", g.Command)
		victims = append(victims, g.Pgid)
	}
	terminateGroups(victims, killTimeout)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("Failed to remove process group state", "path", path, "error", err)
	}
	return len(victims)
}

type jobCtxKey struct{}

type jobCtx struct {
	id  string
	reg *groupRegistry
}

func withJob(ctx context.Context, id string, reg *groupRegistry) context.Context {
	return context.WithValue(ctx, jobCtxKey{}, jobCtx{id: id, reg: reg})
}

func jobFromContext(ctx context.Context) jobCtx {
	if jc, ok := ctx.Value(jobCtxKey{}).(jobCtx); ok && jc.reg != nil {
		return jc
	}
	return jobCtx{reg: processGroups}
}

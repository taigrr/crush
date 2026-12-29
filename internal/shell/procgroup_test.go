//go:build unix

package shell

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// treeScript spawns grandchildren through sh -c, nohup and & so that the
// background job owns a process tree, not a single child. Each process
// writes its PID into dir.
func treeScript(dir string) string {
	return fmt.Sprintf(
		`sh -c 'sleep 300 & echo $! > %[1]s/a; sleep 300 & echo $! > %[1]s/b; wait' & `+
			`nohup sh -c 'echo $$ > %[1]s/c; exec sleep 300' >/dev/null 2>&1 & `+
			`sh -c '(sleep 300 & echo $! > %[1]s/d) ; sleep 300' & `+
			`wait`, dir)
}

func readTreePIDs(t *testing.T, dir string) []int {
	t.Helper()
	names := []string{"a", "b", "c", "d"}
	var pids []int
	require.Eventually(t, func() bool {
		pids = pids[:0]
		for _, n := range names {
			b, err := os.ReadFile(filepath.Join(dir, n))
			if err != nil {
				return false
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil || pid <= 0 {
				return false
			}
			pids = append(pids, pid)
		}
		return true
	}, 10*time.Second, 20*time.Millisecond, "tree never wrote its PIDs")
	return pids
}

func requireAllGone(t *testing.T, pids []int) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, pid := range pids {
			if err := unix.Kill(pid, 0); err == nil {
				return false
			}
		}
		return true
	}, KillGracePeriod+5*time.Second, 50*time.Millisecond, "processes survived: %v", alive(pids))
}

func alive(pids []int) []int {
	var out []int
	for _, pid := range pids {
		if unix.Kill(pid, 0) == nil {
			out = append(out, pid)
		}
	}
	return out
}

func killAfterTest(t *testing.T, pids *[]int) {
	t.Cleanup(func() {
		for _, pid := range *pids {
			_ = unix.Kill(pid, unix.SIGKILL)
		}
	})
}

func TestProcessTreeKilled(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, m *BackgroundShellManager, bg *BackgroundShell){
		"kill": func(t *testing.T, m *BackgroundShellManager, bg *BackgroundShell) {
			require.NoError(t, m.Kill(bg.ID))
		},
		"cancel": func(t *testing.T, m *BackgroundShellManager, bg *BackgroundShell) {
			bg.cancel()
		},
		"kill_session": func(t *testing.T, m *BackgroundShellManager, bg *BackgroundShell) {
			m.KillSession(context.Background(), "sess-1")
		},
		"shutdown": func(t *testing.T, m *BackgroundShellManager, bg *BackgroundShell) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			m.KillAll(ctx)
		},
	}
	for name, stop := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			m := newBackgroundShellManager()
			m.groups = newGroupRegistry()
			bg, err := m.Start(context.Background(), dir, nil, treeScript(dir), "")
			require.NoError(t, err)
			bg.SetSessionID("sess-1")
			pids := readTreePIDs(t, dir)
			killAfterTest(t, &pids)
			stop(t, m, bg)
			requireAllGone(t, pids)
		})
	}

	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		m := newBackgroundShellManager()
		m.groups = newGroupRegistry()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		bg, err := m.Start(ctx, dir, nil, treeScript(dir), "")
		require.NoError(t, err)
		pids := readTreePIDs(t, dir)
		killAfterTest(t, &pids)
		requireAllGone(t, pids)
		require.True(t, bg.WaitContext(t.Context()))
	})
}

func TestFinishedJobsDoNotHoldSlots(t *testing.T) {
	t.Parallel()
	m := newBackgroundShellManager()
	dir := t.TempDir()
	for range MaxBackgroundJobs + 5 {
		bg, err := m.Start(context.Background(), dir, nil, "true", "")
		require.NoError(t, err)
		bg.Wait()
	}
}

func TestReapOrphanGroups(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "procgroups.json")

	reg := newGroupRegistry()
	reg.setStateFile(state)
	m := newBackgroundShellManager()
	m.groups = reg
	bg, err := m.Start(context.Background(), dir, nil, treeScript(dir), "")
	require.NoError(t, err)
	pids := readTreePIDs(t, dir)
	killAfterTest(t, &pids)
	t.Cleanup(func() { bg.cancel() })
	// A child can write its PID file before the interpreter records its
	// group, so wait for all three top-level groups to be persisted.
	require.Eventually(t, func() bool {
		list, err := readGroupState(state)
		return err == nil && len(list) >= 3
	}, 10*time.Second, 20*time.Millisecond)

	// A recycled PID must not be killed: record a live, unrelated
	// process with the wrong start time.
	decoy := os.Getpid()
	require.NoError(t, appendGroupState(state, persistedGroup{Pgid: decoy, StartTime: 1, Command: "decoy"}))

	// Simulate a fresh process reading the previous run's state.
	killed := ReapOrphanGroups(state)
	require.GreaterOrEqual(t, killed, 1)
	requireAllGone(t, pids)
	require.NoError(t, unix.Kill(decoy, 0))
}

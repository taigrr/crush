package shell

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestKillAfterNaturalExitIsNotAKill reproduces JOB-2: the command exits
// on its own, then Kill cancels the context before the exit is recorded.
// The natural exit must not be marked killed.
//
// Not parallel: it sets the package-level afterExecHook.
func TestKillAfterNaturalExitIsNotAKill(t *testing.T) {
	m := newBackgroundShellManager()
	reached := make(chan *BackgroundShell, 1)
	release := make(chan struct{})
	afterExecHook = func(bs *BackgroundShell) {
		reached <- bs
		<-release
	}
	t.Cleanup(func() { afterExecHook = nil })

	bgShell, err := m.Start(context.Background(), t.TempDir(), nil, "exit 3", "")
	require.NoError(t, err)
	require.Same(t, bgShell, <-reached)

	type result struct {
		killed bool
		err    error
	}
	done := make(chan result, 1)
	go func() {
		killed, err := m.KillJob(bgShell.ID)
		done <- result{killed, err}
	}()
	<-bgShell.ctx.Done()
	close(release)

	res := <-done
	require.NoError(t, res.err)
	require.False(t, bgShell.Killed(), "a job that exited on its own was marked killed")
	require.False(t, res.killed)
	require.Equal(t, 3, ExitCode(bgShell.exitErr))
}

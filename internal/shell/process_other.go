//go:build !unix

package shell

import (
	"context"
	"os/exec"
	"time"

	"mvdan.cc/sh/v3/interp"
)

// killTimeout is how long to wait after sending interrupt before sending kill.
// On Windows, we send kill immediately since Go doesn't support Interrupt.
const killTimeout = 0 * time.Second

// prepareCmd is a no-op on non-Unix platforms.
func prepareCmd(cmd *exec.Cmd) {}

// Process groups are not tracked on non-Unix platforms; these are no-ops
// so the shared registry code compiles.
func groupAlive(int) bool                  { return false }
func isGroupLeader(int) bool               { return false }
func processStartTime(int) int64           { return 0 }
func terminateGroups([]int, time.Duration) {}
func groupExecHandler() func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc { return next }
}

// waitGroup waits for cmd, killing it if ctx is cancelled first.
func waitGroup(ctx context.Context, cmd *exec.Cmd, _ string) error {
	stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	defer stop()
	return cmd.Wait()
}

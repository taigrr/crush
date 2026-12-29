//go:build !unix

package shell

import (
	"context"
	"errors"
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

// waitGroup waits for cmd, killing it if ctx is cancelled first, and maps
// a non-zero exit to interp.ExitStatus so callers see the exit code.
func waitGroup(ctx context.Context, cmd *exec.Cmd, _ string) error {
	stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	defer stop()
	err := cmd.Wait()
	if err == nil {
		return nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return interp.ExitStatus(exitErr.ExitCode()) //nolint:gosec // exit codes fit in uint8.
	}
	return err
}

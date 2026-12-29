//go:build unix

package shell

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/unix"
	"mvdan.cc/sh/v3/interp"
)

// killTimeout is how long to wait after sending SIGTERM before sending
// SIGKILL to a process group.
const killTimeout = 2 * time.Second

// prepareCmd puts the command in its own process group so we can kill the
// entire process tree on cancellation.
func prepareCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// groupAlive reports whether any process is left in the group.
func groupAlive(pgid int) bool {
	if pgid <= 1 {
		return false
	}
	err := unix.Kill(-pgid, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}

func isGroupLeader(pid int) bool {
	pgid, err := unix.Getpgid(pid)
	return err == nil && pgid == pid
}

// processStartTime returns pid's creation time in unix milliseconds, or 0
// when it cannot be determined.
func processStartTime(pid int) int64 {
	p, err := process.NewProcess(int32(pid)) //nolint:gosec // PIDs fit in int32.
	if err != nil {
		return 0
	}
	t, err := p.CreateTime()
	if err != nil {
		return 0
	}
	return t
}

// terminateGroups sends SIGTERM to every group, waits up to grace for them
// to exit, then sends SIGKILL to the survivors and waits briefly for the
// kernel to tear them down.
func terminateGroups(pgids []int, grace time.Duration) {
	var live []int
	for _, pgid := range pgids {
		if pgid > 1 && unix.Kill(-pgid, unix.SIGTERM) == nil {
			live = append(live, pgid)
		}
	}
	if len(live) == 0 {
		return
	}
	waitGone := func(d time.Duration) bool {
		deadline := time.Now().Add(d)
		for {
			anyAlive := false
			for _, pgid := range live {
				if groupAlive(pgid) {
					anyAlive = true
					break
				}
			}
			if !anyAlive {
				return true
			}
			if time.Now().After(deadline) {
				return false
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if waitGone(grace) {
		return
	}
	for _, pgid := range live {
		_ = unix.Kill(-pgid, unix.SIGKILL)
	}
	waitGone(time.Second)
}

// groupExecHandler replaces mvdan's default exec handler: it starts every
// external command in its own process group, records the group, and on
// context cancellation terminates the whole group rather than only the
// direct child. Without this, `sh -c`, `nohup` and `&` grandchildren
// outlive killed jobs.
func groupExecHandler() func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
		return func(ctx context.Context, args []string) error {
			hc := interp.HandlerCtx(ctx)
			path, err := interp.LookPathDir(hc.Dir, hc.Env, args[0])
			if err != nil {
				fmt.Fprintln(hc.Stderr, err)
				return interp.ExitStatus(127)
			}
			newCmd := func() *exec.Cmd {
				cmd := exec.Command(path) //nolint:noctx // cancellation kills the whole group below.
				cmd.Args = args
				cmd.Env = execEnvList(hc.Env)
				cmd.Dir = hc.Dir
				cmd.Stdin = hc.Stdin
				cmd.Stdout = hc.Stdout
				cmd.Stderr = hc.Stderr
				// Orphaned grandchildren may keep stdout open; do not
				// block forever on the copy once the leader exits.
				cmd.WaitDelay = killTimeout
				prepareCmd(cmd)
				return cmd
			}
			cmd := newCmd()
			err = cmd.Start()
			for delay := time.Millisecond; errors.Is(err, syscall.ETXTBSY) && delay < 300*time.Millisecond; delay *= 2 {
				time.Sleep(delay)
				cmd = newCmd()
				err = cmd.Start()
			}
			if errors.Is(err, syscall.ENOEXEC) {
				// A script without a shebang: let the default handler
				// run it in a nested interpreter.
				return next(ctx, args)
			}
			if err != nil {
				fmt.Fprintln(hc.Stderr, err)
				if _, ok := errors.AsType[*exec.Error](err); ok {
					return interp.ExitStatus(127)
				}
				return interp.ExitStatus(126)
			}
			return waitGroup(ctx, cmd, strings.Join(args, " "))
		}
	}
}

// waitGroup records cmd's process group, waits for it, and terminates the
// whole group if ctx is cancelled first.
func waitGroup(ctx context.Context, cmd *exec.Cmd, command string) error {
	pgid := cmd.Process.Pid
	job := jobFromContext(ctx)
	job.reg.track(pgid, job.id, command)
	stop := context.AfterFunc(ctx, func() {
		terminateGroups([]int{pgid}, killTimeout)
	})
	err := cmd.Wait()
	if !stop() {
		// The cancel callback ran or is running; make sure the group is
		// gone before reporting the command as done.
		terminateGroups([]int{pgid}, killTimeout)
	}
	if !groupAlive(pgid) {
		job.reg.untrack(pgid)
	}
	return waitResult(ctx, err)
}

func waitResult(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return interp.ExitStatus(128 + uint8(status.Signal())) //nolint:gosec // signal numbers are small.
		}
		return interp.ExitStatus(exitErr.ExitCode()) //nolint:gosec // exit codes fit in uint8.
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	return err
}

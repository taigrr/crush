package shell

import (
	"bytes"
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRunNoWriteAfterReturn covers SH-1: mvdan.cc/sh returns from
// Runner.Run while a background job still writes to the Runner's stdout,
// so a caller reading its buffer after Run raced with the job (run with
// -race).
func TestRunNoWriteAfterReturn(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	require.NoError(t, Run(t.Context(), RunOptions{
		Command: "{ sleep 0.05; echo late; } &",
		Cwd:     t.TempDir(),
		Stdout:  &out,
		Stderr:  &out,
	}))
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		require.Empty(t, out.String(), "a background job wrote after Run returned")
		time.Sleep(10 * time.Millisecond)
	}
}

// TestShellExecNoWriteAfterReturn is SH-1 through the stateful Shell the
// bash tool uses.
func TestShellExecNoWriteAfterReturn(t *testing.T) {
	t.Parallel()
	sh := NewShell(&Options{WorkingDir: t.TempDir()})
	var out bytes.Buffer
	require.NoError(t, sh.ExecStream(t.Context(), "{ sleep 0.05; echo late; } &", &out, &out))
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		require.Empty(t, out.String(), "a background job wrote after Exec returned")
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRunUnreadStdinDoesNotLeak covers SH-2: with a stdin that is not a
// file and larger than a pipe buffer, a command that never reads it left
// the interpreter's copy goroutine (and two descriptors) blocked forever.
func TestRunUnreadStdinDoesNotLeak(t *testing.T) {
	before := runtime.NumGoroutine()
	for range 5 {
		require.NoError(t, Run(context.Background(), RunOptions{
			Command: "true",
			Cwd:     t.TempDir(),
			Stdin:   bytes.NewReader(bytes.Repeat([]byte("x"), 1<<20)),
		}))
	}
	// Poll by hand: require.Eventually runs its condition on extra
	// goroutines of its own, which would skew the count.
	now := runtime.NumGoroutine()
	for deadline := time.Now().Add(2 * time.Second); now > before && time.Now().Before(deadline); now = runtime.NumGoroutine() {
		time.Sleep(20 * time.Millisecond)
	}
	require.LessOrEqual(t, now, before, "stdin copy goroutines leaked")
}

// TestRunStdinStillDelivered checks that a command reading stdin still
// gets all of it through the Crush-owned pipe. Not parallel: it runs a real
// process, and parallel tests that call BackgroundShellManager.KillAll
// kill every process group in the package-wide registry.
func TestRunStdinStillDelivered(t *testing.T) {
	payload := strings.Repeat("y", 200_000)
	var out bytes.Buffer
	require.NoError(t, Run(t.Context(), RunOptions{
		Command: "wc -c",
		Cwd:     t.TempDir(),
		Env:     os.Environ(),
		Stdin:   strings.NewReader(payload),
		Stdout:  &out,
	}))
	require.Equal(t, "200000", strings.TrimSpace(out.String()))
}

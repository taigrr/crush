package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/permission"
	"github.com/taigrr/crush/internal/shell"
	"github.com/taigrr/fantasy"
)

// TestJobKill_AfterNaturalExitReportsOnce reproduces JOB-1: the job exits
// on its own, then job_kill runs. The completion notice and the kill
// confirmation must not both reach the agent.
func TestJobKill_AfterNaturalExitReportsOnce(t *testing.T) {
	t.Parallel()

	bgShell, err := shell.GetBackgroundShellManager().Start(context.Background(), t.TempDir(), nil, "echo done", "")
	require.NoError(t, err)

	var notices atomic.Int32
	notify := func(context.Context, string, string) error {
		notices.Add(1)
		return nil
	}
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		watchBackgroundJob(bgShell, "s", permission.SessionPolicyPrompt, notify)
	}()
	bgShell.Wait()
	<-watched

	input, err := json.Marshal(JobKillParams{ShellID: bgShell.ID})
	require.NoError(t, err)
	resp, err := NewJobKillTool().Run(t.Context(), fantasy.ToolCall{ID: "k", Name: JobKillToolName, Input: string(input)})
	require.NoError(t, err)

	terminated := strings.Contains(resp.Content, "terminated successfully")
	require.Equal(t, int32(1), notices.Load(), "natural exit must be reported by its completion notice")
	require.False(t, terminated, "kill after natural exit must not also report termination: %s", resp.Content)
}

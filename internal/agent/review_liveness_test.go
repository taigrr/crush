package agent

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/message"
	"github.com/taigrr/fantasy"
)

func newReviewTestCoordinator(t *testing.T, env fakeEnv, providerID string) *coordinator {
	t.Helper()
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})
	coord.messages = env.messages
	return coord
}

func reviewPrompt(i int) string { return fmt.Sprintf("review-%d", i) }

func TestRunReviewersIdleTimeoutOnHungTool(t *testing.T) {
	t.Parallel()
	const providerID = "test-provider"
	env := testEnv(t)
	coord := newReviewTestCoordinator(t, env, providerID)
	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })

	agent := newMockAgent(providerID, 4096, func(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		if call.Prompt == reviewPrompt(1) {
			return agentResultWithText("report from reviewer 2"), nil
		}
		_, err := env.messages.Create(ctx, call.SessionID, message.CreateMessageParams{
			Role: message.Assistant,
			Parts: []message.ContentPart{
				message.TextContent{Text: "looking at the diff"},
				message.ToolCall{ID: "tc-1", Name: "grep", Input: "{}"},
			},
		})
		require.NoError(t, err)
		// The tool hangs forever and ignores cancellation.
		<-hang
		return nil, context.Canceled
	})

	start := time.Now()
	results, allFailed := coord.runReviewers(t.Context(), reviewRun{
		Agent:          agent,
		SessionID:      parent.ID,
		AgentMessageID: "msg-1",
		ToolCallID:     "call-1",
		Prompt:         reviewPrompt,
		IdleTimeout:    time.Second,
		Timeout:        time.Minute,
		checkInterval:  20 * time.Millisecond,
		abandonGrace:   50 * time.Millisecond,
	})
	require.Less(t, time.Since(start), 10*time.Second)
	require.False(t, allFailed, "results: %q", results)
	require.Contains(t, results[0], "Reviewer 1 timed out: no activity for 1s")
	require.Contains(t, results[0], "last activity: grep")
	require.Contains(t, results[0], "looking at the diff")
	require.Equal(t, "report from reviewer 2", results[1])
}

func TestRunReviewersFinishedReportSurvivesParentCancel(t *testing.T) {
	t.Parallel()
	const providerID = "test-provider"
	env := testEnv(t)
	coord := newReviewTestCoordinator(t, env, providerID)
	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var arrived sync.WaitGroup
	arrived.Add(reviewerCount)
	agent := newMockAgent(providerID, 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		// The user cancels the parent turn just as both reviewers
		// finish.
		arrived.Done()
		arrived.Wait()
		cancel()
		return agentResultWithText("finished " + call.Prompt), nil
	})

	results, allFailed := coord.runReviewers(ctx, reviewRun{
		Agent:          agent,
		SessionID:      parent.ID,
		AgentMessageID: "msg-1",
		ToolCallID:     "call-1",
		Prompt:         reviewPrompt,
	})
	require.False(t, allFailed)
	require.Equal(t, "finished review-0", results[0])
	require.Equal(t, "finished review-1", results[1])
}

func TestRunReviewersChildCancelReportsCancelledByUser(t *testing.T) {
	t.Parallel()
	const providerID = "test-provider"
	env := testEnv(t)
	coord := newReviewTestCoordinator(t, env, providerID)
	parent, err := env.sessions.Create(t.Context(), "Parent")
	require.NoError(t, err)

	agent := newMockAgent(providerID, 4096, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		if call.Prompt == reviewPrompt(0) {
			return nil, context.Canceled
		}
		return agentResultWithText("report"), nil
	})
	results, allFailed := coord.runReviewers(t.Context(), reviewRun{
		Agent:          agent,
		SessionID:      parent.ID,
		AgentMessageID: "msg-1",
		ToolCallID:     "call-1",
		Prompt:         reviewPrompt,
	})
	require.False(t, allFailed)
	require.Contains(t, results[0], "Reviewer 1 cancelled by user")
	require.Equal(t, "report", results[1])
}

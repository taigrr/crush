package question

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestQuestionService_AnswerRacingCancelIsHonoured is the question
// counterpart of PERM-2: an Answer that wins the pending entry must be
// returned even if the ctx is also done.
func TestQuestionService_AnswerRacingCancelIsHonoured(t *testing.T) {
	t.Parallel()
	for range 64 {
		svc := NewQuestionService().(*questionService)
		ctx, cancel := context.WithCancel(t.Context())
		var won bool
		svc.beforeWait = func(req Request) {
			won = svc.Answer(Answer{ID: req.ID, Selected: []string{"yes"}})
			cancel()
		}
		answer, err := svc.Ask(ctx, CreateQuestionRequest{SessionID: "s", ToolCallID: "c", Prompt: "ok?"})
		require.True(t, won)
		require.NoError(t, err)
		require.Equal(t, []string{"yes"}, answer.Selected)
	}
}

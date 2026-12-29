package agent

import (
	"context"
	"errors"
	"log/slog"

	"github.com/taigrr/crush/internal/session"
)

// setStopReason persists how a session's turn is going or ended. It is
// best-effort and runs on a detached context so a canceled turn still
// records its outcome.
func (a *sessionAgent) setStopReason(ctx context.Context, sessionID string, reason session.StopReason) {
	if a.sessions == nil {
		return
	}
	if err := a.sessions.SetStopReason(context.WithoutCancel(ctx), sessionID, reason); err != nil {
		slog.Debug("Failed to set session stop reason", "session_id", sessionID, "reason", reason, "error", err)
	}
}

// finishStopReason records how a turn ended unless another turn already
// owns the session. A turn that handed off (released its active slot,
// released == true) can return after a different turn became active, for
// example when the prompt it dequeued had to queue behind a turn admitted
// in between; writing then would replace that turn's running. The check
// and the write share the dispatch lock, which every admission takes
// before it writes running, so a turn admitted later always writes after.
func (a *sessionAgent) finishStopReason(ctx context.Context, sessionID string, reason session.StopReason, released bool) {
	mu := a.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	if released && a.isSessionActive(sessionID) {
		return
	}
	a.setStopReason(ctx, sessionID, reason)
}

// turnStopReason classifies a finished turn. A canceled parent context
// means the server is shutting down underneath the turn, which is
// recorded as interrupted rather than as a user cancel.
func turnStopReason(ctx context.Context, err error) session.StopReason {
	switch {
	case ctx.Err() != nil:
		return session.StopReasonInterrupted
	case err == nil:
		return session.StopReasonCompleted
	case errors.Is(err, context.Canceled), errors.Is(err, ErrRequestCancelled):
		return session.StopReasonUserCanceled
	default:
		return session.StopReasonError
	}
}

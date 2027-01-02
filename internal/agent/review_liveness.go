package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/message"
)

// reviewerAbandonGrace is how long a cancelled reviewer gets to unwind
// before the review tool stops waiting for it. A tool that ignores its
// context would otherwise hold the parent turn forever.
const reviewerAbandonGrace = 5 * time.Second

// reviewerBookkeepingTimeout bounds post-run work (cost accounting,
// reading partial output) that must not inherit the parent's
// cancellation.
const reviewerBookkeepingTimeout = 10 * time.Second

// reviewRun is one review tool call fanned out to reviewerCount
// reviewers.
type reviewRun struct {
	Agent          SessionAgent
	SessionID      string
	AgentMessageID string
	ToolCallID     string
	Prompt         func(i int) string
	Model          *config.SelectedModel
	// IdleTimeout cancels a reviewer with no activity for this long.
	// Zero disables it.
	IdleTimeout time.Duration
	// Timeout caps each reviewer's run time. Zero disables it.
	Timeout time.Duration
	// checkInterval overrides how often idleness is checked (tests).
	checkInterval time.Duration
	// abandonGrace overrides reviewerAbandonGrace (tests).
	abandonGrace time.Duration
}

// errReviewerTimeout is the cancellation cause for a reviewer that hit a
// deadline.
type errReviewerTimeout struct {
	reason string
}

func (e *errReviewerTimeout) Error() string { return e.reason }

// reviewerActivity tracks the latest progress of one reviewer's child
// session.
type reviewerActivity struct {
	mu       sync.Mutex
	last     time.Time
	lastTool string
}

func (a *reviewerActivity) touch(tool string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.last = time.Now()
	if tool != "" {
		a.lastTool = tool
	}
}

func (a *reviewerActivity) snapshot() (time.Time, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.last, a.lastTool
}

// runReviewers runs every reviewer in parallel, each under its own
// liveness deadlines, and returns one report section per reviewer. A
// failure, timeout, or cancellation in one reviewer never affects the
// others. allFailed is true only when no reviewer produced a report.
func (c *coordinator) runReviewers(ctx context.Context, run reviewRun) (results []string, allFailed bool) {
	results = make([]string, reviewerCount)
	failures := make([]bool, reviewerCount)
	var wg sync.WaitGroup
	for i := range reviewerCount {
		wg.Go(func() {
			results[i], failures[i] = c.runReviewer(ctx, run, i)
		})
	}
	wg.Wait()
	for _, failed := range failures {
		if !failed {
			return results, false
		}
	}
	return results, true
}

// runReviewer runs reviewer i and returns its report section and whether
// it failed.
func (c *coordinator) runReviewer(ctx context.Context, run reviewRun, i int) (string, bool) {
	toolCallID := reviewSubToolCallID(run.ToolCallID, i)
	childID := c.sessions.CreateAgentToolSessionID(run.AgentMessageID, toolCallID)

	reviewerCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if run.Timeout > 0 {
		var stop context.CancelFunc
		reviewerCtx, stop = context.WithTimeoutCause(reviewerCtx, run.Timeout, &errReviewerTimeout{
			reason: fmt.Sprintf("exceeded the %s reviewer time limit", run.Timeout),
		})
		defer stop()
	}

	activity := &reviewerActivity{}
	activity.touch("")
	if run.IdleTimeout > 0 && c.messages != nil {
		c.watchReviewer(reviewerCtx, cancel, run, childID, activity)
	}

	type outcome struct {
		content string
		isError bool
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		resp, err := c.runSubAgent(reviewerCtx, subAgentParams{
			Agent:            run.Agent,
			SessionID:        run.SessionID,
			AgentMessageID:   run.AgentMessageID,
			ToolCallID:       toolCallID,
			Prompt:           run.Prompt(i),
			SessionTitle:     fmt.Sprintf("Adversarial Review %d", i+1),
			Model:            run.Model,
			UseWorkerDefault: true,
		})
		done <- outcome{content: resp.Content, isError: resp.IsError, err: err}
	}()

	var out outcome
	select {
	case out = <-done:
	case <-reviewerCtx.Done():
		select {
		case out = <-done:
		case <-time.After(cmp.Or(run.abandonGrace, reviewerAbandonGrace)):
			out = outcome{err: context.Cause(reviewerCtx)}
		}
	}

	// A reviewer that finished keeps its report even if the parent or
	// a deadline fired while it was wrapping up.
	if out.err == nil && !out.isError {
		return out.content, false
	}

	var timeout *errReviewerTimeout
	if errors.As(context.Cause(reviewerCtx), &timeout) {
		msg := fmt.Sprintf("_Reviewer %d timed out: %s._", i+1, timeout.reason)
		if partial := c.reviewerPartialText(childID); partial != "" {
			msg += "\n\nPartial output before the timeout:\n\n" + partial
		}
		return msg, true
	}

	detail := out.content
	if out.err != nil {
		detail = out.err.Error()
	}
	// The child session was cancelled on its own (e.g. from the
	// coordinator) while the parent turn kept going.
	if ctx.Err() == nil && strings.Contains(detail, context.Canceled.Error()) {
		return fmt.Sprintf("_Reviewer %d cancelled by user._", i+1), true
	}
	return fmt.Sprintf("_Reviewer failed: %s_", detail), true
}

// watchReviewer records activity in the reviewer's child session and
// cancels the reviewer once it has been idle for run.IdleTimeout.
// Message writes cover streamed output and tool starts and finishes, so
// a reviewer stuck in a hung tool call or on a silent provider goes
// idle.
func (c *coordinator) watchReviewer(ctx context.Context, cancel context.CancelCauseFunc, run reviewRun, childID string, activity *reviewerActivity) {
	events := c.messages.Subscribe(ctx)
	interval := run.checkInterval
	if interval <= 0 {
		interval = min(run.IdleTimeout/4, 10*time.Second)
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-events:
				if !ok {
					return
				}
				if ev.Payload.SessionID != childID {
					continue
				}
				activity.touch(latestToolName(ev.Payload))
			case <-ticker.C:
				last, tool := activity.snapshot()
				idleFor := time.Since(last)
				if idleFor < run.IdleTimeout {
					continue
				}
				what := "last activity"
				if tool != "" {
					what = "last activity: " + tool
				}
				cancel(&errReviewerTimeout{reason: fmt.Sprintf(
					"no activity for %s (%s, %s ago)", run.IdleTimeout, what, idleFor.Truncate(time.Second),
				)})
				return
			}
		}
	}()
}

// latestToolName returns the name of the last tool call in msg, if any.
func latestToolName(msg message.Message) string {
	calls := msg.ToolCalls()
	if len(calls) == 0 {
		return ""
	}
	return calls[len(calls)-1].Name
}

// reviewerPartialText returns the assistant text a reviewer produced
// before it was stopped.
func (c *coordinator) reviewerPartialText(childID string) string {
	if c.messages == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), reviewerBookkeepingTimeout)
	defer cancel()
	_ = c.messages.FlushAll(ctx)
	msgs, err := c.messages.List(ctx, childID)
	if err != nil {
		return ""
	}
	var parts []string
	for _, msg := range msgs {
		if msg.Role != message.Assistant {
			continue
		}
		if text := strings.TrimSpace(msg.Content().Text); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

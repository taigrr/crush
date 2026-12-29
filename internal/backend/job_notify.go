package backend

import (
	"context"
	"errors"
	"time"

	"github.com/taigrr/crush/internal/permission"
	"github.com/taigrr/crush/internal/proto"
)

// jobNotifyRetryDelay spaces retries while the owning workspace finishes
// closing, so the notice lands on its reattached successor.
const (
	jobNotifyRetryDelay = 100 * time.Millisecond
	jobNotifyAttempts   = 50
)

// NotifySession queues a background job's completion notice as a plain
// user turn on sessionID, under the run policy carried by ctx.
//
// Background jobs are process-wide and can outlive the workspace that
// started them. When that workspace has gone to sleep (or is closing),
// the notice wakes it the way a swarm send does: the session is
// resolved by ID across detached workspaces and its workspace is
// reattached, instead of the notice being dropped.
func (b *Backend) NotifySession(ctx context.Context, workspaceID, sessionID, text string) error {
	msg := proto.AgentMessage{
		SessionID:        sessionID,
		Prompt:           text,
		PermissionPolicy: proto.PermissionPolicy(permission.PolicyFromContext(ctx)),
	}
	err := b.SendMessage(workspaceID, msg)
	for attempt := 0; isWorkspaceGone(err) && attempt < jobNotifyAttempts; attempt++ {
		if errors.Is(err, ErrWorkspaceClosing) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(jobNotifyRetryDelay):
			}
		}
		target, lookupErr := b.lookupSwarmAddress(ctx, sessionID, false, true)
		if lookupErr != nil {
			return errors.Join(err, lookupErr)
		}
		if target.WorkspaceID == "" {
			return err
		}
		workspaceID = target.WorkspaceID
		err = b.SendMessage(workspaceID, msg)
	}
	return err
}

func isWorkspaceGone(err error) bool {
	return errors.Is(err, ErrWorkspaceNotFound) || errors.Is(err, ErrWorkspaceClosing)
}

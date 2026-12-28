package permission

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestPermissionService_GrantPersistentUsesStoredRequest documents
// PERM-1: the persistent grant key must come from the server-minted
// request, not the client-supplied routing fields.
func TestPermissionService_GrantPersistentUsesStoredRequest(t *testing.T) {
	t.Parallel()
	svc := NewPermissionService("/tmp", false, nil).(*permissionService)
	requests := svc.Subscribe(t.Context())

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan bool, 1)
	go func() {
		granted, _ := svc.Request(ctx, CreatePermissionRequest{
			SessionID:  "session-a",
			ToolCallID: "call-a",
			ToolName:   "view",
			Action:     "read",
			Path:       "/tmp",
		})
		done <- granted
	}()

	req := waitForRequest(t, requests, "call-a")
	forged := req
	forged.SessionID = "session-b"
	forged.ToolName = "bash"
	forged.Action = "execute"
	forged.Path = "/"
	require.True(t, svc.GrantPersistent(forged))
	require.True(t, <-done)

	_, forgedStored := svc.sessionPermissions.Get(PermissionKey{
		SessionID: "session-b", ToolName: "bash", Action: "execute", Path: "/",
	})
	require.False(t, forgedStored, "grant must not be keyed on client-supplied fields")
	_, trusted := svc.sessionPermissions.Get(PermissionKey{
		SessionID: req.SessionID, ToolName: req.ToolName, Action: req.Action, Path: req.Path,
	})
	require.True(t, trusted, "grant must be keyed on the stored request")
}

// TestPermissionService_GrantRacingCancelIsHonoured reproduces PERM-2:
// Grant wins the pending entry while the turn's ctx is also done. Go's
// select may then pick ctx.Done, so the tool was denied even though
// clients were told it was granted.
func TestPermissionService_GrantRacingCancelIsHonoured(t *testing.T) {
	t.Parallel()
	for range 64 {
		svc := NewPermissionService("/tmp", false, nil).(*permissionService)
		ctx, cancel := context.WithCancel(t.Context())
		var won bool
		svc.beforeWait = func(req PermissionRequest) {
			won = svc.Grant(req)
			cancel()
		}
		granted, err := svc.Request(ctx, CreatePermissionRequest{
			SessionID: "s", ToolCallID: "c", ToolName: "view", Action: "read", Path: "/tmp",
		})
		require.True(t, won)
		require.NoError(t, err)
		require.True(t, granted, "announced grant must reach the tool")
	}
}

// TestPermissionService_CancelUnblocksQueuedRequest reproduces PERM-3:
// a request queued behind a pending sibling in the same session must
// return when its ctx is cancelled, not block on the session lock.
func TestPermissionService_CancelUnblocksQueuedRequest(t *testing.T) {
	t.Parallel()
	svc := NewPermissionService("/tmp", false, nil)
	requests := svc.Subscribe(t.Context())

	ctxA, cancelA := context.WithCancel(t.Context())
	defer cancelA()
	go func() {
		_, _ = svc.Request(ctxA, CreatePermissionRequest{
			SessionID: "s", ToolCallID: "call-a", ToolName: "view", Action: "read", Path: "/tmp",
		})
	}()
	waitForRequest(t, requests, "call-a")

	ctxB, cancelB := context.WithCancel(t.Context())
	cancelB()
	done := make(chan error, 1)
	go func() {
		granted, err := svc.Request(ctxB, CreatePermissionRequest{
			SessionID: "s", ToolCallID: "call-b", ToolName: "view", Action: "read", Path: "/tmp",
		})
		require.False(t, granted)
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled request stayed blocked behind its pending sibling")
	}
}

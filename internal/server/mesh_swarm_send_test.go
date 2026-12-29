package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/backend"
)

// SW-1: the owning node delivers the message but its reply does not
// arrive before the send deadline. The caller must not see a plain
// failure (which invites a duplicate resend and, for address=new,
// archives a live session); the outcome is unknown.
func TestRequestSwarmSend_TimeoutAfterDeliveryIsUnknown(t *testing.T) {
	t.Parallel()
	delivered := false
	_, err := requestSwarmSend(t.Context(), time.Millisecond, func(ctx context.Context) (*nats.Msg, error) {
		delivered = true
		<-ctx.Done()
		return nil, ctx.Err()
	})
	require.True(t, delivered)
	require.Error(t, err)
	require.False(t, errors.Is(err, context.DeadlineExceeded), "a send timeout must not look like the caller's own cancellation: %v", err)
	require.ErrorIs(t, err, backend.ErrSwarmDeliveryUnknown)
}

// The caller's own cancellation still propagates as a context error.
func TestRequestSwarmSend_CallerCancelPropagates(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := requestSwarmSend(ctx, time.Minute, func(ctx context.Context) (*nats.Msg, error) {
		return nil, ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
}

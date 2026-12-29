package pubsub

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestPublishMustDeliverCountsCtxAbortSkips covers PS-2: when the
// publisher's ctx ends mid-fan-out, every subscriber that did not get
// the event must be counted as a must-deliver drop.
func TestPublishMustDeliverCountsCtxAbortSkips(t *testing.T) {
	t.Parallel()

	b := NewBrokerWithOptions[int](1)
	defer b.Shutdown()
	b.SetMustDeliverTimeout(time.Hour)

	for range 2 {
		b.Subscribe(t.Context())
	}
	// Fill both buffers so the fast path fails for each subscriber.
	b.Publish(UpdatedEvent, 0)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	b.PublishMustDeliver(ctx, UpdatedEvent, 1)

	require.Equal(t, uint64(2), b.MustDeliverDropCount())
}

// TestPublishMustDeliverWaitsForLiveSubscriber covers PS-2: with
// [MustDeliverNoTimeout] an event is never dropped for a subscriber that
// is still subscribed, however long it takes to drain.
func TestPublishMustDeliverWaitsForLiveSubscriber(t *testing.T) {
	t.Parallel()

	b := NewBrokerWithOptions[int](1)
	defer b.Shutdown()
	b.SetMustDeliverTimeout(MustDeliverNoTimeout)

	sub := b.Subscribe(t.Context())
	b.Publish(UpdatedEvent, 0)

	published := make(chan struct{})
	go func() {
		defer close(published)
		b.PublishMustDeliver(t.Context(), UpdatedEvent, 1)
	}()

	// Stall past the default timeout before reading.
	select {
	case <-published:
		t.Fatal("PublishMustDeliver returned while the live subscriber was full")
	case <-time.After(3 * defaultMustDeliverTimeout):
	}

	require.Equal(t, 0, (<-sub).Payload)
	require.Equal(t, 1, (<-sub).Payload)
	<-published
	require.Zero(t, b.MustDeliverDropCount())
}

// TestPublishMustDeliverReleasedByUnsubscribe checks that an unbounded
// must-deliver send gives up when the subscriber leaves. Whether the
// cancel lands before or during the blocking send, at most one drop is
// counted and the publisher never hangs.
func TestPublishMustDeliverReleasedByUnsubscribe(t *testing.T) {
	t.Parallel()

	b := NewBrokerWithOptions[int](1)
	defer b.Shutdown()
	b.SetMustDeliverTimeout(MustDeliverNoTimeout)

	subCtx, cancel := context.WithCancel(t.Context())
	b.Subscribe(subCtx)
	b.Publish(UpdatedEvent, 0)

	published := make(chan struct{})
	go func() {
		defer close(published)
		b.PublishMustDeliver(t.Context(), UpdatedEvent, 1)
	}()
	cancel()
	<-published
	require.LessOrEqual(t, b.MustDeliverDropCount(), uint64(1))
}

// TestShutdownConcurrent covers PS-3: concurrent Shutdown calls must not
// close b.done twice.
func TestShutdownConcurrent(t *testing.T) {
	t.Parallel()

	for range 2000 {
		b := NewBroker[int]()
		start := make(chan struct{})
		panics := make(chan any, 2)
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				defer func() { panics <- recover() }()
				<-start
				b.Shutdown()
			})
		}
		close(start)
		wg.Wait()
		close(panics)
		for recovered := range panics {
			require.Nil(t, recovered)
		}
	}
}

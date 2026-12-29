// Package pubsub provides a lightweight in-process broker for fan-out
// event delivery between services and the UI.
//
// Delivery semantics:
//
//   - [Broker.Publish] is best-effort and lossy under contention. If a
//     subscriber's channel is full, the event is dropped for that
//     subscriber, a warning is logged, and a counter is incremented.
//     This is the right choice for high-frequency intermediate updates
//     (e.g. streaming token deltas) where only the latest state
//     matters.
//
//   - [Broker.PublishMustDeliver] is bounded-blocking. For each
//     subscriber it first tries a non-blocking send, then falls back to
//     a per-subscriber blocking send with a hard timeout. On timeout the
//     event is dropped for that subscriber, an error is logged, and the
//     must-deliver drop counter is incremented. The publisher never
//     blocks indefinitely. This is the right choice for terminal events
//     (finish, tool result, error, cancel) that must not be silently
//     coalesced away. A broker configured with [MustDeliverNoTimeout]
//     never drops a must-deliver event for a subscriber that is still
//     subscribed: it waits until the event is delivered, the
//     subscriber unsubscribes, the broker shuts down, or the
//     publisher's ctx ends. Every subscriber that misses the event is
//     counted, including those skipped because the publisher's ctx
//     ended mid-fan-out.
//
// Drop counters ([Broker.DropCount], [Broker.MustDeliverDropCount]) are
// exposed so callers can surface saturation in telemetry.
package pubsub

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// bufferSize is the per-subscriber channel capacity for any broker
	// created via NewBroker. Publish is non-blocking, so a full buffer
	// drops events (with a warning log); sized to cover a long
	// streaming assistant turn (~one UpdatedEvent per token) even under
	// TUI render stalls.
	bufferSize = 4096

	// defaultMustDeliverTimeout is the per-subscriber upper bound on how
	// long [Broker.PublishMustDeliver] will block waiting for buffer
	// space before giving up on that subscriber.
	defaultMustDeliverTimeout = 50 * time.Millisecond
)

// MustDeliverNoTimeout, passed to [Broker.SetMustDeliverTimeout], makes
// [Broker.PublishMustDeliver] wait for a full subscriber for as long as
// it stays subscribed.
const MustDeliverNoTimeout time.Duration = -1

type Broker[T any] struct {
	subs                 map[chan Event[T]]<-chan struct{}
	mu                   sync.RWMutex
	done                 chan struct{}
	shutdownOnce         sync.Once
	subCount             int
	channelBufferSize    int
	mustDeliverTimeout   time.Duration
	dropCount            atomic.Uint64
	mustDeliverDropCount atomic.Uint64
}

func NewBroker[T any]() *Broker[T] {
	return NewBrokerWithOptions[T](bufferSize)
}

func NewBrokerWithOptions[T any](channelBufferSize int) *Broker[T] {
	return &Broker[T]{
		subs:               make(map[chan Event[T]]<-chan struct{}),
		done:               make(chan struct{}),
		channelBufferSize:  channelBufferSize,
		mustDeliverTimeout: defaultMustDeliverTimeout,
	}
}

// SetMustDeliverTimeout overrides the per-subscriber timeout used by
// [Broker.PublishMustDeliver]. A zero or negative value resets to the
// default; [MustDeliverNoTimeout] disables the timeout.
func (b *Broker[T]) SetMustDeliverTimeout(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if d == 0 || (d < 0 && d != MustDeliverNoTimeout) {
		b.mustDeliverTimeout = defaultMustDeliverTimeout
		return
	}
	b.mustDeliverTimeout = d
}

// Shutdown closes every subscriber channel. It is safe to call more than
// once and from multiple goroutines.
func (b *Broker[T]) Shutdown() {
	b.shutdownOnce.Do(b.shutdown)
}

func (b *Broker[T]) shutdown() {
	// Close done before taking the lock so a PublishMustDeliver blocked
	// under the read lock returns and lets Shutdown proceed.
	close(b.done)

	b.mu.Lock()
	defer b.mu.Unlock()

	for ch := range b.subs {
		delete(b.subs, ch)
		close(ch)
	}

	b.subCount = 0
}

func (b *Broker[T]) Subscribe(ctx context.Context) <-chan Event[T] {
	b.mu.Lock()
	defer b.mu.Unlock()

	select {
	case <-b.done:
		ch := make(chan Event[T])
		close(ch)
		return ch
	default:
	}

	sub := make(chan Event[T], b.channelBufferSize)
	b.subs[sub] = ctx.Done()
	b.subCount++

	go func() {
		<-ctx.Done()

		b.mu.Lock()
		defer b.mu.Unlock()

		select {
		case <-b.done:
			return
		default:
		}

		delete(b.subs, sub)
		close(sub)
		b.subCount--
	}()

	return sub
}

func (b *Broker[T]) GetSubscriberCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.subCount
}

// DropCount returns the cumulative number of events dropped by
// [Broker.Publish] because a subscriber's channel was full.
func (b *Broker[T]) DropCount() uint64 {
	return b.dropCount.Load()
}

// MustDeliverDropCount returns the cumulative number of events dropped
// by [Broker.PublishMustDeliver] after the per-subscriber timeout
// expired.
func (b *Broker[T]) MustDeliverDropCount() uint64 {
	return b.mustDeliverDropCount.Load()
}

// Publish delivers an event to every active subscriber.
//
// Delivery is non-blocking and lossy: if a subscriber's channel is full
// the event is dropped for that subscriber, a warning is logged, and
// [Broker.DropCount] is incremented. Use [Broker.PublishMustDeliver]
// for events that must not be silently dropped.
func (b *Broker[T]) Publish(t EventType, payload T) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	select {
	case <-b.done:
		return
	default:
	}

	event := Event[T]{Type: t, Payload: payload}

	for sub := range b.subs {
		select {
		case sub <- event:
		default:
			// Channel is full, subscriber is slow — skip this event.
			// Lossy by design; counted and logged so saturation is
			// observable.
			b.dropCount.Add(1)
			slog.Warn("Pubsub buffer full; dropping event", "type", t)
		}
	}
}

// PublishMustDeliver delivers an event with bounded-blocking semantics.
// For each subscriber it first attempts a non-blocking send, then falls
// back to a blocking send bounded by a per-subscriber timeout (default
// [defaultMustDeliverTimeout], or none with [MustDeliverNoTimeout]).
// The wait also ends when that subscriber unsubscribes or the broker
// shuts down. Each subscriber that misses the event, including those
// skipped because ctx ended, increments [Broker.MustDeliverDropCount]
// and is logged.
//
// Use this for terminal events that must reach subscribers (finish,
// tool result, error, cancel). Callers must still tolerate rare drops
// after timeout — recovery is the subscriber's responsibility (e.g. a
// re-fetch on the next session-visible event).
func (b *Broker[T]) PublishMustDeliver(ctx context.Context, t EventType, payload T) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	select {
	case <-b.done:
		return
	default:
	}

	event := Event[T]{Type: t, Payload: payload}
	timeout := b.mustDeliverTimeout

	remaining := len(b.subs)
	for sub, gone := range b.subs {
		// Fast path: non-blocking send.
		select {
		case sub <- event:
			remaining--
			continue
		default:
		}

		// Slow path: blocking send, bounded unless timeout is disabled.
		var timer *time.Timer
		var expired <-chan time.Time
		if timeout != MustDeliverNoTimeout {
			timer = time.NewTimer(timeout)
			expired = timer.C
		}
		delivered := b.sendMustDeliver(ctx, sub, gone, event, expired, remaining)
		if timer != nil {
			timer.Stop()
		}
		if !delivered {
			return
		}
		remaining--
	}
}

// sendMustDeliver performs the blocking send of PublishMustDeliver for
// one subscriber. It returns false when the whole fan-out must stop.
func (b *Broker[T]) sendMustDeliver(
	ctx context.Context,
	sub chan Event[T],
	gone <-chan struct{},
	event Event[T],
	expired <-chan time.Time,
	remaining int,
) bool {
	t := event.Type
	select {
	case sub <- event:
	case <-expired:
		b.mustDeliverDropCount.Add(1)
		slog.Error("PublishMustDeliver timed out delivering event",
			"type", t)
	case <-gone:
		b.mustDeliverDropCount.Add(1)
		slog.Debug("PublishMustDeliver subscriber left before delivery", "type", t)
	case <-b.done:
		return false
	case <-ctx.Done():
		b.mustDeliverDropCount.Add(uint64(remaining))
		slog.Error("PublishMustDeliver aborted; event not delivered",
			"type", t, "subscribers", remaining, "error", ctx.Err())
		return false
	}
	return true
}

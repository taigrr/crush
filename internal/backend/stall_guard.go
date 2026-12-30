package backend

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// ErrDataDirUnavailable reports that reading a workspace's data directory
// did not finish in time, or that an earlier read of it is still stuck.
var ErrDataDirUnavailable = errors.New("workspace data directory unavailable")

const (
	// defaultPeekTimeout bounds a read-only session listing of one
	// detached workspace.
	defaultPeekTimeout = 3 * time.Second
	// defaultReplicaReadTimeout bounds one replication read of a
	// detached workspace's database.
	defaultReplicaReadTimeout = 10 * time.Second
)

// stallGuard runs filesystem-bound work with a deadline the caller always
// gets back from, even when the underlying syscall never returns (macOS
// can block open(2) on a removable volume indefinitely while it waits on
// a privacy prompt). At most one call per key is in flight: callers queue
// behind it in arrival order until their own deadline (which includes the
// time spent queued), and once it has outlived the timeout the key counts
// as stuck and callers fail fast until it finishes. So a wedged path
// costs one goroutine, not one per request.
type stallGuard struct {
	timeout time.Duration
	mu      sync.Mutex
	keys    map[string]*guardKey
	// Test seams: onWait runs when a caller starts queueing, onWake when
	// a queued caller stops waiting.
	onWait, onWake func()
}

// guardKey is one key's in-flight call and the callers queued behind it.
type guardKey struct {
	cur     *guardCall
	waiters []*guardWaiter
}

type guardCall struct {
	start time.Time
}

// guardWaiter is a queued caller; release hands it the slot by setting
// call and closing ready.
type guardWaiter struct {
	ready chan struct{}
	call  *guardCall
}

type guardResult[T any] struct {
	val T
	err error
}

func (g *stallGuard) limit() time.Duration {
	if g.timeout > 0 {
		return g.timeout
	}
	return defaultPeekTimeout
}

func newGuardCall() *guardCall {
	return &guardCall{start: time.Now()}
}

// acquire claims key's slot, queueing in arrival order behind the
// in-flight call until ctx expires. It fails fast when the in-flight
// call is stuck.
func (g *stallGuard) acquire(ctx context.Context, key string) (*guardCall, error) {
	limit := g.limit()
	g.mu.Lock()
	if g.keys == nil {
		g.keys = map[string]*guardKey{}
	}
	state, ok := g.keys[key]
	if !ok {
		call := newGuardCall()
		g.keys[key] = &guardKey{cur: call}
		g.mu.Unlock()
		return call, nil
	}
	if stuckFor := time.Since(state.cur.start); stuckFor >= limit {
		g.mu.Unlock()
		return nil, fmt.Errorf("%w: %s: still blocked after %s", ErrDataDirUnavailable, key, stuckFor.Round(time.Second))
	}
	waiter := &guardWaiter{ready: make(chan struct{})}
	state.waiters = append(state.waiters, waiter)
	g.mu.Unlock()
	if g.onWait != nil {
		g.onWait()
	}
	select {
	case <-waiter.ready:
		if g.onWake != nil {
			g.onWake()
		}
		return waiter.call, nil
	case <-ctx.Done():
	}
	g.mu.Lock()
	select {
	case <-waiter.ready:
		// Handed the slot as the deadline passed: pass it on.
		g.mu.Unlock()
		g.release(key, waiter.call)
	default:
		state.waiters = slices.DeleteFunc(state.waiters, func(w *guardWaiter) bool { return w == waiter })
		g.mu.Unlock()
	}
	return nil, fmt.Errorf("%w: %s: timed out after %s", ErrDataDirUnavailable, key, limit)
}

// release ends call and hands key's slot to the longest-waiting caller.
func (g *stallGuard) release(key string, call *guardCall) {
	g.mu.Lock()
	if state, ok := g.keys[key]; ok && state.cur == call {
		if len(state.waiters) == 0 {
			delete(g.keys, key)
		} else {
			next := state.waiters[0]
			state.waiters = state.waiters[1:]
			next.call = newGuardCall()
			state.cur = next.call
			close(next.ready)
		}
	}
	g.mu.Unlock()
}

// guarded runs fn for key under g. fn gets a context that expires with
// the caller's deadline; when it ignores it, the caller still returns.
func guarded[T any](ctx context.Context, g *stallGuard, key string, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	limit := g.limit()
	ctx, cancel := context.WithTimeout(ctx, limit)
	// Only the caller cancels: were fn's goroutine to cancel when done,
	// the select below could see both res and ctx.Done ready and report
	// a finished call as timed out.
	defer cancel()
	call, err := g.acquire(ctx, key)
	if err != nil {
		return zero, err
	}
	res := make(chan guardResult[T], 1)
	go func() {
		defer g.release(key, call)
		val, err := fn(ctx)
		res <- guardResult[T]{val: val, err: err}
	}()
	select {
	case r := <-res:
		return r.val, r.err
	case <-ctx.Done():
		select {
		case r := <-res:
			return r.val, r.err
		default:
		}
		return zero, fmt.Errorf("%w: %s: timed out after %s", ErrDataDirUnavailable, key, limit)
	}
}

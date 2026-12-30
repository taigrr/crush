package backend

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A call that finished must never be reported as timed out, even when
// its goroutine is done before the caller waits for it.
func TestGuardedFinishedCallIsNotATimeout(t *testing.T) {
	t.Parallel()
	var g stallGuard
	for i := range 5000 {
		done := make(chan struct{})
		got, err := guarded(t.Context(), &g, "k", func(context.Context) (int, error) {
			defer close(done)
			return i, nil
		})
		require.NoError(t, err)
		require.Equal(t, i, got)
		<-done
		runtime.Gosched()
	}
}

// TestGuardedQueueIsFIFO reproduces BC-2: when the in-flight call ends,
// the caller already queued must get the slot before a caller that
// arrives later, or it can time out though no call ran past the limit.
func TestGuardedQueueIsFIFO(t *testing.T) {
	t.Parallel()
	g := stallGuard{timeout: 500 * time.Millisecond}
	waiting := make(chan struct{}, 3)
	g.onWait = func() { waiting <- struct{}{} }

	firstStarted, firstRelease := make(chan struct{}), make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		_, err := guarded(t.Context(), &g, "k", func(context.Context) (int, error) {
			close(firstStarted)
			<-firstRelease
			return 1, nil
		})
		firstDone <- err
	}()

	lateStarted, lateRelease := make(chan struct{}), make(chan struct{})
	lateDone := make(chan error, 1)
	g.onWake = func() {
		g.onWake = nil
		go func() {
			_, err := guarded(t.Context(), &g, "k", func(context.Context) (int, error) {
				close(lateStarted)
				<-lateRelease
				return 3, nil
			})
			lateDone <- err
		}()
		select {
		case <-lateStarted:
		case <-waiting:
		}
	}

	secondDone := make(chan error, 1)
	go func() {
		<-firstStarted
		_, err := guarded(t.Context(), &g, "k", func(context.Context) (int, error) { return 2, nil })
		secondDone <- err
	}()
	<-waiting
	close(firstRelease)
	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone, "the queued caller must not lose the slot to a later arrival")
	close(lateRelease)
	require.NoError(t, <-lateDone)
}

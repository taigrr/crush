package workspace

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStateCacheServesStaleAndRefreshesInBackground(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	var value atomic.Int32
	value.Store(1)
	notified := make(chan struct{}, 4)
	c := &stateCache{notify: func() { notified <- struct{}{} }}
	fetch := func() (any, error) {
		calls.Add(1)
		return int(value.Load()), nil
	}

	v, ok := c.get("k", fetch)
	require.True(t, ok)
	require.Equal(t, 1, v)

	// Fresh: no network.
	v, _ = c.get("k", fetch)
	require.Equal(t, 1, v)
	require.EqualValues(t, 1, calls.Load())

	// After an event the old value is served immediately while a
	// background refresh fetches the new one and pings the UI.
	value.Store(2)
	c.invalidate()
	start := time.Now()
	v, _ = c.get("k", fetch)
	require.Equal(t, 1, v)
	require.Less(t, time.Since(start), 50*time.Millisecond)
	select {
	case <-notified:
	case <-time.After(time.Second):
		t.Fatal("no refresh notification")
	}
	v, _ = c.get("k", fetch)
	require.Equal(t, 2, v)

	// A failing first fetch reports !ok and is retried next time.
	_, ok = c.get("bad", func() (any, error) { return nil, errors.New("down") })
	require.False(t, ok)
	v, ok = c.get("bad", func() (any, error) { return true, nil })
	require.True(t, ok)
	require.Equal(t, true, v)
}

// TestStateCacheRefreshDoesNotClearNewerInvalidate covers WS-3: a
// refresh whose fetch started before an invalidate() must not store its
// pre-event value as fresh.
func TestStateCacheRefreshDoesNotClearNewerInvalidate(t *testing.T) {
	t.Parallel()
	refreshed := make(chan struct{})
	c := &stateCache{afterRefresh: func() { close(refreshed) }}
	c.set("k", 1)
	c.invalidate()

	started := make(chan struct{})
	release := make(chan struct{})
	v, ok := c.get("k", func() (any, error) {
		close(started)
		<-release
		return 2, nil
	})
	require.True(t, ok)
	require.Equal(t, 1, v)
	<-started
	c.invalidate()
	close(release)
	<-refreshed

	c.mu.Lock()
	defer c.mu.Unlock()
	require.True(t, c.entries["k"].stale, "pre-event fetch was stored as fresh")
	require.False(t, c.entries["k"].refreshing)
}

// TestStateCacheRefreshDoesNotOverwriteNewerSet covers the same race
// against a local set().
func TestStateCacheRefreshDoesNotOverwriteNewerSet(t *testing.T) {
	t.Parallel()
	refreshed := make(chan struct{})
	c := &stateCache{afterRefresh: func() { close(refreshed) }}
	c.set("k", 1)
	c.invalidate()

	started := make(chan struct{})
	release := make(chan struct{})
	_, _ = c.get("k", func() (any, error) {
		close(started)
		<-release
		return 2, nil
	})
	<-started
	c.set("k", 3)
	close(release)
	<-refreshed

	c.mu.Lock()
	defer c.mu.Unlock()
	require.Equal(t, 3, c.entries["k"].val, "stale fetch overwrote a newer set")
	require.False(t, c.entries["k"].stale)
}

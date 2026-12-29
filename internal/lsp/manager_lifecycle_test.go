package lsp

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/charmbracelet/x/powernap/pkg/lsp/protocol"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/csync"
)

type fakeServers struct {
	mu     sync.Mutex
	made   []*Client
	closed map[*Client]bool
}

func (f *fakeServers) newClient(name string, cfg config.LSPConfig) (*Client, error) {
	client := &Client{
		name:        name,
		config:      cfg,
		diagnostics: csync.NewVersionedMap[protocol.DocumentURI, []protocol.Diagnostic](),
		openFiles:   csync.NewMap[string, *OpenFileInfo](),
	}
	client.serverState.Store(StateStopped)
	f.mu.Lock()
	f.made = append(f.made, client)
	f.mu.Unlock()
	return client, nil
}

func (f *fakeServers) close(_ context.Context, client *Client) {
	f.mu.Lock()
	f.closed[client] = true
	f.mu.Unlock()
}

func (f *fakeServers) live() []*Client {
	f.mu.Lock()
	defer f.mu.Unlock()
	var live []*Client
	for _, client := range f.made {
		if !f.closed[client] {
			live = append(live, client)
		}
	}
	return live
}

func newFakeManager(fake *fakeServers) *Manager {
	return &Manager{
		clients:  csync.NewMap[string, *Client](),
		callback: func(string, *Client) {},
		hooks: lifecycleHooks{
			newClient:   fake.newClient,
			initialize:  func(context.Context, *Client) error { return nil },
			waitReady:   func(context.Context, *Client) error { return nil },
			closeClient: fake.close,
		},
	}
}

// TestLaunchConcurrentKeepsOneServer reproduces LSP-1: a second launch that
// runs right after the first publishes its client must not start another
// server for the same name.
func TestLaunchConcurrentKeepsOneServer(t *testing.T) {
	t.Parallel()

	fake := &fakeServers{closed: map[*Client]bool{}}
	manager := newFakeManager(fake)

	secondDone := make(chan struct{})
	var first atomic.Bool
	manager.hooks.afterPublish = func(*Client) {
		if !first.CompareAndSwap(false, true) {
			return
		}
		go func() {
			defer close(secondDone)
			manager.launch(t.Context(), "gopls", config.LSPConfig{})
		}()
		<-secondDone
	}

	manager.launch(t.Context(), "gopls", config.LSPConfig{})
	<-secondDone

	live := fake.live()
	require.Len(t, live, 1, "only one LSP server may stay alive per name")
	stored, ok := manager.clients.Get("gopls")
	require.True(t, ok)
	require.Same(t, live[0], stored)
}

// TestRestartDuringStartupKeepsStateHonest reproduces LSP-2: lsp_restart
// closes the server while startup waits for it to become ready; startup
// must not then mark the closed process Ready.
func TestRestartDuringStartupKeepsStateHonest(t *testing.T) {
	t.Parallel()

	fake := &fakeServers{closed: map[*Client]bool{}}
	manager := newFakeManager(fake)

	inWait := make(chan *Client, 1)
	release := make(chan struct{})
	manager.hooks.waitReady = func(_ context.Context, client *Client) error {
		inWait <- client
		<-release
		return nil
	}

	launchDone := make(chan struct{})
	go func() {
		defer close(launchDone)
		manager.launch(t.Context(), "gopls", config.LSPConfig{})
	}()
	client := <-inWait

	var processAlive atomic.Bool
	processAlive.Store(true)
	var readyWhileClosed atomic.Bool
	client.testHooks = &clientTestHooks{
		closeProcess: func(context.Context) error {
			processAlive.Store(false)
			// Let startup finish while the process is down.
			close(release)
			<-launchDone
			if client.GetServerState() == StateReady && !processAlive.Load() {
				readyWhileClosed.Store(true)
			}
			return nil
		},
		startProcess: func(context.Context) error {
			processAlive.Store(true)
			return nil
		},
		waitReady: func(context.Context) error { return nil },
	}

	require.NoError(t, client.Restart())
	require.False(t, readyWhileClosed.Load(), "startup marked a closed server Ready")
	require.Equal(t, StateReady, client.GetServerState())
	stored, ok := manager.clients.Get("gopls")
	require.True(t, ok)
	require.Same(t, client, stored)
}

// TestFailedStartupKeepsOthersClient covers the other half of LSP-2: a
// failed startup must only remove its own client from the map.
func TestFailedStartupKeepsOthersClient(t *testing.T) {
	t.Parallel()

	fake := &fakeServers{closed: map[*Client]bool{}}
	manager := newFakeManager(fake)

	other, err := fake.newClient("gopls", config.LSPConfig{})
	require.NoError(t, err)
	manager.hooks.initialize = func(context.Context, *Client) error {
		// Someone else replaces the entry while we initialize.
		manager.clients.Set("gopls", other)
		return context.DeadlineExceeded
	}

	manager.launch(t.Context(), "gopls", config.LSPConfig{})
	stored, ok := manager.clients.Get("gopls")
	require.True(t, ok)
	require.Same(t, other, stored)
}

// TestReplacedClientIsStoppedAndNotRevived covers the leak half of LSP-2:
// a start that replaces a failed client stops it, and a restart that
// still holds the old client does not bring its server back.
func TestReplacedClientIsStoppedAndNotRevived(t *testing.T) {
	t.Parallel()

	fake := &fakeServers{closed: map[*Client]bool{}}
	manager := newFakeManager(fake)

	failed, err := fake.newClient("gopls", config.LSPConfig{})
	require.NoError(t, err)
	failed.SetServerState(StateError)
	manager.clients.Set("gopls", failed)

	manager.launch(t.Context(), "gopls", config.LSPConfig{})

	live := fake.live()
	require.Len(t, live, 1)
	require.NotSame(t, failed, live[0])

	var revived atomic.Bool
	failed.testHooks = &clientTestHooks{
		closeProcess: func(context.Context) error { return nil },
		startProcess: func(context.Context) error {
			revived.Store(true)
			return nil
		},
		waitReady: func(context.Context) error { return nil },
	}
	require.ErrorIs(t, failed.Restart(), errClientRetired)
	require.False(t, revived.Load())
}

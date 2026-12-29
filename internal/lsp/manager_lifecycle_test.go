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

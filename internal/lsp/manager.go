// Package lsp provides a manager for Language Server Protocol (LSP) clients.
package lsp

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	powernapconfig "github.com/charmbracelet/x/powernap/pkg/config"
	powernap "github.com/charmbracelet/x/powernap/pkg/lsp"
	"github.com/sourcegraph/jsonrpc2"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/csync"
	"github.com/taigrr/crush/internal/fsext"
)

const unavailableRetryDelay = 30 * time.Second

// Manager handles lazy initialization of LSP clients based on file types.
type Manager struct {
	clients     *csync.Map[string, *Client]
	unavailable *csync.Map[string, time.Time]
	cfg         *config.ConfigStore
	manager     *powernapconfig.Manager
	callback    func(name string, client *Client)
	now         func() time.Time
	hooks       lifecycleHooks
}

// NewManager creates a new LSP manager service.
func NewManager(cfg *config.ConfigStore) *Manager {
	manager := powernapconfig.NewManager()
	manager.LoadDefaults()

	// Merge user-configured LSPs into the manager.
	for name, clientConfig := range cfg.Config().LSP {
		if clientConfig.Disabled {
			slog.Debug("LSP disabled by user config", "name", name)
			manager.RemoveServer(name)
			continue
		}

		// HACK: the user might have the command name in their config instead
		// of the actual name. Find and use the correct name.
		actualName := resolveServerName(manager, name)
		manager.AddServer(actualName, &powernapconfig.ServerConfig{
			Command:     clientConfig.Command,
			Args:        clientConfig.Args,
			Environment: clientConfig.Env,
			FileTypes:   clientConfig.FileTypes,
			RootMarkers: clientConfig.RootMarkers,
			InitOptions: clientConfig.InitOptions,
			Settings:    clientConfig.Options,
		})
	}

	return &Manager{
		clients:     csync.NewMap[string, *Client](),
		unavailable: csync.NewMap[string, time.Time](),
		cfg:         cfg,
		manager:     manager,
		callback:    func(string, *Client) {}, // default no-op callback
		now:         time.Now,
	}
}

// Clients returns the map of LSP clients.
func (s *Manager) Clients() *csync.Map[string, *Client] {
	return s.clients
}

// SetCallback sets a callback that is invoked when a new LSP
// client is successfully started. This allows the coordinator to add LSP tools.
func (s *Manager) SetCallback(cb func(name string, client *Client)) {
	s.callback = cb
}

// TrackConfigured will callback the user-configured LSPs, but will not create
// any clients.
func (s *Manager) TrackConfigured() {
	var wg sync.WaitGroup
	for name := range s.manager.GetServers() {
		if !s.isUserConfigured(name) {
			continue
		}
		wg.Go(func() {
			s.callback(name, nil)
		})
	}
	wg.Wait()
}

// Start starts an LSP server that can handle the given file path.
// If an appropriate LSP is already running, this is a no-op.
func (s *Manager) Start(ctx context.Context, path string) {
	if !fsext.HasPrefix(path, s.cfg.WorkingDir()) {
		return
	}

	var wg sync.WaitGroup
	for name, server := range s.manager.GetServers() {
		wg.Go(func() {
			s.startServer(ctx, name, path, server)
		})
	}
	wg.Wait()
}

// skipAutoStartCommands contains commands that are too generic or ambiguous to
// auto-start without explicit user configuration.
var skipAutoStartCommands = map[string]bool{
	"buck2":   true,
	"buf":     true,
	"cue":     true,
	"dart":    true,
	"deno":    true,
	"dotnet":  true,
	"dprint":  true,
	"gleam":   true,
	"java":    true,
	"julia":   true,
	"koka":    true,
	"node":    true,
	"npx":     true,
	"perl":    true,
	"plz":     true,
	"python":  true,
	"python3": true,
	"R":       true,
	"racket":  true,
	"rome":    true,
	"rubocop": true,
	"ruff":    true,
	"scarb":   true,
	"solc":    true,
	"stylua":  true,
	"swipl":   true,
	"tflint":  true,
}

func (s *Manager) startServer(ctx context.Context, name, filepath string, server *powernapconfig.ServerConfig) {
	var (
		isUserConfigured = s.isUserConfigured(name)
		autoLSP          = s.cfg.Config().Options.AutoLSP
	)
	if !isUserConfigured && autoLSP != nil && !*autoLSP {
		slog.Debug("Auto-start LSP disabled", "name", name)
		return
	}

	cfg := s.buildConfig(name, server)
	if cfg.Disabled {
		return
	}

	if client, ok := s.clients.Get(name); ok {
		switch client.GetServerState() {
		case StateReady, StateWarn, StateStarting, StateDisabled:
			s.callback(name, client)
			// already done, return
			return
		}
	}

	if !isUserConfigured {
		if s.recentlyUnavailable(name) {
			return
		}
		if !commandInstalled(server.Command) {
			slog.Debug("LSP server not installed, skipping", "name", name, "command", server.Command)
			s.markUnavailable(name)
			return
		}
		s.clearUnavailable(name)
		if skipAutoStartCommands[server.Command] {
			slog.Debug("LSP command too generic for auto-start, skipping", "name", name, "command", server.Command)
			return
		}
	}

	// this is the slowest bit, so we do it last.
	if !handles(server, filepath, s.cfg.WorkingDir()) {
		// nothing to do
		return
	}

	s.launch(ctx, name, cfg)
}

// lifecycleHooks are test seams around the parts of a client's lifecycle
// that talk to a real server process. Nil fields use the real behavior.
type lifecycleHooks struct {
	newClient    func(name string, cfg config.LSPConfig) (*Client, error)
	initialize   func(ctx context.Context, client *Client) error
	waitReady    func(ctx context.Context, client *Client) error
	closeClient  func(ctx context.Context, client *Client)
	afterPublish func(client *Client)
}

func (s *Manager) newClient(name string, cfg config.LSPConfig) (*Client, error) {
	if s.hooks.newClient != nil {
		return s.hooks.newClient(name, cfg)
	}
	return New(name, cfg, s.cfg.Resolver(), s.cfg.WorkingDir(), s.cfg.Config().Options.DebugLSP)
}

func (s *Manager) initialize(ctx context.Context, client *Client) error {
	if s.hooks.initialize != nil {
		return s.hooks.initialize(ctx, client)
	}
	_, err := client.Initialize(ctx, s.cfg.WorkingDir())
	return err
}

func (s *Manager) waitReady(ctx context.Context, client *Client) error {
	if s.hooks.waitReady != nil {
		return s.hooks.waitReady(ctx, client)
	}
	return client.WaitForServerReady(ctx)
}

func (s *Manager) closeClient(ctx context.Context, client *Client) {
	if s.hooks.closeClient != nil {
		s.hooks.closeClient(ctx, client)
		return
	}
	_ = client.Close(ctx)
}

func isAcceptedState(state ServerState) bool {
	switch state {
	case StateReady, StateWarn, StateStarting, StateDisabled:
		return true
	}
	return false
}

// launch creates, publishes, and initializes a client for name unless a
// started client is already registered.
func (s *Manager) launch(ctx context.Context, name string, cfg config.LSPConfig) {
	// Check again in case another goroutine started it in the meantime.
	if client, ok := s.clients.Get(name); ok && isAcceptedState(client.GetServerState()) {
		s.callback(name, client)
		return
	}

	client, err := s.newClient(name, cfg)
	if err != nil {
		slog.Error("Failed to create LSP client", "name", name, "error", err)
		return
	}

	// Check and publish atomically, marking our client Starting before it
	// becomes visible, so a racing caller sees it as started and backs off
	// instead of publishing a second server.
	var existing, stale *Client
	s.clients.Update(name, func(current *Client, present bool) (*Client, bool) {
		if present && isAcceptedState(current.GetServerState()) {
			existing = current
			return current, true
		}
		if present {
			stale = current
		}
		client.serverState.Store(StateStarting)
		return client, true
	})
	if stale != nil {
		// The replaced client (failed or stopped) is unreachable now;
		// retire it so a restart holding it cannot revive it, and stop it.
		stale.retire()
		s.closeClient(ctx, stale)
	}
	if existing != nil {
		s.closeClient(ctx, client)
		s.callback(name, existing)
		return
	}
	if s.hooks.afterPublish != nil {
		s.hooks.afterPublish(client)
	}
	defer func() {
		s.callback(name, client)
	}()
	gen := client.currentGeneration()

	initCtx, cancel := context.WithTimeout(ctx, time.Duration(cmp.Or(cfg.Timeout, 30))*time.Second)
	defer cancel()

	if err := s.initialize(initCtx, client); err != nil {
		slog.Error("LSP client initialization failed", "name", name, "error", err)
		if client.currentGeneration() != gen {
			// A restart took over this client; it owns the process now.
			return
		}
		s.closeClient(ctx, client)
		s.clients.Update(name, func(current *Client, present bool) (*Client, bool) {
			// Only remove our own client, never one a racing start stored.
			return current, present && current != client
		})
		return
	}

	if err := s.waitReady(initCtx, client); err != nil {
		slog.Warn("LSP server not fully ready, continuing anyway", "name", name, "error", err)
		client.setStateIfCurrent(gen, StateError)
	} else {
		client.setStateIfCurrent(gen, readyState(client))
	}

	slog.Debug("LSP client started", "name", name)
}

func (s *Manager) isUserConfigured(name string) bool {
	cfg, ok := s.cfg.Config().LSP[name]
	return ok && !cfg.Disabled
}

func (s *Manager) recentlyUnavailable(name string) bool {
	lastUnavailableAt, exists := s.unavailable.Get(name)
	if !exists {
		return false
	}
	if s.now().Sub(lastUnavailableAt) < unavailableRetryDelay {
		return true
	}
	s.unavailable.Del(name)
	return false
}

func (s *Manager) markUnavailable(name string) {
	s.unavailable.Set(name, s.now())
}

func (s *Manager) clearUnavailable(name string) {
	s.unavailable.Del(name)
}

func (s *Manager) buildConfig(name string, server *powernapconfig.ServerConfig) config.LSPConfig {
	cfg := config.LSPConfig{
		Command:     server.Command,
		Args:        server.Args,
		Env:         server.Environment,
		FileTypes:   server.FileTypes,
		RootMarkers: server.RootMarkers,
		InitOptions: server.InitOptions,
		Options:     server.Settings,
	}
	if userCfg, ok := s.cfg.Config().LSP[name]; ok {
		cfg.Timeout = userCfg.Timeout
	}
	return cfg
}

func resolveServerName(manager *powernapconfig.Manager, name string) string {
	if _, ok := manager.GetServer(name); ok {
		return name
	}
	for sname, server := range manager.GetServers() {
		if server.Command == name {
			return sname
		}
	}
	return name
}

func handlesFiletype(sname string, fileTypes []string, filePath string) bool {
	if len(fileTypes) == 0 {
		return true
	}

	kind := powernap.DetectLanguage(filePath)
	name := strings.ToLower(filepath.Base(filePath))
	for _, filetype := range fileTypes {
		suffix := strings.ToLower(filetype)
		if !strings.HasPrefix(suffix, ".") {
			suffix = "." + suffix
		}
		if strings.HasSuffix(name, suffix) || filetype == string(kind) {
			slog.Debug("Handles file", "name", sname, "file", name, "filetype", filetype, "kind", kind)
			return true
		}
	}

	slog.Debug("Doesn't handle file", "name", sname, "file", name)
	return false
}

func hasRootMarkers(dir string, markers []string) bool {
	if len(markers) == 0 {
		return true
	}
	for _, pattern := range markers {
		// Use filepath.Glob for a non-recursive check in the root
		// directory. This avoids walking the entire tree (which is
		// catastrophic in large monorepos with node_modules, etc.).
		matches, err := filepath.Glob(filepath.Join(dir, pattern))
		if err == nil && len(matches) > 0 {
			return true
		}
	}
	return false
}

func handles(server *powernapconfig.ServerConfig, filePath, workDir string) bool {
	return handlesFiletype(server.Command, server.FileTypes, filePath) &&
		hasRootMarkers(workDir, server.RootMarkers)
}

// KillAll force-kills all the LSP clients.
//
// This is generally faster than [Manager.StopAll] because it doesn't wait for
// the server to exit gracefully, but it can lead to data loss if the server is
// in the middle of writing something.
// Generally it doesn't matter when shutting down Crush, though.
func (s *Manager) KillAll(context.Context) {
	var wg sync.WaitGroup
	for name, client := range s.clients.Seq2() {
		wg.Go(func() {
			defer func() { s.callback(name, client) }()
			client.client.Kill()
			client.SetServerState(StateStopped)
			s.clients.Del(name)
			slog.Debug("Killed LSP client", "name", name)
		})
	}
	wg.Wait()
}

// StopAll stops all running LSP clients and clears the client map.
func (s *Manager) StopAll(ctx context.Context) {
	var wg sync.WaitGroup
	for name, client := range s.clients.Seq2() {
		wg.Go(func() {
			defer func() { s.callback(name, client) }()
			if err := client.Close(ctx); err != nil &&
				!errors.Is(err, io.EOF) &&
				!errors.Is(err, context.Canceled) &&
				!errors.Is(err, jsonrpc2.ErrClosed) &&
				err.Error() != "signal: killed" {
				slog.Warn("Failed to stop LSP client", "name", name, "error", err)
			}
			client.SetServerState(StateStopped)
			s.clients.Del(name)
			slog.Debug("Stopped LSP client", "name", name)
		})
	}
	wg.Wait()
}

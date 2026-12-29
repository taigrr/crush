package model

import (
	"context"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/message"
	"github.com/taigrr/crush/internal/pubsub"
	"github.com/taigrr/crush/internal/session"
	"github.com/taigrr/crush/internal/ui/dialog"
	"github.com/taigrr/crush/internal/workspace"
)

// switchStubWorkspace serves session bundles and lets a test hold a fetch
// open so a pubsub event can be delivered between the snapshot and the
// Update that applies it.
type switchStubWorkspace struct {
	previewStubWorkspace
	mu sync.Mutex
}

func (w *switchStubWorkspace) SessionBundle(ctx context.Context, root, id string) (workspace.SessionBundle, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.previewStubWorkspace.SessionBundle(ctx, root, id)
}

func (w *switchStubWorkspace) SetActiveSessionID(string)                       {}
func (w *switchStubWorkspace) SetCurrentSession(context.Context, string) error { return nil }
func (w *switchStubWorkspace) ListUserMessages(context.Context, string) ([]message.Message, error) {
	return nil, nil
}

func (w *switchStubWorkspace) addMessage(sessionID string, msg message.Message) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.messages[sessionID] = append(w.messages[sessionID], msg)
}

func newSwitchStub() *switchStubWorkspace {
	return &switchStubWorkspace{previewStubWorkspace: previewStubWorkspace{
		Workspace: &testWorkspace{cfg: &config.Config{}},
		messages: map[string][]message.Message{
			"a": {{ID: "a1", SessionID: "a", Role: message.User}},
			"b": {{ID: "b1", SessionID: "b", Role: message.User}},
		},
		sessions: map[string]session.Session{"a": {ID: "a"}, "b": {ID: "b"}},
	}}
}

// loadMsgFrom runs a loadSession batch and returns its loadSessionMsg.
func loadMsgFrom(t *testing.T, cmd tea.Cmd) loadSessionMsg {
	t.Helper()
	require.NotNil(t, cmd)
	batch, ok := cmd().(tea.BatchMsg)
	require.True(t, ok)
	for _, c := range batch {
		if c == nil {
			continue
		}
		if msg, ok := c().(loadSessionMsg); ok {
			return msg
		}
	}
	require.FailNow(t, "no loadSessionMsg in batch")
	return loadSessionMsg{}
}

// TestLoadSession_OutOfOrderResultsKeepLastSelection reproduces UI-1: two
// concurrent loads whose results arrive in reverse order must leave the UI
// on the session selected last.
func TestLoadSession_OutOfOrderResultsKeepLastSelection(t *testing.T) {
	t.Parallel()
	ws := newSwitchStub()
	m := newPreviewTestUI(t, &ws.previewStubWorkspace, "")
	m.com.Workspace = ws
	m.dialog = dialog.NewOverlay()

	loadA := m.loadSession("a")
	loadB := m.loadSession("b")
	msgB := loadMsgFrom(t, loadB)
	msgA := loadMsgFrom(t, loadA)

	m.Update(msgB)
	m.Update(msgA)
	require.Equal(t, "b", m.session.ID)
}

// messageEvent builds a pubsub created event for a new message.
func messageEvent(sessionID, id string) pubsub.Event[message.Message] {
	return pubsub.Event[message.Message]{
		Type:    pubsub.CreatedEvent,
		Payload: message.Message{ID: id, SessionID: sessionID, Role: message.User},
	}
}

// TestLoadSession_EventDuringFetchDoesNotCacheStaleBundle reproduces UI-3:
// a message event invalidates the session while its bundle fetch is in
// flight; the stale bundle must not be cached afterwards.
func TestLoadSession_EventDuringFetchDoesNotCacheStaleBundle(t *testing.T) {
	t.Parallel()
	ws := newSwitchStub()
	m := newPreviewTestUI(t, &ws.previewStubWorkspace, "")
	m.com.Workspace = ws
	m.dialog = dialog.NewOverlay()

	load := m.loadSession("b")
	msg := loadMsgFrom(t, load)
	ws.addMessage("b", message.Message{ID: "b2", SessionID: "b", Role: message.User})
	m.Update(messageEvent("b", "b2"))
	m.Update(msg)

	cached, ok := m.bundles.get("b")
	if ok {
		require.Len(t, cached.Messages, 2, "cached bundle is older than the server")
	}
}

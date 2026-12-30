package dialog

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// archiveOrderStubWorkspace tracks the server-side archived flag.
type archiveOrderStubWorkspace struct {
	pickerStubWorkspace
	mu       sync.Mutex
	archived map[string]bool
}

func (w *archiveOrderStubWorkspace) ArchiveSession(_ context.Context, id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.archived[id] = true
	return nil
}

func (w *archiveOrderStubWorkspace) UnarchiveSession(_ context.Context, id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.archived[id] = false
	return nil
}

// TestSessions_ArchiveThenUnarchiveOutOfOrderMatchesView covers WS-5: an
// optimistic archive followed by an unarchive dispatch two independent
// cmds; if the archive RPC lands last the server must still end up
// matching the dialog (active).
func TestSessions_ArchiveThenUnarchiveOutOfOrderMatchesView(t *testing.T) {
	t.Parallel()
	ws := &archiveOrderStubWorkspace{
		pickerStubWorkspace: pickerStubWorkspace{sessions: sampleSessions()},
		archived:            map[string]bool{},
	}
	s := newTestPicker(t, &ws.pickerStubWorkspace, "s1")
	s.com.Workspace = ws

	archive := s.archiveSessionCmd("s2")
	unarchive := s.unarchiveSessionCmd("s2")
	// Bubble Tea runs cmds concurrently; the unarchive RPC lands first.
	require.Nil(t, unarchive())
	require.Nil(t, archive())

	require.False(t, ws.archived["s2"], "server left archived while the dialog shows the session active")
}

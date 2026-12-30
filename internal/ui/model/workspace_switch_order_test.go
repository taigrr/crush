package model

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taigrr/crush/internal/ui/common"
	"github.com/taigrr/crush/internal/ui/dialog"
	"github.com/taigrr/crush/internal/ui/styles/themes"
	"github.com/taigrr/crush/internal/workspace"
)

// switchOrderStubWorkspace attaches whichever root SwitchWorkspace was
// last called with; yolo is on only in /b.
type switchOrderStubWorkspace struct {
	workspace.Workspace
	mu  sync.Mutex
	cur string
}

func (w *switchOrderStubWorkspace) BaseDir() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cur
}

func (w *switchOrderStubWorkspace) SwitchWorkspace(_ context.Context, path string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cur = path
	return nil
}

func (w *switchOrderStubWorkspace) PermissionSkipRequests() bool { return w.BaseDir() == "/b" }

// TestWorkspaceSwitch_OutOfOrderResultsFollowAttachedWorkspace covers WS-4:
// two navigator switches whose results arrive in the opposite order of
// their workspace writes must leave the UI showing the workspace the
// client actually ended up attached to, not the one whose message
// happened to arrive last.
func TestWorkspaceSwitch_OutOfOrderResultsFollowAttachedWorkspace(t *testing.T) {
	t.Parallel()
	ws := &switchOrderStubWorkspace{cur: "/o"}
	s := themes.CharmtonePantera()
	m := &UI{com: &common.Common{Styles: &s, Workspace: ws}}
	m.dialog = dialog.NewOverlay()

	cmdA := m.switchWorkspaceAndLoad("/a", "sess-a")
	cmdB := m.switchWorkspaceAndLoad("/b", "sess-b")
	msgA := cmdA() // writes /a
	msgB := cmdB() // writes /b: the client is now attached to /b
	require.Equal(t, "/b", ws.BaseDir())

	// Bubble Tea delivers in completion order, which can be B then A.
	m.handleWorkspaceSwitched(msgB.(workspaceSwitchedMsg))
	require.Nil(t, m.handleWorkspaceSwitched(msgA.(workspaceSwitchedMsg)),
		"a superseded switch result must not load its session")
	require.True(t, m.yoloMode, "yolo indicator must match the attached workspace /b")
}

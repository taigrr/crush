package backend_test

import (
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/backend"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/proto"
)

// TestNotifySession_WakesSleepingWorkspace reproduces JOB-3: a background
// job outlives its workspace (idle teardown), and its completion notice
// must wake the workspace like a swarm send rather than being dropped.
func TestNotifySession_WakesSleepingWorkspace(t *testing.T) {
	isolateConfigHome(t)
	wd := t.TempDir()
	writeSwarmRolesProject(t, wd)
	srvCfg, err := config.Init(wd, "", false)
	require.NoError(t, err)
	b := backend.New(t.Context(), srvCfg, nil)
	t.Cleanup(b.Shutdown)
	ctx := t.Context()

	dataDir := filepath.Join(wd, ".crush")
	sid := uuid.New().String()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	_, err = db.New(conn).CreateSession(ctx, db.CreateSessionParams{ID: sid, Title: "job owner"})
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	cid := uuid.New().String()
	ws, _, err := b.CreateWorkspace(proto.Workspace{ClientID: cid, Path: wd, DataDir: dataDir})
	require.NoError(t, err)
	keep, _, err := b.CreateWorkspace(proto.Workspace{ClientID: uuid.New().String(), Path: t.TempDir()})
	require.NoError(t, err)
	require.NotEqual(t, ws.ID, keep.ID)

	require.NoError(t, b.DeleteWorkspace(ws.ID, cid))
	_, err = b.GetWorkspace(ws.ID)
	require.Error(t, err, "workspace must be torn down")

	require.NoError(t, b.NotifySession(ctx, ws.ID, sid, "[background job 001 finished]"),
		"a completion notice for a sleeping workspace must wake it, not be dropped")
	var woke bool
	for _, w := range b.ListWorkspaces() {
		if w.ID != keep.ID {
			woke = true
		}
	}
	require.True(t, woke, "the notice reattaches the sleeping workspace")
}

package backend_test

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/backend"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/session"
	"github.com/taigrr/crush/internal/transfer"
)

// moveNode is one in-process cluster node of a [movePair].
type moveNode struct {
	id, name, home string
	b              *backend.Backend
}

// linkBridge routes one node's transfer calls straight into its peer's
// backend, switching the shared transfer home to the node serving the
// call so root mapping behaves as on two machines.
type linkBridge struct {
	self, peer *moveNode
	home       *atomic.Pointer[string]

	// Hooks let a test hold or fail a step to force an interleaving.
	beforePreflight func()
	afterImport     func(proto.TransferImportResponse, error) (proto.TransferImportResponse, error)
}

func (l *linkBridge) NodeID() string                        { return l.self.id }
func (l *linkBridge) NodeName() string                      { return l.self.name }
func (l *linkBridge) PublishAttention(proto.AttentionEvent) {}
func (l *linkBridge) SwarmLookup(context.Context, string) ([]backend.SwarmLookupResult, error) {
	return nil, nil
}

func (l *linkBridge) SwarmSend(context.Context, backend.SwarmLookupResult, proto.SwarmMessage, proto.PermissionPolicy) (backend.SwarmSendResult, error) {
	return backend.SwarmSendResult{}, nil
}

func (l *linkBridge) RemoteOverviews(context.Context) backend.RemoteOverviews {
	return backend.RemoteOverviews{}
}

func (l *linkBridge) MemberName(id string) string {
	if id == l.peer.id {
		return l.peer.name
	}
	return ""
}

func (l *linkBridge) on(n *moveNode) func() {
	prev := l.home.Swap(&n.home)
	return func() { l.home.Store(prev) }
}

func (l *linkBridge) TransferPreflight(ctx context.Context, _ string, req proto.TransferPreflightRequest) (proto.TransferPreflightResponse, error) {
	if l.beforePreflight != nil {
		l.beforePreflight()
	}
	defer l.on(l.peer)()
	res, err := l.peer.b.TransferPreflight(ctx, req)
	res.NodeID, res.NodeName = l.peer.id, l.peer.name
	return res, err
}

func (l *linkBridge) TransferSend(ctx context.Context, _ string, plan transfer.Plan, resume bool, body io.Reader) (proto.TransferImportResponse, error) {
	restore := l.on(l.peer)
	res, err := l.peer.b.ImportTransfer(ctx, body, plan, resume)
	restore()
	if l.afterImport != nil {
		return l.afterImport(res, err)
	}
	return res, err
}

// movePair is two in-process nodes, a (holding one workspace with one
// session) and b, linked for moves from a to b.
type movePair struct {
	a, b    *moveNode
	aToB    *linkBridge
	ws      *backend.Workspace
	session session.Session
	root    string
}

func newMovePair(t *testing.T) *movePair {
	t.Helper()
	isolateConfigHome(t)
	t.Cleanup(db.ResetPool)

	var home atomic.Pointer[string]
	a := &moveNode{id: "node-a", name: "a", home: realTempDir(t)}
	b := &moveNode{id: "node-b", name: "b", home: realTempDir(t)}
	home.Store(&a.home)
	t.Cleanup(backend.SetTransferHomeForTest(func() string { return *home.Load() }))

	root := filepath.Join(a.home, "proj")
	require.NoError(t, os.MkdirAll(root, 0o755))
	writeSwarmRolesProject(t, root)

	for _, n := range []*moveNode{a, b} {
		cfg, err := config.Init(n.home, "", false)
		require.NoError(t, err)
		n.b = backend.New(t.Context(), cfg, nil)
		n.b.SetRegistryPathForTest(filepath.Join(t.TempDir(), "workspaces.jsonl"))
		t.Cleanup(n.b.Shutdown)
	}
	aToB := &linkBridge{self: a, peer: b, home: &home}
	a.b.SetClusterBridge(aToB)
	b.b.SetClusterBridge(&linkBridge{self: b, peer: a, home: &home})

	ws, _, err := a.b.CreateWorkspace(proto.Workspace{
		ClientID: uuid.New().String(),
		Path:     root,
		DataDir:  filepath.Join(root, ".crush"),
	})
	require.NoError(t, err)
	sess, err := a.b.CreateSession(t.Context(), ws.ID, "moving")
	require.NoError(t, err)
	return &movePair{a: a, b: b, aToB: aToB, ws: ws, session: sess, root: root}
}

func (p *movePair) move(ctx context.Context) (proto.MoveSessionResponse, error) {
	return p.a.b.MoveSession(ctx, proto.MoveSessionRequest{
		WorkspaceID: p.ws.ID,
		SessionID:   p.session.ID,
		TargetNode:  p.b.id,
	})
}

// sessionRow reads a session's ownership columns from the database in
// dataDir.
func sessionRow(t *testing.T, dataDir, id string) (owner, movedTo sql.NullString) {
	t.Helper()
	ro, err := db.OpenReadOnly(dataDir)
	require.NoError(t, err)
	require.NotNil(t, ro)
	defer ro.Close()
	require.NoError(t, ro.QueryRow(`SELECT owner_node, moved_to_node FROM sessions WHERE id = ?`, id).Scan(&owner, &movedTo))
	return owner, movedTo
}

// realTempDir is t.TempDir with symlinks resolved, so paths match the
// ones the backend derives (macOS temp dirs live behind /var).
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

func (l *linkBridge) TransferClaim(ctx context.Context, _ string, req proto.TransferClaimRequest) (proto.TransferClaimResponse, error) {
	defer l.on(l.peer)()
	return l.peer.b.ClaimTransfer(ctx, req)
}

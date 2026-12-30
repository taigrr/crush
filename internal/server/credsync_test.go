package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/backend"
	"github.com/taigrr/crush/internal/cluster"
)

func TestCredsSyncAdoptsOnlyNewerValidContent(t *testing.T) {
	t.Parallel()
	node, err := cluster.NewNode(t.TempDir(), "v1")
	require.NoError(t, err)
	br := &meshBridge{node: node, backend: backend.New(t.Context(), nil, nil)}
	path := filepath.Join(t.TempDir(), "crush.json")
	c := newCredsSync(br, path)

	deliver := func(content string, mod time.Time) {
		data, _ := json.Marshal(credsMsg{NodeID: "peer", ModTime: mod.UnixNano(), Sum: sum([]byte(content)), Content: []byte(content)})
		c.receive(&nats.Msg{Data: data})
	}

	// Missing locally: adopt.
	t0 := time.Now().Add(-time.Hour)
	deliver(`{"providers":{"a":{"api_key":"k1"}}}`, t0)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(got), "k1")
	if runtime.GOOS != "windows" { // Windows has no POSIX permission bits.
		fi, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	}

	// Older: ignored.
	deliver(`{"providers":{"a":{"api_key":"old"}}}`, t0.Add(-time.Minute))
	got, _ = os.ReadFile(path)
	require.Contains(t, string(got), "k1")

	// Not JSON: ignored even if newer.
	deliver(`not json`, time.Now())
	got, _ = os.ReadFile(path)
	require.Contains(t, string(got), "k1")

	// Newer: adopted.
	deliver(`{"providers":{"a":{"api_key":"k2"}}}`, time.Now())
	got, _ = os.ReadFile(path)
	require.Contains(t, string(got), "k2")
}

// TestCredsSyncKeepsLocalEditDuringReceive forces the PAIR-1 interleaving:
// a local config write lands after receive has read the file and decided to
// adopt the (older) peer copy, but before it writes. Newest write must win.
func TestCredsSyncKeepsLocalEditDuringReceive(t *testing.T) {
	t.Parallel()
	node, err := cluster.NewNode(t.TempDir(), "v1")
	require.NoError(t, err)
	br := &meshBridge{node: node, backend: backend.New(t.Context(), nil, nil)}
	path := filepath.Join(t.TempDir(), "crush.json")
	c := newCredsSync(br, path)

	t0 := time.Now().Add(-time.Hour)
	require.NoError(t, os.WriteFile(path, []byte(`{"v":"old"}`), 0o600))
	require.NoError(t, os.Chtimes(path, t0, t0))

	edit := `{"v":"local-edit"}`
	editAt := t0.Add(2 * time.Minute)
	c.beforeAdopt = func() {
		require.NoError(t, os.WriteFile(path, []byte(edit), 0o600))
		require.NoError(t, os.Chtimes(path, editAt, editAt))
	}

	peer := `{"v":"peer"}`
	data, _ := json.Marshal(credsMsg{NodeID: "peer", ModTime: t0.Add(time.Minute).UnixNano(), Sum: sum([]byte(peer)), Content: []byte(peer)})
	c.receive(&nats.Msg{Data: data})

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, edit, string(got))
	c.mu.Lock()
	defer c.mu.Unlock()
	require.NotEqual(t, sum([]byte(peer)), c.lastSum, "the local edit must still be announced")
}

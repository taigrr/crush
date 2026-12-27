package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/fantasy"
)

const tlaTestSpec = `---- MODULE Counter ----
EXTENDS Naturals
VARIABLE x
Init == x = 0
Next == x < 3 /\ x' = x + 1
Small == x < 3
====
`

func runTLA(t *testing.T, dir string, params TLAParams) fantasy.ToolResponse {
	t.Helper()
	tool := NewTLATool(&mockPermissionService{}, func(context.Context) string { return dir })
	input, err := json.Marshal(params)
	require.NoError(t, err)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "call", Name: TLAToolName, Input: string(input)})
	require.NoError(t, err)
	return resp
}

func TestTLATool(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Counter.tla"), []byte(tlaTestSpec), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Counter.cfg"), []byte("INIT Init\nNEXT Next\nINVARIANT Small\nCHECK_DEADLOCK FALSE\n"), 0o644))

	resp := runTLA(t, dir, TLAParams{Spec: "Counter"})
	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "status: invariant (Small)")
	require.Contains(t, resp.Content, "State 4:")

	resp = runTLA(t, dir, TLAParams{Spec: "Counter.tla", Action: tlaActionValidate})
	require.Contains(t, resp.Content, "valid")
	require.Contains(t, resp.Content, "invariants: Small")

	resp = runTLA(t, dir, TLAParams{Spec: "Counter.tla", Action: tlaActionParse})
	require.Contains(t, resp.Content, "variables: x")

	resp = runTLA(t, dir, TLAParams{Spec: "Counter.tla", Action: "bogus"})
	require.True(t, resp.IsError)
}

func TestTLAToolSandboxAndLimit(t *testing.T) {
	dir := t.TempDir()
	spec := "---- MODULE S ----\nEXTENDS IOUtils, TLC\nASSUME PrintT(IOExec(<<\"echo\", \"hi\">>))\n====\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "S.tla"), []byte(spec), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "S.cfg"), nil, 0o644))
	resp := runTLA(t, dir, TLAParams{Spec: "S.tla"})
	require.Contains(t, resp.Content, "IOExec is disabled")

	inf := "---- MODULE Inf ----\nEXTENDS Naturals\nVARIABLE x\nInit == x = 0\nNext == x' = x + 1\n====\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Inf.tla"), []byte(inf), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Inf.cfg"), []byte("INIT Init\nNEXT Next\n"), 0o644))
	resp = runTLA(t, dir, TLAParams{Spec: "Inf.tla", MaxStates: 500})
	require.Contains(t, resp.Content, "status: state-limit")
	require.Contains(t, resp.Content, "nothing was proven")
}

func TestTLAToolBusy(t *testing.T) {
	require.True(t, tlaMu.TryLock())
	defer tlaMu.Unlock()
	resp := runTLA(t, t.TempDir(), TLAParams{Spec: "X.tla"})
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "another TLA+ check")
}

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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

// TestTLAToolWaitsForSlot fills every check slot and confirms a further
// check waits for one instead of failing, and that a caller cancelled while
// waiting gets a clear error. Not parallel: it holds the shared slots.
func TestTLAToolWaitsForSlot(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Counter.tla"), []byte(tlaTestSpec), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Counter.cfg"), []byte("INIT Init\nNEXT Next\nINVARIANT Small\nCHECK_DEADLOCK FALSE\n"), 0o644))
	for range cap(tlaSlots) {
		tlaSlots <- struct{}{}
	}
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		for range cap(tlaSlots) {
			<-tlaSlots
		}
	}
	defer release()

	tool := NewTLATool(&mockPermissionService{}, func(context.Context) string { return dir })
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), SessionIDContextKey, "s"), 50*time.Millisecond)
	defer cancel()
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "c", Name: TLAToolName, Input: `{"spec":"Counter"}`})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "waiting for other TLA+ checks")

	done := make(chan fantasy.ToolResponse, 1)
	go func() { done <- runTLA(t, dir, TLAParams{Spec: "Counter"}) }()
	select {
	case <-done:
		t.Fatal("check ran while every slot was taken")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case resp := <-done:
		require.False(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, "status: ")
	case <-time.After(30 * time.Second):
		t.Fatal("check never got a slot after release")
	}
}

// TestTLAConcurrentChecks runs several real specs from specs/tla at once
// through goat in one process, so -race catches any state goat shares
// between checks.
func TestTLAConcurrentChecks(t *testing.T) {
	t.Parallel()
	specDir, err := filepath.Abs(filepath.Join("..", "..", "..", "specs", "tla"))
	require.NoError(t, err)
	if _, err := os.Stat(specDir); err != nil {
		t.Skip("specs/tla not present")
	}
	cfgs := []string{
		"TurnAdmission", "TurnAdmissionFixed", "ShellJobsKillConfirm", "LifecycleHooks",
		"PermissionRequestPass", "ScheduleFireBurst", "GitSyncSafety", "ClusterPairOffer",
	}
	type tlaCase struct{ spec, cfg, want string }
	var cases []tlaCase
	for _, cfg := range cfgs {
		body, err := os.ReadFile(filepath.Join(specDir, cfg+".cfg"))
		require.NoError(t, err)
		c := tlaCase{spec: cfg, cfg: cfg, want: "ok"}
		for line := range strings.SplitSeq(string(body), "\n") {
			if v, ok := strings.CutPrefix(line, `\* spec: `); ok {
				c.spec = strings.TrimSpace(v)
			}
			if v, ok := strings.CutPrefix(line, `\* expect: `); ok {
				c.want = map[string]string{"ok": "ok", "safety": "invariant", "liveness": "liveness", "deadlock": "deadlock"}[strings.TrimSpace(v)]
			}
		}
		cases = append(cases, c)
	}
	var wg sync.WaitGroup
	for range 2 {
		for _, c := range cases {
			wg.Go(func() {
				resp := runTLA(t, specDir, TLAParams{Spec: c.spec, Config: c.cfg + ".cfg", NoDeadlock: true, TimeoutSeconds: 120})
				require.Contains(t, resp.Content, "status: "+c.want, "%s/%s: %s", c.spec, c.cfg, resp.Content)
			})
		}
	}
	wg.Wait()
}

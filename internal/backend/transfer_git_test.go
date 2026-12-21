package backend

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/registry"
	"github.com/taigrr/crush/internal/transfer"
)

func moveGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}

func TestTransferPreflightPlansGitClone(t *testing.T) {
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t", transfer.LocalRemotesEnv: "1",
	} {
		t.Setenv(k, v)
	}
	t.Cleanup(db.ResetPool)
	ctx := t.Context()
	b, _ := newTestBackend(t)
	b.registry = registry.NewWithPath(filepath.Join(t.TempDir(), "workspaces.jsonl"))

	base := t.TempDir()
	origin := filepath.Join(base, "origin.git")
	src := filepath.Join(base, "src")
	moveGit(t, base, "init", "-q", "--bare", "-b", "main", origin)
	moveGit(t, base, "clone", "-q", origin, src)
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("a\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(src, ".gitignore"), []byte(".crush/\n"), 0o644))
	moveGit(t, src, "add", ".")
	moveGit(t, src, "commit", "-qm", "a")
	moveGit(t, src, "push", "-q", "origin", "main")
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("edited\n"), 0o644))

	srcData := filepath.Join(src, ".crush")
	conn, err := db.Connect(ctx, srcData)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(srcData) })
	now := time.Now().UnixMilli()
	_, err = conn.Exec(`INSERT INTO sessions (id, title, message_count, prompt_tokens, completion_tokens, cost, updated_at, created_at) VALUES ('s1','Moved',0,0,0,0,?,?)`, now, now)
	require.NoError(t, err)

	git := transfer.ReadGitState(ctx, src)
	require.True(t, git.Portable)
	dstHome := t.TempDir()
	orig := transferHome
	transferHome = func() string { return dstHome }
	t.Cleanup(func() { transferHome = orig })
	req := proto.TransferPreflightRequest{Root: src, RootHomeRel: "proj", SessionID: "s1", SchemaVersion: db.LatestSchemaVersion(), Git: git}

	unreachable := *git
	unreachable.Remote = filepath.Join(base, "missing.git")
	badReq := req
	badReq.Git = &unreachable
	pre, err := b.TransferPreflight(ctx, badReq)
	require.NoError(t, err)
	require.Equal(t, transfer.PlanFresh, pre.Plan, "an unreachable remote falls back to sending the tree")

	pre, err = b.TransferPreflight(ctx, req)
	require.NoError(t, err)
	require.Equal(t, transfer.PlanGit, pre.Plan)
	require.True(t, pre.GitClone)
	require.Equal(t, []string{git.Head}, pre.GitHaves)

	var buf bytes.Buffer
	require.NoError(t, transfer.Export(ctx, &buf, transfer.ExportParams{
		DB: conn, Plan: pre.Plan, GitHaves: pre.GitHaves, GitClone: pre.GitClone,
		Manifest: transfer.Manifest{SessionID: "s1", Root: src, RootHomeRel: "proj", DataDirRel: ".crush", Git: git},
	}))
	res, err := b.ImportTransfer(ctx, &buf, pre.Plan, false)
	require.NoError(t, err)
	require.Equal(t, transfer.PlanGit, res.Plan)
	require.Equal(t, filepath.Join(dstHome, "proj"), res.Root)
	t.Cleanup(func() { _ = db.Release(filepath.Join(res.Root, ".crush")) })
	require.Equal(t, git.Head, moveGit(t, res.Root, "rev-parse", "HEAD"))
	require.Equal(t, "M a.txt", moveGit(t, res.Root, "status", "--porcelain"))
	require.FileExists(t, filepath.Join(res.Root, ".crush", "crush.db"))
}

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/permission"
	"github.com/taigrr/fantasy"
)

// writingPermissionService simulates another writer changing the file
// while the edit tool waits for the user to approve its permission prompt.
type writingPermissionService struct {
	mockPermissionService
	path, content string
}

func (w *writingPermissionService) Request(ctx context.Context, req permission.CreatePermissionRequest) (bool, error) {
	if err := os.WriteFile(w.path, []byte(w.content), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

// TestEditDoesNotLoseConcurrentWrite covers CKPT-4: edit reads the file,
// another writer changes it during the permission prompt, then edit writes
// content computed from the stale read.
func TestEditDoesNotLoseConcurrentWrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	require.NoError(t, os.WriteFile(path, []byte("alpha\nbeta\n"), 0o644))

	perms := &writingPermissionService{path: path, content: "alpha\nbeta\nother\n"}
	tool := NewEditTool(nil, perms, &mockHistoryService{}, mockFileTrackerService{}, func(context.Context) string { return dir })
	input, err := json.Marshal(EditParams{FilePath: path, OldString: "alpha", NewString: "ALPHA"})
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "s")
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "c", Name: EditToolName, Input: string(input)})
	require.NoError(t, err)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(got), "other", "concurrent write was silently lost")
	require.True(t, resp.IsError)
}

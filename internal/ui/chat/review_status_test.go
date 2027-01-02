package chat

import (
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/message"
	"github.com/taigrr/crush/internal/ui/styles/themes"
)

func TestReviewToolShowsLiveReviewerStatus(t *testing.T) {
	t.Parallel()
	sty := themes.CharmtonePantera()
	item := NewReviewToolMessageItem(&sty, message.ToolCall{
		ID:    "call-1",
		Name:  "review",
		Input: `{"command":"git diff"}`,
	}, nil, false)

	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	item.now = func() time.Time { return now }

	grep := NewToolMessageItem(&sty, "m1", message.ToolCall{ID: "t1", Name: "grep", Input: "{}"}, nil, false)
	item.SetNestedToolsForGroup(0, []ToolMessageItem{grep})
	item.RecordReviewerActivity(0, start, "", "")
	item.RecordReviewerActivity(0, start.Add(3*time.Minute+54*time.Second), "grep", "")
	item.RecordReviewerActivity(1, start, "", "")
	item.RecordReviewerActivity(1, start.Add(time.Minute), "", "done")

	now = start.Add(4*time.Minute + 12*time.Second)
	out := ansi.Strip(item.Render(200))
	require.Contains(t, out, "Reviewer 1 · running 4m12s · 1 tool call · last: Grep 18s ago")
	require.Contains(t, out, "Reviewer 2 · done · 1m0s")

	// The status keeps ticking without new events.
	now = now.Add(10 * time.Second)
	item.clearCache()
	out = ansi.Strip(item.Render(200))
	require.Contains(t, out, "running 4m22s")
	require.Contains(t, out, "Grep 28s ago")
}

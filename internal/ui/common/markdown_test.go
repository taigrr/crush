package common

import (
	"runtime"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/ui/styles/themes"
)

// TestLockMarkdownRendererSurvivesInvalidate checks that a renderer keeps
// its mutex across a cache invalidation, so a render that started before a
// theme change still excludes one that starts after it (UtilMarkdownLock,
// NoConcurrentRender).
func TestLockMarkdownRendererSurvivesInvalidate(t *testing.T) {
	sty := themes.CharmtonePantera()
	renderer := MarkdownRenderer(&sty, 73)

	held := LockMarkdownRenderer(renderer)
	held.Lock()
	defer held.Unlock()

	InvalidateMarkdownRendererCache()

	again := LockMarkdownRenderer(renderer)
	require.Same(t, held, again)
	require.False(t, again.TryLock(), "second render ran concurrently")
}

// TestLockMarkdownRendererDoesNotPinRenderer checks that the mutex registry
// releases a renderer once nothing else references it.
func TestLockMarkdownRendererDoesNotPinRenderer(t *testing.T) {
	sty := themes.CharmtonePantera()
	InvalidateMarkdownRendererCache()
	key := weak.Make(MarkdownRenderer(&sty, 71))
	LockMarkdownRenderer(key.Value())
	InvalidateMarkdownRendererCache()

	require.Eventually(t, func() bool {
		runtime.GC()
		rendererLocksMu.Lock()
		defer rendererLocksMu.Unlock()
		_, ok := rendererLocks[key]
		return key.Value() == nil && !ok
	}, 5*time.Second, 10*time.Millisecond)
}

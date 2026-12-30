package common

import (
	"image/color"
	"runtime"
	"sync"
	"weak"

	"charm.land/glamour/v2"
	"github.com/alecthomas/chroma/v2/formatters"
	"github.com/taigrr/crush/internal/ui/styles"
	"github.com/taigrr/crush/internal/ui/xchroma"
)

const formatterName = "crush"

func init() {
	// NOTE: Glamour does not offer us an option to pass the formatter
	// implementation directly. We need to register and use by name.
	var zero color.Color
	formatters.Register(formatterName, xchroma.Formatter(zero, nil))
}

// mdCacheMu guards mdCache and quietMDCache.
var (
	mdCacheMu    sync.Mutex
	mdCache      = map[int]*glamour.TermRenderer{}
	quietMDCache = map[int]*glamour.TermRenderer{}
)

// MarkdownRenderer returns a glamour [glamour.TermRenderer] configured with
// the given styles and width. Renderers are memoized per width and shared
// across callers; call InvalidateMarkdownRendererCache when the active
// styles change.
//
// The returned renderer is NOT safe for concurrent Render calls
// (goldmark's BlockStack carries state across the public Render
// API). Crush's TUI is single-threaded so production never
// contends, but parallel callers (most notably parallel tests)
// must serialize via [LockMarkdownRenderer]. Treat the renderer
// as effectively pinned to one goroutine at a time.
func MarkdownRenderer(sty *styles.Styles, width int) *glamour.TermRenderer {
	mdCacheMu.Lock()
	defer mdCacheMu.Unlock()
	if r, ok := mdCache[width]; ok {
		return r
	}
	r, _ := glamour.NewTermRenderer(
		glamour.WithStyles(sty.Markdown),
		glamour.WithWordWrap(width),
		glamour.WithChromaFormatter(formatterName),
	)
	mdCache[width] = r
	return r
}

// QuietMarkdownRenderer returns a glamour [glamour.TermRenderer] with no colors
// (plain text with structure) and the given width. Renderers are memoized per
// width and shared across callers. Same concurrency contract as
// [MarkdownRenderer]: serialize via [LockMarkdownRenderer].
func QuietMarkdownRenderer(sty *styles.Styles, width int) *glamour.TermRenderer {
	mdCacheMu.Lock()
	defer mdCacheMu.Unlock()
	if r, ok := quietMDCache[width]; ok {
		return r
	}
	r, _ := glamour.NewTermRenderer(
		glamour.WithStyles(sty.QuietMarkdown),
		glamour.WithWordWrap(width),
		glamour.WithChromaFormatter(formatterName),
	)
	quietMDCache[width] = r
	return r
}

// InvalidateMarkdownRendererCache drops every cached renderer. Call this
// whenever the active styles change so subsequent renderers pick up the new
// ansi.StyleConfig.
//
// Per-renderer mutexes are not touched: a goroutine still rendering with an
// old renderer holds its mutex, and a later caller locking that same
// renderer must get the same mutex. Each mutex is released together with
// its renderer once the renderer is garbage collected.
func InvalidateMarkdownRendererCache() {
	mdCacheMu.Lock()
	defer mdCacheMu.Unlock()

	mdCache = map[int]*glamour.TermRenderer{}
	quietMDCache = map[int]*glamour.TermRenderer{}
}

// rendererLocksMu guards rendererLocks. Mutexes are keyed by a weak
// pointer to their renderer so the registry never keeps a renderer alive;
// a cleanup removes the entry when the renderer is collected.
var (
	rendererLocksMu sync.Mutex
	rendererLocks   = map[weak.Pointer[glamour.TermRenderer]]*sync.Mutex{}
)

// LockMarkdownRenderer returns the per-renderer mutex used to
// serialize concurrent Render calls on a shared
// [glamour.TermRenderer] instance. The returned [*sync.Mutex] is
// stable for the lifetime of the renderer, including across
// [InvalidateMarkdownRendererCache].
//
// Callers that issue more than one Render call in the same
// logical operation should hold the mutex for the entire
// sequence so other goroutines do not interleave their own
// Render calls and corrupt the renderer state.
func LockMarkdownRenderer(r *glamour.TermRenderer) *sync.Mutex {
	key := weak.Make(r)
	rendererLocksMu.Lock()
	defer rendererLocksMu.Unlock()
	if mu, ok := rendererLocks[key]; ok {
		return mu
	}
	mu := &sync.Mutex{}
	rendererLocks[key] = mu
	runtime.AddCleanup(r, forgetRendererLock, key)
	return mu
}

func forgetRendererLock(key weak.Pointer[glamour.TermRenderer]) {
	rendererLocksMu.Lock()
	defer rendererLocksMu.Unlock()
	delete(rendererLocks, key)
}

package checkpoint

import (
	"os"
	"sync"
)

// worktreeMu orders tool file writes against snapshots and restores.
// Snapshots and restores hold it exclusively so they observe and produce a
// work tree no tool is writing to at the same time; tool writes hold it
// shared so they never interleave with one. It is process-wide because
// every workspace in a process may share files through symlinks or nested
// roots, and writes are short.
var worktreeMu sync.RWMutex

// WriteFile is os.WriteFile ordered against checkpoint snapshots and
// restores. Tools that modify the work tree should use it.
func WriteFile(name string, data []byte, perm os.FileMode) error {
	worktreeMu.RLock()
	defer worktreeMu.RUnlock()
	return os.WriteFile(name, data, perm)
}

// afterBlobHook, when set by tests, runs after each file is read into a
// snapshot.
var afterBlobHook func(relPath string)

// afterRestoreHook, when set by tests, runs after each entry is restored.
var afterRestoreHook func(relPath string)

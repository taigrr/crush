package checkpoint

import (
	"bytes"
	"errors"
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

// ErrFileChanged is returned by WriteFileIfUnchanged when the file no
// longer holds the content the caller based its write on.
var ErrFileChanged = errors.New("file was modified since it was read; read it again and retry")

// WriteFileIfUnchanged writes data to name only if name still holds
// expected, so a read-modify-write (for example an edit that waited on a
// permission prompt) cannot silently discard a write that happened in
// between. The check and the write are atomic with respect to other
// checkpoint-aware writers, snapshots and restores; writers that bypass
// this package (shell commands, external editors) are not ordered.
func WriteFileIfUnchanged(name string, expected, data []byte, perm os.FileMode) error {
	worktreeMu.Lock()
	defer worktreeMu.Unlock()
	current, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, expected) {
		return ErrFileChanged
	}
	return os.WriteFile(name, data, perm)
}

package execenv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// EnvRootHeldByLiveExecution reports whether envRoot's .task_lock is held by a
// running execution in ANY process. The daemon's in-memory active-task guard
// only sees tasks of its own process; during a supervised worker-generation
// overlap (or any second daemon process sharing the workspaces root) a GC in
// one process must not evict an env root another process is still running in.
// The kernel lock answers that across processes without a PID table.
//
// It probes by taking the lock non-blocking and releasing it at once. A root
// with no .task_lock (never claimed, or a legacy layout) reports false. Any
// error other than "not found" is returned so callers fail closed.
func EnvRootHeldByLiveExecution(envRoot string) (bool, error) {
	path := filepath.Join(envRoot, envRootLockFile)
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("stat env root lock %s: %w", path, err)
	}
	f, err := openLockFile(path)
	if err != nil {
		return false, fmt.Errorf("open env root lock %s: %w", path, err)
	}
	locked, err := lockFileExclusiveNonBlocking(f)
	if err != nil {
		f.Close()
		return false, fmt.Errorf("probe env root lock %s: %w", path, err)
	}
	if !locked {
		f.Close()
		return true, nil
	}
	releaseLockFile(f)
	return false, nil
}

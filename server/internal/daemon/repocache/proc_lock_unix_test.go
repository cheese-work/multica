//go:build !windows

package repocache

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func lockFileFor(root, barePath string) string {
	return filepath.Join(root, procLockDirName, procLockKey(root, barePath))
}

func inodeOf(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

// Every process must contend on the same inode: it is created once, never
// unlinked and never replaced, even when the repo it guards is removed.
func TestRepoLockFileInodeIsStableAcrossLockCyclesAndRepoRemoval(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	barePath := filepath.Join(root, "ws-1", "repo.git")
	cache := New(root, testLogger())
	other := New(root, testLogger())

	if err := cache.WithRepoLock(barePath, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	path := lockFileFor(root, barePath)
	first := inodeOf(t, path)

	if err := os.MkdirAll(barePath, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*Cache{cache, other, cache} {
		if err := c.WithRepoLock(barePath, func() error { return os.RemoveAll(barePath) }); err != nil {
			t.Fatal(err)
		}
	}
	if got := inodeOf(t, path); got != first {
		t.Fatalf("lock file inode changed from %d to %d", first, got)
	}
	info, err := os.Stat(filepath.Join(root, procLockDirName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("lock dir mode = %v, want 0700", info.Mode().Perm())
	}
}

// A planted symlink must never redirect the lock to another file.
func TestRepoLockRefusesSymlinkedLockFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	barePath := filepath.Join(root, "ws-1", "repo.git")
	cache := New(root, testLogger())
	if err := cache.WithRepoLock(barePath, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	path := lockFileFor(root, barePath)
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := cache.WithRepoLockContext(context.Background(), barePath, func() error { return nil }); err == nil {
		t.Fatal("lock followed a symlinked lock file")
	}
}

// A lock directory that other users can write to is refused, not trusted.
func TestRepoLockRefusesSharedLockDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, procLockDirName)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	cache := New(root, testLogger())
	if err := cache.WithRepoLock(filepath.Join(root, "ws-1", "repo.git"), func() error { return nil }); err == nil {
		t.Fatal("lock accepted a world-writable lock dir")
	}
}

// Two roots that reach the same directory through different paths agree on one lock file.
func TestRepoLockKeyIsRelativeToCacheRoot(t *testing.T) {
	t.Parallel()
	a := procLockKey("/x/.repos", "/x/.repos/ws-1/repo.git")
	b := procLockKey("/y/.repos", "/y/.repos/ws-1/repo.git")
	if a != b {
		t.Fatalf("keys differ for the same root-relative repo: %s vs %s", a, b)
	}
	if c := procLockKey("/x/.repos", "/x/.repos/ws-2/repo.git"); c == a {
		t.Fatal("different repos share a lock key")
	}
}

// A lock file that cannot be used is a fault, not an idle repo: maintenance
// reports the error instead of silently skipping, and takes nothing.
func TestWithRepoMaintenanceReportsUnusableLockFile(t *testing.T) {
	root := t.TempDir()
	// A regular file where the lock directory must be.
	if err := os.WriteFile(filepath.Join(root, procLockDirName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cache := New(root, testLogger())
	bare := filepath.Join(root, "ws", "repo.git")
	ran, err := cache.WithRepoMaintenance(context.Background(), bare, func(context.Context) error {
		t.Error("maintenance ran without the repo lock")
		return nil
	})
	if ran || err == nil {
		t.Fatalf("ran=%v err=%v, want a reported lock failure", ran, err)
	}
	// Nothing stayed locked: a foreground caller is not blocked in-process.
	if lock := cache.lockForRepo(bare); lock.held {
		t.Fatal("failed maintenance attempt left the repo marked held")
	}
}

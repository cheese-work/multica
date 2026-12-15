//go:build !windows

package repocache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// procLockDirName holds one advisory lock file per repository, directly under
// the cache root. It is a dot directory so no walk over the root's workspace
// directories mistakes it for one.
const procLockDirName = ".locks"

// errProcLockBusy means a non-blocking attempt found another holder.
var errProcLockBusy = errors.New("repository lock held by another process")

// procLock is an open, flock-held lock file. Closing it releases the lock; the
// kernel does the same if the holder dies, so a crashed worker never wedges a
// repository and a live one is never bypassed.
type procLock struct {
	f *os.File
}

func (p *procLock) release() {
	if p == nil || p.f == nil {
		return
	}
	_ = p.f.Close() // closing the only descriptor of this open file drops the flock
	p.f = nil
}

// procLockKey is the canonical identity of a repository across processes: its
// path relative to the cache root when it lives there, so two generations that
// reach the same root through different symlinks still agree on the file.
func procLockKey(root, barePath string) string {
	key := filepath.Clean(barePath)
	if rel, err := filepath.Rel(filepath.Clean(root), key); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		key = rel
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:]) + ".lock"
}

// openProcLockFile opens (creating on first use) the lock file for key inside
// a private, same-owner directory. The file is never unlinked or replaced, so
// every process always contends on the same inode.
func openProcLockFile(root, key string) (*os.File, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("create repo cache root: %w", err)
	}
	dir := filepath.Join(root, procLockDirName)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create repo lock dir: %w", err)
	}
	uid := os.Geteuid()
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open repo lock dir: %w", err)
	}
	defer unix.Close(dirFD)
	var dirStat unix.Stat_t
	if err := unix.Fstat(dirFD, &dirStat); err != nil {
		return nil, fmt.Errorf("stat repo lock dir: %w", err)
	}
	if int(dirStat.Uid) != uid || uint32(dirStat.Mode)&0o077 != 0 {
		return nil, errors.New("repo lock dir must be private and owned by the daemon user")
	}
	fd, err := unix.Openat(dirFD, key, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open repo lock file: %w", err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("stat repo lock file: %w", err)
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != uid {
		_ = unix.Close(fd)
		return nil, errors.New("repo lock file must be a regular file owned by the daemon user")
	}
	return os.NewFile(uintptr(fd), filepath.Join(dir, key)), nil
}

// flockPoll is how often a blocked foreground caller retries. flock cannot be
// interrupted by a context, so waiting is a short poll rather than a stuck
// syscall.
const flockPoll = 5 * time.Millisecond

const flockPollMax = 50 * time.Millisecond

// acquireProcLock takes the exclusive lock for barePath. With wait set it
// polls until ctx ends; otherwise it fails fast with errProcLockBusy.
func acquireProcLock(ctx context.Context, root, barePath string, wait bool) (*procLock, error) {
	f, err := openProcLockFile(root, procLockKey(root, barePath))
	if err != nil {
		return nil, err
	}
	delay := flockPoll
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return &procLock{f: f}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
			_ = f.Close()
			return nil, fmt.Errorf("lock repository: %w", err)
		}
		if !wait {
			_ = f.Close()
			return nil, errProcLockBusy
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, context.Cause(ctx)
		case <-timer.C:
		}
		if delay < flockPollMax {
			delay *= 2
		}
	}
}

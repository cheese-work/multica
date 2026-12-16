//go:build !windows

package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const execSlotCoordLockName = "acquire.lock"

func ensureFlockExecSlotDir(dir string, expectedUID int) error {
	if dir == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("%w: directory must be an absolute path", errExecSlotUnavailable)
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if mkParentErr := os.MkdirAll(filepath.Dir(dir), 0o755); mkParentErr != nil {
			return fmt.Errorf("%w: create parent dir: %w", errExecSlotUnavailable, mkParentErr)
		}
		if mkErr := os.Mkdir(dir, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return fmt.Errorf("%w: create slot dir: %w", errExecSlotUnavailable, mkErr)
		}
	}
	dirFD, err := openValidatedExecSlotDir(dir, expectedUID)
	if err != nil {
		return err
	}
	_ = unix.Close(dirFD)
	return nil
}

func openValidatedExecSlotDir(dir string, expectedUID int) (int, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return -1, fmt.Errorf("%w: directory must be an absolute path", errExecSlotUnavailable)
	}
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("%w: open slot dir: %w", errExecSlotUnavailable, err)
	}
	var dirStat unix.Stat_t
	if err := unix.Fstat(dirFD, &dirStat); err != nil {
		_ = unix.Close(dirFD)
		return -1, fmt.Errorf("%w: stat slot dir: %w", errExecSlotUnavailable, err)
	}
	if uint32(dirStat.Mode)&unix.S_IFMT != unix.S_IFDIR || int(dirStat.Uid) != expectedUID || uint32(dirStat.Mode)&0o7777 != 0o700 {
		_ = unix.Close(dirFD)
		return -1, fmt.Errorf("%w: slot dir failed ownership or mode validation", errExecSlotUnavailable)
	}
	return dirFD, nil
}

func openValidatedExecSlotFile(dirFD int, name string, flags int, mode uint32, expectedUID int) (int, error) {
	fd, err := unix.Openat(dirFD, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
	if err != nil {
		return -1, fmt.Errorf("%w: open %s: %w", errExecSlotUnavailable, name, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("%w: stat %s: %w", errExecSlotUnavailable, name, err)
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != expectedUID || uint32(st.Mode)&0o7777 != 0o600 {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("%w: %s failed ownership or mode validation", errExecSlotUnavailable, name)
	}
	return fd, nil
}

func acquireFlockExecutionSlot(dir string, expectedUID int, maxCap int) (int, *os.File, error) {
	dirFD, err := openValidatedExecSlotDir(dir, expectedUID)
	if err != nil {
		return -1, nil, err
	}
	defer unix.Close(dirFD)

	coordFD, err := openValidatedExecSlotFile(dirFD, execSlotCoordLockName, unix.O_RDWR|unix.O_CREAT, 0o600, expectedUID)
	if err != nil {
		return -1, nil, err
	}
	defer closeFlockFD(coordFD)
	if err := unix.Flock(coordFD, unix.LOCK_EX); err != nil {
		return -1, nil, fmt.Errorf("%w: flock %s: %w", errExecSlotUnavailable, execSlotCoordLockName, err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return -1, nil, fmt.Errorf("%w: list slot dir: %w", errExecSlotUnavailable, err)
	}

	heldCount := 0
	for _, entry := range entries {
		name := entry.Name()
		if name == execSlotCoordLockName {
			continue
		}
		if !strings.HasPrefix(name, "slot-") {
			return -1, nil, fmt.Errorf("%w: unexpected entry %q in slot dir", errExecSlotUnavailable, name)
		}
		idx, parseErr := strconv.Atoi(strings.TrimPrefix(name, "slot-"))
		if parseErr != nil || idx < 0 {
			return -1, nil, fmt.Errorf("%w: invalid slot file name %q", errExecSlotUnavailable, name)
		}
		if idx < maxCap {
			continue
		}
		fd, ferr := openValidatedExecSlotFile(dirFD, name, unix.O_RDONLY, 0, expectedUID)
		if ferr != nil {
			return -1, nil, ferr
		}
		flockErr := unix.Flock(fd, unix.LOCK_SH|unix.LOCK_NB)
		closeFlockFD(fd)
		if flockErr == nil {
			continue
		}
		if errors.Is(flockErr, unix.EWOULDBLOCK) || errors.Is(flockErr, unix.EAGAIN) {
			heldCount++
			continue
		}
		return -1, nil, fmt.Errorf("%w: probe %s: %w", errExecSlotUnavailable, name, flockErr)
	}

	chosenIdx := -1
	chosenFD := -1
	closeChosen := func() {
		if chosenFD >= 0 {
			closeFlockFD(chosenFD)
			chosenFD = -1
			chosenIdx = -1
		}
	}

	for i := 0; i < maxCap; i++ {
		name := fmt.Sprintf("slot-%d", i)
		fd, ferr := openValidatedExecSlotFile(dirFD, name, unix.O_RDWR|unix.O_CREAT, 0o600, expectedUID)
		if ferr != nil {
			closeChosen()
			return -1, nil, ferr
		}
		flockErr := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if flockErr == nil {
			if chosenIdx == -1 {
				chosenIdx = i
				chosenFD = fd
			} else {
				closeFlockFD(fd)
			}
			continue
		}
		_ = unix.Close(fd)
		if errors.Is(flockErr, unix.EWOULDBLOCK) || errors.Is(flockErr, unix.EAGAIN) {
			heldCount++
			continue
		}
		closeChosen()
		return -1, nil, fmt.Errorf("%w: flock %s: %w", errExecSlotUnavailable, name, flockErr)
	}

	if maxCap <= 0 || heldCount >= maxCap || chosenIdx < 0 || chosenFD < 0 {
		closeChosen()
		return -1, nil, errExecSlotBusy
	}

	return chosenIdx, os.NewFile(uintptr(chosenFD), filepath.Join(dir, fmt.Sprintf("slot-%d", chosenIdx))), nil
}

// closeFlockFile releases the flock held on f and closes it.
//
// Closing alone is not enough: a concurrently fork()ed child shares the open
// file description until its execve() closes the O_CLOEXEC copy, and flock is
// tied to the description, so the lock would survive Close() for that window
// and a following non-blocking acquire could spuriously report "busy".
// LOCK_UN drops the lock on the description immediately regardless of any
// inherited copies.
func closeFlockFile(f *os.File) {
	if f == nil {
		return
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}

// closeFlockFD is closeFlockFile for a raw descriptor.
func closeFlockFD(fd int) {
	_ = unix.Flock(fd, unix.LOCK_UN)
	_ = unix.Close(fd)
}

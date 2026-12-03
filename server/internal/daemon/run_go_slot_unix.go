//go:build !windows

package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func acquireGoSlotFile(dir string, expectedUID int) (int, *os.File, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return -1, nil, errGoSlotUnavailable
	}
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, nil, fmt.Errorf("%w: open slot dir: %v", errGoSlotUnavailable, err)
	}
	defer unix.Close(dirFD)

	var dirStat unix.Stat_t
	if err := unix.Fstat(dirFD, &dirStat); err != nil {
		return -1, nil, fmt.Errorf("%w: stat slot dir: %v", errGoSlotUnavailable, err)
	}
	if uint32(dirStat.Mode)&unix.S_IFMT != unix.S_IFDIR || int(dirStat.Uid) != expectedUID || uint32(dirStat.Mode)&0o7777 != 0o700 {
		return -1, nil, fmt.Errorf("%w: slot dir failed ownership or mode validation", errGoSlotUnavailable)
	}

	fds := make([]int, 0, goSlotCount)
	closeAll := func(keep int) {
		for _, fd := range fds {
			if fd != keep {
				_ = unix.Close(fd)
			}
		}
	}

	for i := 0; i < goSlotCount; i++ {
		name := fmt.Sprintf("slot-%d", i)
		fd, err := unix.Openat(dirFD, name, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if err != nil {
			closeAll(-1)
			return -1, nil, fmt.Errorf("%w: open %s: %v", errGoSlotUnavailable, name, err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			_ = unix.Close(fd)
			closeAll(-1)
			return -1, nil, fmt.Errorf("%w: stat %s: %v", errGoSlotUnavailable, name, err)
		}
		if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != expectedUID || uint32(st.Mode)&0o7777 != 0o600 {
			_ = unix.Close(fd)
			closeAll(-1)
			return -1, nil, fmt.Errorf("%w: %s failed ownership or mode validation", errGoSlotUnavailable, name)
		}
		fds = append(fds, fd)
	}

	for i, fd := range fds {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			closeAll(fd)
			return i, os.NewFile(uintptr(fd), filepath.Join(dir, fmt.Sprintf("slot-%d", i))), nil
		}
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			continue
		}
		closeAll(-1)
		return -1, nil, fmt.Errorf("%w: flock slot-%d: %v", errGoSlotUnavailable, i, err)
	}

	closeAll(-1)
	return -1, nil, errGoSlotBusy
}

//go:build linux || darwin

package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// probeFilesystems reads statfs for each path, once per distinct device, so one
// full volume is reported once however many watched paths live on it. A path
// that does not exist yet is probed through its nearest existing parent.
func probeFilesystems(paths []string) []fsSample {
	seen := map[uint64]bool{}
	var out []fsSample
	for _, p := range paths {
		target, err := nearestExisting(p)
		if err != nil {
			// Anything but "does not exist yet" (permission denied, I/O error)
			// means the daemon cannot see the volume it writes to: trip.
			out = append(out, fsSample{Path: p, Err: err})
			continue
		}
		var st syscall.Stat_t
		if err := syscall.Stat(target, &st); err == nil {
			dev := uint64(st.Dev)
			if seen[dev] {
				continue
			}
			seen[dev] = true
		}
		out = append(out, statfsSample(p, target))
	}
	return out
}

func statfsSample(label, target string) fsSample {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(target, &fs); err != nil {
		return fsSample{Path: label, Err: err}
	}
	bsize := uint64(fs.Bsize)
	return fsSample{
		Path:      label,
		Total:     uint64(fs.Blocks) * bsize,
		Avail:     uint64(fs.Bavail) * bsize,
		Files:     uint64(fs.Files),
		FilesFree: uint64(fs.Ffree),
	}
}

// nearestExisting walks up from p only while the path is missing (ENOENT).
// Any other stat error, ENOTDIR (a file where a directory should be) included,
// is returned to the caller: the daemon cannot write there.
func nearestExisting(p string) (string, error) {
	for {
		_, err := os.Stat(p)
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, syscall.ENOENT) {
			return "", err
		}
		next := filepath.Dir(p)
		if next == p {
			return "", err
		}
		p = next
	}
}

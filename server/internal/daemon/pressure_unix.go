//go:build linux || darwin

package daemon

import (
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
		target := nearestExisting(p)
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

func nearestExisting(p string) string {
	for p != "" && p != "/" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		next := filepath.Dir(p)
		if next == p {
			break
		}
		p = next
	}
	return "/"
}

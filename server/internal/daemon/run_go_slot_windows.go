//go:build windows

package daemon

import "os"

func acquireGoSlotFile(string, int) (int, *os.File, error) {
	return -1, nil, errGoSlotUnavailable
}

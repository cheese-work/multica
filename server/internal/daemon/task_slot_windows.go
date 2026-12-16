//go:build windows

package daemon

import (
	"fmt"
	"os"
)

func ensureFlockExecSlotDir(_ string, _ int) error {
	return fmt.Errorf("%w: flock execution slots are unsupported on windows", errExecSlotUnavailable)
}

func acquireFlockExecutionSlot(_ string, _ int, _ int) (int, *os.File, error) {
	return -1, nil, fmt.Errorf("%w: flock execution slots are unsupported on windows", errExecSlotUnavailable)
}

func closeFlockFile(f *os.File) {
	if f != nil {
		_ = f.Close()
	}
}

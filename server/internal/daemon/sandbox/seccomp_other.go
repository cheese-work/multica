//go:build !linux

package sandbox

import "os"

func attachSeccomp(args []string, pins []*os.File) ([]string, []*os.File, error) {
	return args, pins, nil
}

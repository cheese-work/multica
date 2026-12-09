//go:build !linux

package supervisor

import (
	"errors"
	"os"
)

var ErrUnsupportedPlatform = errors.New("Linux daemon supervisor is only supported on Linux")

func verifyBinaryOwner(_ os.FileInfo) error {
	return nil
}

func ReadProcessIdentity(_ int) (ProcessIdentity, error) {
	return ProcessIdentity{}, ErrUnsupportedPlatform
}

func CurrentProcessIdentity() (ProcessIdentity, error) {
	return ProcessIdentity{}, ErrUnsupportedPlatform
}

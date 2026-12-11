//go:build !linux

package sandbox

import "errors"

func protectPreviewHelper() error { return errors.New("preview helper requires Linux") }

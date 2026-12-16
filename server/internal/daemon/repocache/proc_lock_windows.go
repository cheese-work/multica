//go:build windows

package repocache

import (
	"context"
	"errors"
)

// Overlapping worker generations are Linux-only; Windows keeps the in-process
// repo lock, which is the only writer there.
type procLock struct{}

var errProcLockBusy = errors.New("repository lock held by another process")

func (p *procLock) release() {}

func acquireProcLock(context.Context, string, string, bool) (*procLock, error) {
	return nil, nil
}

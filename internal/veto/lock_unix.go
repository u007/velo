//go:build !windows

package veto

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// Lock is an OS-level advisory exclusive lock on a store.
type Lock struct {
	f *os.File
}

// AcquireLock takes an exclusive, non-blocking flock on path.
func AcquireLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s is held by another veto watch: %w", path, err)
	}
	return &Lock{f: f}, nil
}

// Release drops the lock; the OS also releases it if the process dies.
func (l *Lock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	closeErr := l.f.Close()
	l.f = nil
	if err != nil {
		return fmt.Errorf("unlock: %w", err)
	}
	return closeErr
}

// isLinkLimit reports whether err is the hardlink-count limit.
func isLinkLimit(err error) bool {
	return errors.Is(err, syscall.EMLINK)
}

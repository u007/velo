//go:build !windows

package velo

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
func AcquireLock(path string) (*Lock, error) { return acquireLock(path, true) }

// AcquireLockWait takes an exclusive flock on path, blocking until it is free.
func AcquireLockWait(path string) (*Lock, error) { return acquireLock(path, false) }

func acquireLock(path string, nonBlocking bool) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	how := syscall.LOCK_EX
	if nonBlocking {
		how |= syscall.LOCK_NB
	}
	for {
		err = syscall.Flock(int(f.Fd()), how)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		if nonBlocking {
			return nil, fmt.Errorf("lock %s is held by another velo process: %w", path, err)
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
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

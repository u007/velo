//go:build linux

package velo

import "syscall"

// openFDCount counts this process's open handles from /proc/self/fd. The
// listing includes the directory handle the count itself opens, so one is
// subtracted.
func openFDCount() (int64, bool) {
	return countFDDir("/proc/self/fd", 1)
}

// fdProcessLimit is the soft RLIMIT_NOFILE.
func fdProcessLimit() (int64, bool) {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return 0, false
	}
	return clampRlimit(rl.Cur), true
}

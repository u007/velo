//go:build darwin

package velo

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// fdDarwinSelf is the handles the /dev/fd listing itself adds on darwin. The
// directory handle is one; Go's darwin readdir dups it for fdopendir, which is
// a second. Calibrated by TestFDLimitCountCalibration.
const fdDarwinSelf = 2

// openFDCount counts this process's open handles from /dev/fd.
func openFDCount() (int64, bool) {
	return countFDDir("/dev/fd", fdDarwinSelf)
}

// fdProcessLimit is the soft RLIMIT_NOFILE, capped at kern.maxfilesperproc:
// darwin rejects a soft limit above that value, so it is the real ceiling.
func fdProcessLimit() (int64, bool) {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return 0, false
	}
	limit := clampRlimit(rl.Cur)
	if maxFiles, err := unix.SysctlUint32("kern.maxfilesperproc"); err == nil && int64(maxFiles) < limit {
		limit = int64(maxFiles)
	}
	return limit, true
}

//go:build darwin

package velo

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// handleGauges reports this process's open files against its soft limit, and
// the system-wide open files against kern.maxfiles. Every watcher on the
// machine shares kern.maxfiles, so the second gauge is not ours alone.
func handleGauges(int) []handleGauge {
	var gs []handleGauge
	if used, ok := openFDCount(); ok {
		if limit, ok := fdProcessLimit(); ok && limit > 0 {
			gs = append(gs, handleGauge{
				what:   "open files",
				used:   min(used, limit),
				limit:  limit,
				advice: advExcludeFolders + "; " + darwinRaiseAdvice("kern.maxfilesperproc"),
			})
		}
	}
	if used, err := unix.SysctlUint32("kern.num_files"); err == nil {
		if limit, err := unix.SysctlUint32("kern.maxfiles"); err == nil && limit > 0 {
			gs = append(gs, handleGauge{
				what:   "system files",
				used:   min(int64(used), int64(limit)),
				limit:  int64(limit),
				advice: advExcludeFolders + "; " + darwinRaiseAdvice("kern.maxfiles"),
			})
		}
	}
	return gs
}

// watchLimitKnob names the sysctl for a handle-limit failure: ENFILE is the
// system table (kern.maxfiles), EMFILE the per-process cap
// (kern.maxfilesperproc). ENOSPC has no darwin knob.
func watchLimitKnob(err error) string {
	switch {
	case errors.Is(err, syscall.ENFILE):
		return darwinRaiseAdvice("kern.maxfiles")
	case isHandleLimit(err):
		return darwinRaiseAdvice("kern.maxfilesperproc")
	}
	return ""
}

// darwinRaiseAdvice names a kernel ceiling with a sysctl that doubles its
// current value. It never suggests a value above kern.maxfiles, the system
// ceiling a per-process cap cannot exceed.
func darwinRaiseAdvice(name string) string {
	cur, err := unix.SysctlUint32(name)
	if err != nil {
		return darwinRaiseAdviceText(name, 0, 0)
	}
	var sys uint64
	if name == "kern.maxfilesperproc" {
		if v, err := unix.SysctlUint32("kern.maxfiles"); err == nil {
			sys = uint64(v)
		}
	}
	return darwinRaiseAdviceText(name, uint64(cur), sys)
}

// darwinRaiseAdviceText builds the advice line. sys is kern.maxfiles (0 when
// unknown). When the per-process knob already sits at the system ceiling,
// raising it alone is a no-op, so the advice starts with kern.maxfiles.
func darwinRaiseAdviceText(name string, cur, sys uint64) string {
	if cur == 0 {
		return fmt.Sprintf("raise %s: sudo sysctl -w %s=<higher value>", name, name)
	}
	want := cur * 2
	if name == "kern.maxfilesperproc" && sys > 0 && want > sys {
		want = sys
	}
	if name == "kern.maxfilesperproc" && want <= cur {
		return fmt.Sprintf("raise kern.maxfiles first (now %d): sudo sysctl -w kern.maxfiles=<higher value>, then raise %s", sys, name)
	}
	return fmt.Sprintf("raise %s (now %d): sudo sysctl -w %s=%d", name, cur, name, want)
}

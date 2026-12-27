//go:build linux

package velo

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// inotifyMaxWatchesPath is the per-user cap on inotify watches, shared by
// every process of the user.
const inotifyMaxWatchesPath = "/proc/sys/fs/inotify/max_user_watches"

// handleGauges reports this process's open files against its soft limit, and
// the watch count this watcher registered against fs.inotify.max_user_watches.
func handleGauges(watches int) []handleGauge {
	var gs []handleGauge
	if used, ok := openFDCount(); ok {
		if limit, ok := fdProcessLimit(); ok && limit > 0 {
			gs = append(gs, handleGauge{
				what:   "open files",
				used:   min(used, limit),
				limit:  limit,
				advice: advExcludeFolders + "; raise the hard open-file limit (ulimit -Hn, or nofile in /etc/security/limits.conf)",
			})
		}
	}
	if limit, ok := readProcInt(inotifyMaxWatchesPath); ok && limit > 0 {
		gs = append(gs, handleGauge{
			what:   "inotify watches",
			used:   min(int64(watches), limit),
			limit:  limit,
			advice: advExcludeFolders + "; raise fs.inotify.max_user_watches",
		})
	}
	return gs
}

// watchLimitKnob names the Linux setting for a watch-limit failure.
func watchLimitKnob(err error) string {
	switch {
	case errors.Is(err, syscall.ENOSPC):
		return "raise fs.inotify.max_user_watches"
	case errors.Is(err, syscall.ENFILE):
		return "raise fs.file-max"
	case isHandleLimit(err):
		return "raise fs.inotify.max_user_instances or the hard open-file limit"
	}
	return ""
}

// readProcInt reads one integer from a /proc or /sys file.
func readProcInt(path string) (int64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

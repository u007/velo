package velo

import (
	"errors"
	"fmt"
	"math"
	"os"
	"syscall"
)

// fdReserveMargin is the spare handle count kept on top of what a pass needs.
const fdReserveMargin = 4

// fdUsageFn reports the free process file handles. A test replaces it to
// simulate exhaustion without really running out. ok=false means the count is
// unknown, and the headroom check then never stops anything.
var fdUsageFn = fdFree

// isHandleLimit reports whether err is the process or system file-handle limit
// (EMFILE/ENFILE). ENOSPC (disk full) is deliberately not included.
func isHandleLimit(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE)
}

// fdFree returns the process's free file handles: the soft limit minus the
// handles open now. ok=false when either side cannot be read.
func fdFree() (int64, bool) {
	limit, ok := fdProcessLimit()
	if !ok {
		return 0, false
	}
	open, ok := openFDCount()
	if !ok {
		return 0, false
	}
	free := limit - open
	if free < 0 {
		free = 0
	}
	return free, true
}

// fdReserve is the number of free handles a snapshot pass needs before it
// starts: the write lock (one), the source and temp object of each worker
// (two per worker), and a small margin for the watcher and the manifest write.
func fdReserve(workers int) int64 {
	if workers < 1 {
		workers = 1
	}
	return 1 + 2*int64(workers) + fdReserveMargin
}

// checkFDHeadroom returns an error wrapping EMFILE when the process is at or
// below the reserve a pass with that many workers needs. Unknown usage passes.
func checkFDHeadroom(workers int) error {
	free, ok := fdUsageFn()
	if !ok {
		return nil
	}
	reserve := fdReserve(workers)
	if free > reserve {
		return nil
	}
	return fmt.Errorf("only %d file handles free, reserve is %d: %w", free, reserve, syscall.EMFILE)
}

// clampRlimit converts a kernel rlimit to int64, treating RLIM_INFINITY and
// anything above MaxInt64 as MaxInt64.
func clampRlimit(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

// countFDDir counts the entries of a directory that lists this process's open
// handles (/proc/self/fd, /dev/fd), minus self handles that the listing itself
// adds. When the directory cannot be opened or read because the process is out
// of handles, every handle is in use: it returns a saturated count, so the free
// count reads as zero rather than unknown.
func countFDDir(dir string, self int64) (int64, bool) {
	f, err := os.Open(dir)
	if err != nil {
		if isHandleLimit(err) {
			return math.MaxInt64, true
		}
		return 0, false
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		if isHandleLimit(err) {
			return math.MaxInt64, true
		}
		return 0, false
	}
	n := int64(len(names)) - self
	if n < 0 {
		n = 0
	}
	return n, true
}

// maxWorkers is the largest worker count among the targets a shared watch pass
// runs, the figure fdReserve must cover.
func maxWorkers(targets []WatchTarget, idx []int) int {
	m := 1
	for _, i := range idx {
		if w := targets[i].Config.Workers; w > m {
			m = w
		}
	}
	return m
}

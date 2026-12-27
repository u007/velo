//go:build !darwin && !linux

package velo

// openFDCount is unsupported here: the handle count is unknown, so the
// headroom check never stops the watcher on this platform.
func openFDCount() (int64, bool) { return 0, false }

// fdProcessLimit is unsupported here (see openFDCount).
func fdProcessLimit() (int64, bool) { return 0, false }

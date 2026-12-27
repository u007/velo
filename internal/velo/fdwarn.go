package velo

// lowHandleThreshold is the usage fraction at which a file-handle ceiling is
// reported as low.
const lowHandleThreshold = 0.8

// advExcludeFolders is the first step of every handle or watch advice: fewer
// watched folders means fewer descriptors and inotify watches.
const advExcludeFolders = "exclude large folders in .veloignore"

// handleGaugesFn reads the platform's handle ceilings. A test replaces it.
// watches is the number of directories and files this watcher registered.
var handleGaugesFn = handleGauges

// handleGauge is one ceiling the watcher shares with the rest of the system.
type handleGauge struct {
	what   string // the resource, e.g. "open files"
	used   int64  // in use now, never above limit
	limit  int64  // the ceiling; 0 means unknown and the gauge is ignored
	advice string // one line: the setting that raises this ceiling
}

// lowHandleWarner logs one warning per crossing of lowHandleThreshold. It
// re-arms once every gauge is back below the threshold.
type lowHandleWarner struct {
	warned bool
}

// check reads the gauges and logs the worst one as a single line when it
// reaches the threshold for the first time since the last re-arm.
func (w *lowHandleWarner) check(logf func(string, ...any), gauges []handleGauge) {
	var worst *handleGauge
	worstRatio := -1.0
	for i := range gauges {
		g := &gauges[i]
		if g.limit <= 0 {
			continue
		}
		used := min(g.used, g.limit)
		if r := float64(used) / float64(g.limit); r > worstRatio {
			worst, worstRatio = g, r
		}
	}
	if worst == nil || worstRatio < lowHandleThreshold {
		w.warned = false
		return
	}
	if w.warned {
		return
	}
	w.warned = true
	logf("warning: low file handles: %d/%d %s; %s",
		min(worst.used, worst.limit), worst.limit, worst.what, worst.advice)
}

// watchLimitAdvice is the advice line for a watch-limit failure: the
// .veloignore step, the platform's knob for this error (when it has one), and
// the poll fallback. It is always one line.
func watchLimitAdvice(err error) string {
	knob := watchLimitKnob(err)
	if knob == "" {
		return advExcludeFolders + "; or use watchMode = poll"
	}
	return advExcludeFolders + "; " + knob + "; or use watchMode = poll"
}

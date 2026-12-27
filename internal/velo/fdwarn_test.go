package velo

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const lowHandlePrefix = "warning: low file handles: "

// testAdviceTail is the advice line testGauge carries.
const testAdviceTail = "; raise the limit"

// stubHandleGauges replaces handleGaugesFn for one test and restores it on cleanup.
func stubHandleGauges(t *testing.T, fn func(int) []handleGauge) {
	t.Helper()
	old := handleGaugesFn
	handleGaugesFn = fn
	t.Cleanup(func() { handleGaugesFn = old })
}

// stubFreeHandles makes the headroom check see free handles, so only the
// warning is under test.
func stubFreeHandles(t *testing.T, free int64) {
	t.Helper()
	old := fdUsageFn
	fdUsageFn = func() (int64, bool) { return free, true }
	t.Cleanup(func() { fdUsageFn = old })
}

// testGauge is an open-files gauge with a fixed advice line.
func testGauge(used, limit int64) handleGauge {
	return handleGauge{what: "open files", used: used, limit: limit, advice: advExcludeFolders + testAdviceTail}
}

// recordLogs returns a logf that keeps every formatted line.
func recordLogs() (func(string, ...any), *[]string) {
	var lines []string
	return func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }, &lines
}

// TestLowHandleWarnerOncePerCrossing: a warning fires when usage reaches 80%,
// not again while it stays above, and fires again only after usage drops below
// 80% and climbs back.
func TestLowHandleWarnerOncePerCrossing(t *testing.T) {
	logf, lines := recordLogs()
	var w lowHandleWarner
	steps := []struct {
		used int64
		want int // warnings logged after this check
	}{
		{79, 0},
		{80, 1},  // crossing 80%
		{95, 1},  // still above: no repeat
		{50, 1},  // drops below: re-armed, nothing logged
		{90, 2},  // second crossing
		{100, 2}, // still above
	}
	for _, s := range steps {
		w.check(logf, []handleGauge{testGauge(s.used, 100)})
		if len(*lines) != s.want {
			t.Fatalf("after used=%d: %d warnings, want %d: %q", s.used, len(*lines), s.want, *lines)
		}
	}
}

// TestLowHandleWarnerLineFormat: the single line starts with the exact text
// ocode matches, then used/limit, then the advice as its final line.
func TestLowHandleWarnerLineFormat(t *testing.T) {
	logf, lines := recordLogs()
	var w lowHandleWarner
	w.check(logf, []handleGauge{testGauge(85, 100)})
	if len(*lines) != 1 {
		t.Fatalf("warnings = %d, want 1", len(*lines))
	}
	line := (*lines)[0]
	if want := lowHandlePrefix + "85/100 open files; exclude large folders in .veloignore; raise the limit"; line != want {
		t.Fatalf("line = %q\nwant   %q", line, want)
	}
	if strings.ContainsAny(line, "\r\n") {
		t.Fatalf("warning must be one log line: %q", line)
	}
}

// TestLowHandleWarnerNamesWorstGauge: the warning describes the gauge closest
// to its limit; a gauge with no known limit is ignored.
func TestLowHandleWarnerNamesWorstGauge(t *testing.T) {
	logf, lines := recordLogs()
	var w lowHandleWarner
	w.check(logf, []handleGauge{
		{what: "open files", used: 10, limit: 100, advice: "a"},
		{what: "system files", used: 90, limit: 100, advice: "b"},
		{what: "unknown", used: 5, limit: 0, advice: "c"},
	})
	if len(*lines) != 1 {
		t.Fatalf("warnings = %d, want 1: %q", len(*lines), *lines)
	}
	if want := lowHandlePrefix + "90/100 system files; b"; (*lines)[0] != want {
		t.Fatalf("line = %q, want %q", (*lines)[0], want)
	}
}

// TestLowHandleWarnerNoGauges: an empty or unknown reading never warns and
// never arms the warning.
func TestLowHandleWarnerNoGauges(t *testing.T) {
	logf, lines := recordLogs()
	var w lowHandleWarner
	w.check(logf, nil)
	w.check(logf, []handleGauge{{what: "open files", used: 99, limit: 0}})
	if len(*lines) != 0 {
		t.Fatalf("warnings = %q, want none", *lines)
	}
}

// TestLowHandleWatchFSMultiWarnsAfterPass runs the real watcher. Registration
// reads 10%, the post-pass read is 90%: the warning must come once, after the
// pass wrote LAST, and must not repeat on later passes while usage stays high.
func TestLowHandleWatchFSMultiWarnsAfterPass(t *testing.T) {
	tgt := fdWatchTarget(t)
	tgt.Config.Interval = 20 * time.Millisecond
	stubFreeHandles(t, 1<<20)
	var calls atomic.Int32
	stubHandleGauges(t, func(int) []handleGauge {
		if calls.Add(1) == 1 {
			return []handleGauge{testGauge(10, 100)}
		}
		return []handleGauge{testGauge(90, 100)}
	})

	var mu sync.Mutex
	var warnings []string
	var lastAtWarn string
	logf := func(f string, a ...any) {
		line := fmt.Sprintf(f, a...)
		if !strings.HasPrefix(line, lowHandlePrefix) {
			return
		}
		id, _ := tgt.Engine.Store.LastID()
		mu.Lock()
		defer mu.Unlock()
		warnings = append(warnings, line)
		lastAtWarn = id
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(warnings)
	}

	done := make(chan struct{})
	res := make(chan error, 1)
	go func() { res <- watchFSMulti([]WatchTarget{tgt}, []int{0}, done, logf) }()
	// stop closes done and waits for the watcher exactly once, whether the test
	// ends early (cleanup) or after its own check.
	var stopOnce sync.Once
	var watchErr error
	stop := func() error {
		stopOnce.Do(func() {
			close(done)
			watchErr = <-res
		})
		return watchErr
	}
	t.Cleanup(func() { _ = stop() })

	waitUntil(t, 10*time.Second, "the post-pass warning", func() bool { return count() == 1 })
	if lastAtWarn == "" {
		t.Fatal("warning fired before the pass wrote LAST; it must check after the pass")
	}

	// A later change runs another pass; usage is still high, so no second warning.
	first, _ := tgt.Engine.Store.LastID()
	if err := os.WriteFile(filepath.Join(tgt.Config.Root, "b.txt"), []byte("bravo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, "a second pass", func() bool {
		last, err := tgt.Engine.Store.LastID()
		return err == nil && last != first
	})
	if n := count(); n != 1 {
		t.Fatalf("warnings = %d after a second pass at the same level, want 1", n)
	}
	if err := stop(); err != nil {
		t.Fatalf("watchFSMulti err = %v, want nil on done", err)
	}
}

// TestWatchLimitAdviceNamesKnobs: every watch-limit error ends with the
// platform's knob, and the advice always starts with the .veloignore step.
// Whether the knob is named, and which one, depends on the platform.
func TestWatchLimitAdviceNamesKnobs(t *testing.T) {
	type knobCase struct {
		name string
		err  error
		want []string
		not  []string
	}
	var cases []knobCase
	switch runtime.GOOS {
	case "darwin":
		cases = []knobCase{
			{"EMFILE", syscall.EMFILE, []string{"sysctl -w kern.maxfilesperproc="}, []string{"ulimit", "sysctl -w kern.maxfiles="}},
			{"ENFILE", syscall.ENFILE, []string{"sysctl -w kern.maxfiles="}, []string{"ulimit", "maxfilesperproc"}},
			{"ENOSPC", syscall.ENOSPC, nil, []string{"ulimit", "sysctl", "max_user_watches"}},
		}
	case "linux":
		cases = []knobCase{
			{"EMFILE", syscall.EMFILE, []string{"hard open-file limit", "max_user_instances"}, []string{"sysctl"}},
			{"ENFILE", syscall.ENFILE, []string{"fs.file-max"}, []string{"sysctl"}},
			{"ENOSPC", syscall.ENOSPC, []string{"fs.inotify.max_user_watches"}, []string{"sysctl"}},
		}
	default:
		cases = []knobCase{
			{"EMFILE", syscall.EMFILE, nil, []string{"ulimit", "sysctl"}},
			{"ENOSPC", syscall.ENOSPC, nil, []string{"ulimit", "sysctl"}},
		}
	}
	for _, c := range cases {
		got := watchLimitError(c.err).Error()
		advice := got[strings.LastIndex(got, "; ")+2:]
		if !strings.HasPrefix(got, "fsnotify:") {
			t.Errorf("%s: %q lacks the fsnotify prefix", c.name, got)
		}
		if !strings.Contains(got, advExcludeFolders+"; ") {
			t.Errorf("%s: %q lacks the .veloignore step first", c.name, got)
		}
		if !strings.HasSuffix(got, "; or use watchMode = poll") {
			t.Errorf("%s: %q must end with the poll fallback as its final line", c.name, got)
		}
		if strings.ContainsAny(got, "\r\n") {
			t.Errorf("%s: advice must be one line: %q", c.name, got)
		}
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q, want it to name %q (final part %q)", c.name, got, w, advice)
			}
		}
		for _, n := range c.not {
			if strings.Contains(got, n) {
				t.Errorf("%s: %q must not name %q", c.name, got, n)
			}
		}
	}
}

// TestHandleGaugesReadable: on darwin and linux the gauges are readable and
// well formed; elsewhere there are none, so the warning is a no-op.
func TestHandleGaugesReadable(t *testing.T) {
	gs := handleGauges(3)
	switch runtime.GOOS {
	case "darwin", "linux":
		if len(gs) == 0 {
			t.Fatalf("no handle gauges on %s", runtime.GOOS)
		}
	default:
		if len(gs) != 0 {
			t.Fatalf("handle gauges on %s = %+v, want none", runtime.GOOS, gs)
		}
	}
	for _, g := range gs {
		if g.limit <= 0 || g.used < 0 || g.used > g.limit {
			t.Errorf("gauge %s: used=%d limit=%d, want 0 <= used <= limit, limit > 0", g.what, g.used, g.limit)
		}
		if !strings.HasPrefix(g.advice, advExcludeFolders+"; ") || strings.ContainsAny(g.advice, "\r\n") {
			t.Errorf("gauge %s: advice %q must be one line starting with the .veloignore step", g.what, g.advice)
		}
	}
}

// emfileKnob is the setting an EMFILE message must name on this platform.
func emfileKnob() string {
	switch runtime.GOOS {
	case "darwin":
		return "kern.maxfilesperproc"
	case "linux":
		return "hard open-file limit"
	}
	return advExcludeFolders
}

// enospcKnob is the setting an ENOSPC (watch limit) message must name here.
func enospcKnob() string {
	if runtime.GOOS == "linux" {
		return "fs.inotify.max_user_watches"
	}
	return advExcludeFolders
}

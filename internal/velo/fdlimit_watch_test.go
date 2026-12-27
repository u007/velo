package velo

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

// stubFDUsage replaces fdUsageFn for one test and restores it on cleanup.
func stubFDUsage(t *testing.T, fn func() (int64, bool)) {
	t.Helper()
	old := fdUsageFn
	fdUsageFn = fn
	t.Cleanup(func() { fdUsageFn = old })
}

// fdWatchTarget is one fsnotify target over a fresh root with a single file.
func fdWatchTarget(t *testing.T) WatchTarget {
	t.Helper()
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	cfg.WatchMode = "fsnotify"
	cfg.Interval = time.Hour
	cfg.Workers = 2
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(root, cfg.DestAbs)
	store.SetCodec(PlainCodec())
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return WatchTarget{Engine: NewEngine(store), Config: cfg, Filter: filter}
}

// runWatchFSMultiWithin runs watchFSMulti on one target and fails the test if
// it has not returned within d. done is closed on return so the watcher exits.
func runWatchFSMultiWithin(t *testing.T, tgt WatchTarget, d time.Duration, done chan struct{}) error {
	t.Helper()
	res := make(chan error, 1)
	go func() {
		res <- watchFSMulti([]WatchTarget{tgt}, []int{0}, done, func(string, ...any) {})
	}()
	select {
	case err := <-res:
		return err
	case <-time.After(d):
		close(done)
		<-res
		t.Fatalf("watchFSMulti did not return within %s", d)
		return nil
	}
}

func TestHandleLimitPredicate(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"EMFILE", syscall.EMFILE, true},
		{"ENFILE", syscall.ENFILE, true},
		{"wrapped EMFILE", errors.Join(errors.New("open x"), syscall.EMFILE), true},
		{"ENOSPC is disk full, not a handle limit", syscall.ENOSPC, false},
		{"EACCES", syscall.EACCES, false},
		{"plain error", errors.New("boom"), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := isHandleLimit(c.err); got != c.want {
			t.Errorf("isHandleLimit(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestHandleFDHeadroomDecision(t *testing.T) {
	if got := fdReserve(0); got != fdReserve(1) {
		t.Fatalf("fdReserve(0) = %d, want the one-worker reserve %d", got, fdReserve(1))
	}
	if got, want := fdReserve(4), int64(1+2*4+fdReserveMargin); got != want {
		t.Fatalf("fdReserve(4) = %d, want %d", got, want)
	}
	reserve := fdReserve(4)
	var free int64
	var ok bool
	stubFDUsage(t, func() (int64, bool) { return free, ok })
	cases := []struct {
		name    string
		free    int64
		ok      bool
		wantErr bool
	}{
		{"plenty free", reserve + 100, true, false},
		{"one above reserve", reserve + 1, true, false},
		{"at reserve stops", reserve, true, true},
		{"none free stops", 0, true, true},
		{"unknown usage never stops", 0, false, false},
	}
	for _, c := range cases {
		free, ok = c.free, c.ok
		err := checkFDHeadroom(4)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: checkFDHeadroom err = %v, wantErr %v", c.name, err, c.wantErr)
		}
		if err != nil && !isHandleLimit(err) {
			t.Errorf("%s: headroom error %v must satisfy isHandleLimit", c.name, err)
		}
	}
}

func TestFDLimitWatchLimitMessages(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{syscall.EMFILE, "too many open files"},
		{syscall.ENFILE, "too many open files"},
	} {
		got := watchLimitError(c.err)
		if !strings.Contains(got.Error(), c.want) || !strings.Contains(got.Error(), advExcludeFolders) {
			t.Errorf("watchLimitError(%v) = %q, want %q and the .veloignore step", c.err, got, c.want)
		}
		if !errors.Is(got, c.err) {
			t.Errorf("watchLimitError(%v) must keep the cause for errors.Is", c.err)
		}
	}
	if got := watchLimitError(syscall.ENOSPC); !strings.Contains(got.Error(), enospcKnob()) {
		t.Errorf("ENOSPC message changed: %q", got)
	}
}

// TestFDLimitWatchFSMultiStopsOnLowHeadroom: the initial batch sees too few
// handles, so the watcher returns the limit error before any pass runs.
func TestFDLimitWatchFSMultiStopsOnLowHeadroom(t *testing.T) {
	tgt := fdWatchTarget(t)
	stubFDUsage(t, func() (int64, bool) { return 1, true })
	err := runWatchFSMultiWithin(t, tgt, 10*time.Second, make(chan struct{}))
	if !errors.Is(err, syscall.EMFILE) || !strings.Contains(err.Error(), "too many open files") {
		t.Fatalf("watchFSMulti err = %v, want a too-many-open-files EMFILE error", err)
	}
	if last, lerr := tgt.Engine.Store.LastID(); lerr != nil || last != "" {
		t.Fatalf("a pass ran despite low headroom: LAST=%q err=%v", last, lerr)
	}
}

// TestFDLimitWatchFSMultiChecksAfterPass: headroom is fine before the pass and
// gone after it (the pass consumed handles). The pass completes, then the
// watcher stops with the limit error.
func TestFDLimitWatchFSMultiChecksAfterPass(t *testing.T) {
	tgt := fdWatchTarget(t)
	var calls atomic.Int32
	stubFDUsage(t, func() (int64, bool) {
		if calls.Add(1) == 1 {
			return 1000, true
		}
		return 1, true
	})
	err := runWatchFSMultiWithin(t, tgt, 10*time.Second, make(chan struct{}))
	if !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("watchFSMulti err = %v, want EMFILE after the pass", err)
	}
	if calls.Load() < 2 {
		t.Fatalf("headroom checked %d time(s), want before and after the pass", calls.Load())
	}
	if last, lerr := tgt.Engine.Store.LastID(); lerr != nil || last == "" {
		t.Fatalf("the pass should have completed before the after-check: LAST=%q err=%v", last, lerr)
	}
}

// TestFDLimitWatchFSMultiUnknownUsageRuns: when usage cannot be read the
// watcher keeps running (the pass runs and the watcher ends only on done).
func TestFDLimitWatchFSMultiUnknownUsageRuns(t *testing.T) {
	tgt := fdWatchTarget(t)
	stubFDUsage(t, func() (int64, bool) { return 0, false })
	done := make(chan struct{})
	res := make(chan error, 1)
	go func() {
		res <- watchFSMulti([]WatchTarget{tgt}, []int{0}, done, func(string, ...any) {})
	}()
	waitUntil(t, 10*time.Second, "initial pass to write LAST", func() bool {
		last, err := tgt.Engine.Store.LastID()
		return err == nil && last != ""
	})
	close(done)
	if err := <-res; err != nil {
		t.Fatalf("watchFSMulti err = %v, want nil on done", err)
	}
}

// TestFDLimitWatchStartFailureNamesAdvice: a watcher that cannot start because
// the process is out of handles must surface the same actionable advice as a
// mid-run limit failure.
func TestFDLimitWatchStartFailureNamesAdvice(t *testing.T) {
	tgt := fdWatchTarget(t)
	old := newFSWatcher
	newFSWatcher = func() (*fsnotify.Watcher, error) { return nil, syscall.EMFILE }
	t.Cleanup(func() { newFSWatcher = old })
	err := runWatchFSMultiWithin(t, tgt, 5*time.Second, make(chan struct{}))
	if !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("watchFSMulti err = %v, want EMFILE", err)
	}
	if !strings.Contains(err.Error(), "start watcher") || !strings.Contains(err.Error(), advExcludeFolders) {
		t.Fatalf("start failure %q must keep start context and name the .veloignore step", err)
	}
}

// TestFDLimitOpenCountTracksHandles: the handle count must rise by exactly the
// number of files opened, otherwise the headroom arithmetic is off.
func TestFDLimitOpenCountTracksHandles(t *testing.T) {
	base, ok := openFDCount()
	if !ok {
		t.Skip("handle count unavailable on this platform")
	}
	var files []*os.File
	for i := 0; i < 3; i++ {
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	after, ok := openFDCount()
	for _, f := range files {
		f.Close()
	}
	if !ok {
		t.Fatal("handle count became unavailable")
	}
	if delta := after - base; delta != 3 {
		t.Fatalf("open count rose by %d after 3 opens, want 3", delta)
	}
}

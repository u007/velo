package velo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

// TestWatchTreeSkipsIgnoredAndDest verifies watcher registration excludes
// ignored directories and the store, both at startup and for new directories.
func TestWatchTreeSkipsIgnoredAndDest(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"src", "node_modules/pkg", ".velo/snapshots/x", "__pycache__"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Skipf("fsnotify unavailable: %v", err)
	}
	defer w.Close()
	watched := map[string]watchEntry{}
	if err := addWatchTreeFor(w, root, "", filter, 0, watched, t.Logf); err != nil {
		t.Fatal(err)
	}
	if _, ok := watched[root]; !ok {
		t.Error("root should be watched")
	}
	if _, ok := watched[filepath.Join(root, "src")]; !ok {
		t.Error("src should be watched")
	}
	if _, ok := watched[filepath.Join(root, "node_modules")]; ok {
		t.Error("node_modules must not be watched")
	}
	if _, ok := watched[filepath.Join(root, "__pycache__")]; ok {
		t.Error("__pycache__ must not be watched")
	}
	if _, ok := watched[filepath.Join(root, ".velo")]; ok {
		t.Error("dest must not be watched")
	}

	// New directories created after startup: same rules must hold.
	newDirs := []string{"node_modules/newpkg", ".velo/late", "late-src"}
	for _, dir := range newDirs {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := addWatchTreeFor(w, root, "node_modules/newpkg", filter, 0, watched, t.Logf); err != nil {
		t.Fatal(err)
	}
	if err := addWatchTreeFor(w, root, ".velo/late", filter, 0, watched, t.Logf); err != nil {
		t.Fatal(err)
	}
	if err := addWatchTreeFor(w, root, "late-src", filter, 0, watched, t.Logf); err != nil {
		t.Fatal(err)
	}
	if _, ok := watched[filepath.Join(root, "node_modules", "newpkg")]; ok {
		t.Error("a new dir under an ignored dir must not be watched")
	}
	if _, ok := watched[filepath.Join(root, ".velo", "late")]; ok {
		t.Error("a new dir under dest must not be watched")
	}
	if _, ok := watched[filepath.Join(root, "late-src")]; !ok {
		t.Error("a new admitted dir should be watched")
	}
}

func TestWatchModeValidation(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	if cfg.WatchMode != "poll" {
		t.Errorf("default watchMode = %q, want poll", cfg.WatchMode)
	}
	if _, err := LoadConfig(root, Overrides{WatchMode: "bogus"}); err == nil {
		t.Error("invalid watchMode must fail validation")
	}
}

// TestWatchMultiUsesOneWatcher proves several fsnotify roots share a single
// watcher instead of opening one per root.
func TestWatchMultiUsesOneWatcher(t *testing.T) {
	makeTarget := func(t *testing.T) WatchTarget {
		t.Helper()
		root := t.TempDir()
		cfg := DefaultConfig(root)
		cfg.DestAbs = filepath.Join(root, ".velo")
		cfg.WatchMode = "fsnotify"
		cfg.Interval = time.Hour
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
	t1 := makeTarget(t)
	t2 := makeTarget(t)

	var count int32
	old := newFSWatcher
	newFSWatcher = func() (*fsnotify.Watcher, error) {
		atomic.AddInt32(&count, 1)
		return fsnotify.NewWatcher()
	}
	defer func() { newFSWatcher = old }()

	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- WatchMulti([]WatchTarget{t1, t2}, stop, nil) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		last1, _ := t1.Engine.Store.LastID()
		last2, _ := t2.Engine.Store.LastID()
		if last1 != "" && last2 != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(stop)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WatchMulti: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WatchMulti did not stop")
	}
	if got := atomic.LoadInt32(&count); got != 1 {
		t.Errorf("watchers created = %d, want 1", got)
	}
}

// TestWatchLimitErrorMapping checks that kernel watch/open-file limits produce
// actionable errors naming the setting to raise.
func TestWatchLimitErrorMapping(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{syscall.ENOSPC, enospcKnob()},
		{syscall.EMFILE, emfileKnob()},
	}
	for _, c := range cases {
		got := watchLimitError(c.err)
		if !strings.Contains(got.Error(), c.want) {
			t.Errorf("watchLimitError(%v) = %q, want %q", c.err, got, c.want)
		}
	}
	other := errors.New("boom")
	if got := watchLimitError(other); !strings.Contains(got.Error(), "boom") {
		t.Errorf("watchLimitError should wrap the cause, got %q", got)
	}
}

// fsRig is one fsnotify-mode root run through WatchMulti, with a snapshot store
// the test can read. Tests use short intervals; nothing here relies on polling.
type fsRig struct {
	t      *testing.T
	root   string
	cfg    Config
	filter *Filter
	store  *Store
	stop   chan struct{}
	done   chan error
}

func newFSRig(t *testing.T, interval time.Duration, cliIgnore []string, setup func(root string)) *fsRig {
	t.Helper()
	root := t.TempDir()
	if setup != nil {
		setup(root)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	cfg.WatchMode = "fsnotify"
	cfg.Interval = interval
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, cliIgnore, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(root, cfg.DestAbs)
	store.SetCodec(PlainCodec())
	return &fsRig{t: t, root: root, cfg: cfg, filter: filter, store: store,
		stop: make(chan struct{}), done: make(chan error, 1)}
}

// start runs the watcher; cleanup stops it before the temp dir is removed.
func (r *fsRig) start(logf func(string, ...any)) {
	r.t.Helper()
	go func() {
		r.done <- WatchMulti([]WatchTarget{{Engine: NewEngine(r.store), Config: r.cfg, Filter: r.filter}}, r.stop, logf)
	}()
	r.t.Cleanup(r.shutdown)
}

func (r *fsRig) shutdown() {
	close(r.stop)
	select {
	case err := <-r.done:
		if err != nil {
			r.t.Errorf("WatchMulti: %v", err)
		}
	case <-time.After(5 * time.Second):
		r.t.Error("WatchMulti did not stop")
	}
}

// snap returns the latest snapshot ID and the set of paths it holds.
func (r *fsRig) snap() (string, map[string]bool) {
	id, err := r.store.LastID()
	if err != nil || id == "" {
		return "", nil
	}
	meta, err := r.store.ReadMeta(id)
	if err != nil {
		return "", nil
	}
	paths := make(map[string]bool, len(meta.Entries))
	for _, e := range meta.Entries {
		paths[e.Path] = true
	}
	return id, paths
}

func waitUntil(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

// putFile writes a file, creating parents. Safe to call from any goroutine.
func putFile(path, data string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(data), 0o644)
}

// setFSBatchHook observes every fsnotify batch pass for the rest of the test.
func setFSBatchHook(t *testing.T, fn func()) {
	t.Helper()
	old := fsBatchHook
	fsBatchHook = fn
	t.Cleanup(func() { fsBatchHook = old })
}

// TestFSWatchConstantWritesStillBatchOneIntervalAfterFirstChange: writes every
// 10ms for longer than the test's deadline. Each event used to reset a quiet
// timer, so nothing ran until the 5s cap. One timer started by the first
// change must produce a snapshot about one interval later, while writes go on.
func TestFSWatchConstantWritesStillBatchOneIntervalAfterFirstChange(t *testing.T) {
	const interval = 200 * time.Millisecond
	r := newFSRig(t, interval, nil, func(root string) {
		if err := putFile(filepath.Join(root, "seed.txt"), "seed\n"); err != nil {
			t.Fatal(err)
		}
	})
	r.start(nil)
	waitUntil(t, 5*time.Second, "initial snapshot", func() bool {
		id, _ := r.snap()
		return id != ""
	})

	stopWrites := make(chan struct{})
	var writes sync.WaitGroup
	writes.Add(1)
	go func() {
		defer writes.Done()
		for i := 0; ; i++ {
			select {
			case <-stopWrites:
				return
			case <-time.After(10 * time.Millisecond):
			}
			_ = putFile(filepath.Join(r.root, "live.txt"), fmt.Sprint(i))
		}
	}()
	defer func() {
		close(stopWrites)
		writes.Wait()
	}()

	waitUntil(t, 1200*time.Millisecond, "a batch containing the constantly-written file while writes continue",
		func() bool {
			_, paths := r.snap()
			return paths["live.txt"]
		})
}

// TestFSWatchChangeDuringPassLandsInNextBatch: a write made while a pass is
// running (here from the pass's own log line) must not be in that pass's
// snapshot, and must be batched one interval after the pass ends, not sooner.
// The lower bound holds deterministically: the batch timer is only armed after
// the pass returns, and then waits a full interval. Exact upper bounds are not
// asserted, so a loaded machine cannot make this flaky.
func TestFSWatchChangeDuringPassLandsInNextBatch(t *testing.T) {
	const interval = 300 * time.Millisecond
	var (
		mu      sync.Mutex
		wrote   bool
		firstID string
		passEnd time.Time
	)
	r := newFSRig(t, interval, nil, func(root string) {
		if err := putFile(filepath.Join(root, "seed.txt"), "seed\n"); err != nil {
			t.Fatal(err)
		}
	})
	logf := func(format string, args ...any) {
		if !strings.HasPrefix(format, "snapshot ") {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if wrote {
			return
		}
		wrote = true
		firstID, _ = r.store.LastID()
		if err := putFile(filepath.Join(r.root, "during.txt"), "during\n"); err != nil {
			t.Errorf("write during pass: %v", err)
		}
		passEnd = time.Now()
	}
	r.start(logf)

	waitUntil(t, 5*time.Second, "the write made during the first pass to be batched", func() bool {
		_, paths := r.snap()
		return paths["during.txt"]
	})
	observed := time.Now()

	mu.Lock()
	defer mu.Unlock()
	if !wrote {
		t.Fatal("the pass log hook never fired; the test did not exercise a write during a pass")
	}
	if firstID == "" {
		t.Fatal("no snapshot was created by the first pass")
	}
	meta, err := r.store.ReadMeta(firstID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range meta.Entries {
		if e.Path == "during.txt" {
			t.Fatal("the write made during the pass leaked into that pass's snapshot")
		}
	}
	if got := observed.Sub(passEnd); got < interval {
		t.Errorf("next batch observed %s after the pass ended; want at least one interval (%s)", got, interval)
	}
}

// TestFSWatchRecreatedDirectoryIsWatchedAgain: a deleted and recreated folder
// was never watched again, because its path stayed in the registration map.
// Writes inside it must reach a snapshot without any polling.
func TestFSWatchRecreatedDirectoryIsWatchedAgain(t *testing.T) {
	const interval = 150 * time.Millisecond
	r := newFSRig(t, interval, nil, func(root string) {
		if err := putFile(filepath.Join(root, "pkg", "a.txt"), "a\n"); err != nil {
			t.Fatal(err)
		}
	})
	r.start(nil)
	waitUntil(t, 5*time.Second, "initial snapshot with pkg/a.txt", func() bool {
		_, paths := r.snap()
		return paths["pkg/a.txt"]
	})

	if err := os.RemoveAll(filepath.Join(r.root, "pkg")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "snapshot without the deleted pkg/a.txt", func() bool {
		_, paths := r.snap()
		return !paths["pkg/a.txt"]
	})

	if err := putFile(filepath.Join(r.root, "pkg", "seed2.txt"), "2\n"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "snapshot of the recreated directory", func() bool {
		_, paths := r.snap()
		return paths["pkg/seed2.txt"]
	})
	// The batch that picked up seed2 ran after the recreated directory was
	// registered, so a later write in it must produce an event and a snapshot.
	if err := putFile(filepath.Join(r.root, "pkg", "later.txt"), "later\n"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "write inside the recreated directory to be batched", func() bool {
		_, paths := r.snap()
		return paths["pkg/later.txt"]
	})
}

// TestFSWatchIgnoredAndChmodEventsStartNoBatch counts batch passes through
// fsBatchHook. Writes under ignored paths and chmod-only changes must start no
// batch. A real write afterwards must, so the watcher is known to be alive.
func TestFSWatchIgnoredAndChmodEventsStartNoBatch(t *testing.T) {
	const interval = 100 * time.Millisecond
	var passes int32
	setFSBatchHook(t, func() { atomic.AddInt32(&passes, 1) })
	r := newFSRig(t, interval, []string{"*.tmp", "cache/"}, func(root string) {
		if err := putFile(filepath.Join(root, "seed.txt"), "seed\n"); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "cache"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "node_modules", "pkg"), 0o755); err != nil {
			t.Fatal(err)
		}
	})
	r.start(nil)
	waitUntil(t, 5*time.Second, "initial snapshot", func() bool {
		id, _ := r.snap()
		return id != ""
	})
	base := atomic.LoadInt32(&passes)

	deadline := time.Now().Add(6 * interval)
	for i := 0; time.Now().Before(deadline); i++ {
		_ = putFile(filepath.Join(r.root, "scratch.tmp"), fmt.Sprint(i))
		_ = putFile(filepath.Join(r.root, "cache", "x.dat"), fmt.Sprint(i))
		_ = putFile(filepath.Join(r.root, "node_modules", "pkg", "index.js"), fmt.Sprint(i))
		mode := os.FileMode(0o600)
		if i%2 == 0 {
			mode = 0o644
		}
		_ = os.Chmod(filepath.Join(r.root, "seed.txt"), mode)
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(3 * interval)
	if got := atomic.LoadInt32(&passes) - base; got != 0 {
		t.Errorf("ignored writes and chmod-only events started %d batch(es); want 0", got)
	}

	if err := putFile(filepath.Join(r.root, "real.txt"), "real\n"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "control: a real write is batched", func() bool {
		_, paths := r.snap()
		return paths["real.txt"]
	})
	if atomic.LoadInt32(&passes) == base {
		t.Error("control: a real write should have started a batch")
	}
}

// TestFSEventRelevant pins the scan-mirroring relevance rule used to decide
// whether an event starts the batch timer.
func TestFSEventRelevant(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, []string{"*.tmp", "cache/"}, []string{"cache/keep.txt"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		rel   string
		isDir bool
		want  bool
	}{
		{".", true, true},
		{"src", true, true},
		{"src/a.go", false, true},
		{"notes.tmp", false, false},
		{"node_modules/pkg/index.js", false, false},
		{"cache", true, true}, // an include below keeps the walk going
		{"cache/x.dat", false, false},
		{"cache/keep.txt", false, true},
	}
	for _, c := range cases {
		if got := fsEventRelevant(filter, c.rel, c.isDir); got != c.want {
			t.Errorf("fsEventRelevant(%q, dir=%v) = %v, want %v", c.rel, c.isDir, got, c.want)
		}
	}
}

// TestForgetWatchedDropsPathAndDescendants: removing a directory must forget
// it and its subtree, but not a sibling that only shares a name prefix.
func TestForgetWatchedDropsPathAndDescendants(t *testing.T) {
	watched := map[string]watchEntry{"/r/a": {owner: 0, isDir: true}, "/r/a/b": {owner: 0, isDir: true}, "/r/ab": {owner: 0, isDir: true}, "/r/c": {owner: 0, isDir: true}}
	forgetWatched(watched, "/r/a")
	want := map[string]watchEntry{"/r/ab": {owner: 0, isDir: true}, "/r/c": {owner: 0, isDir: true}}
	if len(watched) != len(want) {
		t.Fatalf("watched after forget = %v, want %v", watched, want)
	}
	for k := range want {
		if _, ok := watched[k]; !ok {
			t.Errorf("%s was forgotten but should remain", k)
		}
	}
}

// TestReregisterFSWatchesDropsStaleEntries covers the overflow path: stale
// records are dropped and the live tree is registered again.
func TestReregisterFSWatchesDropsStaleEntries(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Skipf("fsnotify unavailable: %v", err)
	}
	defer w.Close()
	targets := []WatchTarget{{Config: cfg, Filter: filter}}
	ghost := filepath.Join(root, "ghost")
	watched := map[string]watchEntry{ghost: {owner: 0, isDir: true}}
	if err := reregisterFSWatches(w, targets, []int{0}, watched, t.Logf); err != nil {
		t.Fatal(err)
	}
	if _, ok := watched[ghost]; ok {
		t.Error("a stale record for a vanished directory must be dropped")
	}
	if _, ok := watched[filepath.Join(root, "src")]; !ok {
		t.Error("the live src directory must be registered again")
	}
}

// TestAddWatchTreeIgnoresVanishedDirectory: a directory that disappears before
// it can be walked or added is not an error; the watcher must keep running.
func TestAddWatchTreeIgnoresVanishedDirectory(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Skipf("fsnotify unavailable: %v", err)
	}
	defer w.Close()
	watched := map[string]watchEntry{}
	if err := addWatchTreeFor(w, root, "gone", filter, 0, watched, t.Logf); err != nil {
		t.Fatalf("a vanished directory must not be fatal: %v", err)
	}
	if len(watched) != 0 {
		t.Errorf("nothing should be registered for a vanished directory, got %v", watched)
	}
}

// waitForWriteEvent drains the raw watcher until a Write event for name arrives.
func waitForWriteEvent(t *testing.T, w *fsnotify.Watcher, name string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-w.Events:
			if !ok {
				t.Fatal("event channel closed")
			}
			if ev.Name == name && ev.Has(fsnotify.Write) {
				return
			}
		case <-w.Errors:
		case <-deadline:
			t.Fatalf("no Write event for %s", name)
		}
	}
}

// TestAddWatchTreeSurvivesEntryChurn: kqueue opens every entry of a directory
// while registering it, so an entry created and deleted during the walk fails
// the Add with ENOENT although the directory is alive. The directory must still
// be registered, and an edit inside it must be reported.
func TestAddWatchTreeSurvivesEntryChurn(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Skipf("fsnotify unavailable: %v", err)
	}
	defer w.Close()

	for round := 0; round < 40; round++ {
		rel := fmt.Sprintf("d%02d", round)
		dir := filepath.Join(root, rel)
		for j := 0; j < 4; j++ {
			if err := putFile(filepath.Join(dir, fmt.Sprintf("seed%d.txt", j)), "seed\n"); err != nil {
				t.Fatal(err)
			}
		}
		stop := make(chan struct{})
		var churn sync.WaitGroup
		churn.Add(1)
		go func() {
			defer churn.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				name := filepath.Join(dir, fmt.Sprintf("churn-%d.tmp", n%4))
				_ = os.WriteFile(name, []byte("x"), 0o644)
				_ = os.Remove(name)
			}
		}()
		watched := map[string]watchEntry{}
		err := addWatchTreeFor(w, root, rel, filter, 0, watched, t.Logf)
		close(stop)
		churn.Wait()
		if err != nil {
			t.Fatalf("round %d: registering %s: %v", round, rel, err)
		}
		if _, ok := watched[dir]; !ok {
			t.Fatalf("round %d: %s is alive but was not registered (skipped after an entry vanished)", round, rel)
		}
		target := filepath.Join(dir, "seed0.txt")
		if err := os.WriteFile(target, []byte("edited\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		waitForWriteEvent(t, w, target)
	}
}

// TestFSWatchRenamedDirectoryReleasesFSNotifyWatches: after `mv a b`, a/sub is
// forgotten by our map, but fsnotify still holds its old watch (the inode now
// at b/sub). A recreated a/sub then never reports its files, so an edit inside
// it starts no batch.
func TestFSWatchRenamedDirectoryReleasesFSNotifyWatches(t *testing.T) {
	const interval = 100 * time.Millisecond
	var passes int32
	setFSBatchHook(t, func() { atomic.AddInt32(&passes, 1) })
	r := newFSRig(t, interval, nil, func(root string) {
		if err := putFile(filepath.Join(root, "a", "sub", "x.txt"), "x\n"); err != nil {
			t.Fatal(err)
		}
	})
	r.start(nil)
	waitUntil(t, 5*time.Second, "initial snapshot with a/sub/x.txt", func() bool {
		_, paths := r.snap()
		return paths["a/sub/x.txt"]
	})

	if err := os.Rename(filepath.Join(r.root, "a"), filepath.Join(r.root, "b")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "snapshot after the rename", func() bool {
		_, paths := r.snap()
		return paths["b/sub/x.txt"] && !paths["a/sub/x.txt"]
	})

	if err := putFile(filepath.Join(r.root, "a", "sub", "y.txt"), "y\n"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "snapshot of the recreated a/sub", func() bool {
		_, paths := r.snap()
		return paths["a/sub/y.txt"]
	})

	base := settleBatches(t, &passes, 3*interval)
	if err := os.WriteFile(filepath.Join(r.root, "a", "sub", "y.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "an edit inside the recreated a/sub starts a batch", func() bool {
		return atomic.LoadInt32(&passes) > base
	})
}

// TestAddWatchTreeSkipsUnreadableDirectory: a directory that cannot be read
// (fs.ErrPermission) is logged and skipped; it must not fail the registration
// of the whole tree. An unreadable file inside a readable directory is the
// control: fsnotify already skips it, so that directory stays registered.
func TestAddWatchTreeSkipsUnreadableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a mode-0 directory")
	}
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Skipf("fsnotify unavailable: %v", err)
	}
	defer w.Close()

	locked := filepath.Join(root, "locked")
	open := filepath.Join(root, "open")
	if err := putFile(filepath.Join(locked, "secret.txt"), "s\n"); err != nil {
		t.Fatal(err)
	}
	if err := putFile(filepath.Join(open, "a.txt"), "a\n"); err != nil {
		t.Fatal(err)
	}
	if err := putFile(filepath.Join(open, "hidden.txt"), "h\n"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(open, "hidden.txt"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	watched := map[string]watchEntry{}
	if err := addWatchTreeFor(w, root, "", filter, 0, watched, t.Logf); err != nil {
		t.Fatalf("an unreadable directory must be skipped, not fatal: %v", err)
	}
	if _, ok := watched[locked]; ok {
		t.Error("the unreadable directory must not be registered")
	}
	if _, ok := watched[open]; !ok {
		t.Error("a readable directory with an unreadable file must still be registered")
	}
}

// settleBatches waits until no batch pass has run for quiet, so a pass armed by
// earlier churn cannot be mistaken for the one an edit starts.
func settleBatches(t *testing.T, passes *int32, quiet time.Duration) int32 {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	last := atomic.LoadInt32(passes)
	for time.Now().Before(deadline) {
		time.Sleep(quiet)
		now := atomic.LoadInt32(passes)
		if now == last {
			return now
		}
		last = now
	}
	t.Fatal("batch passes never settled")
	return 0
}

// TestFSWatchRenamedDirectoryClearsStaleFileWatches: a file directly inside a
// renamed directory keeps its fsnotify watch under the old name. A new file
// with the same name must still be watched after the directory is recreated.
func TestFSWatchRenamedDirectoryClearsStaleFileWatches(t *testing.T) {
	const interval = 100 * time.Millisecond
	var passes int32
	setFSBatchHook(t, func() { atomic.AddInt32(&passes, 1) })
	r := newFSRig(t, interval, nil, func(root string) {
		if err := putFile(filepath.Join(root, "a", "top.txt"), "old\n"); err != nil {
			t.Fatal(err)
		}
	})
	r.start(nil)
	waitUntil(t, 5*time.Second, "initial snapshot with a/top.txt", func() bool {
		_, paths := r.snap()
		return paths["a/top.txt"]
	})

	if err := os.Rename(filepath.Join(r.root, "a"), filepath.Join(r.root, "b")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "snapshot after the rename", func() bool {
		_, paths := r.snap()
		return paths["b/top.txt"] && !paths["a/top.txt"]
	})
	if err := putFile(filepath.Join(r.root, "a", "top.txt"), "new\n"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "snapshot of the recreated a/top.txt", func() bool {
		_, paths := r.snap()
		return paths["a/top.txt"]
	})
	base := settleBatches(t, &passes, 3*interval)

	if err := os.WriteFile(filepath.Join(r.root, "a", "top.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "an edit to the recreated a/top.txt starts a batch", func() bool {
		return atomic.LoadInt32(&passes) > base
	})
}

// TestFSWatchUnreadableReplacementKeepsWatcherAlive: renaming an unreadable file
// over a watched one makes kqueue report an open error from the event path. That
// must be logged, not end the watcher.
func TestFSWatchUnreadableReplacementKeepsWatcherAlive(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a mode-0 file")
	}
	const interval = 100 * time.Millisecond
	r := newFSRig(t, interval, nil, func(root string) {
		if err := putFile(filepath.Join(root, "f.txt"), "v1\n"); err != nil {
			t.Fatal(err)
		}
	})
	r.start(nil)
	waitUntil(t, 5*time.Second, "initial snapshot with f.txt", func() bool {
		_, paths := r.snap()
		return paths["f.txt"]
	})

	src := filepath.Join(r.root, "unreadable.src")
	if err := putFile(src, "secret\n"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(src, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(src, filepath.Join(r.root, "f.txt")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * interval)

	if err := putFile(filepath.Join(r.root, "real.txt"), "real\n"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "control: the watcher still batches after the unreadable replacement", func() bool {
		_, paths := r.snap()
		return paths["real.txt"]
	})
}

// TestFSWatchChurningDirectoriesRegisterAndBatch: directories whose entries
// churn while the watcher registers them must still be watched, so an edit
// after the churn starts a batch.
func TestFSWatchChurningDirectoriesRegisterAndBatch(t *testing.T) {
	const interval = 100 * time.Millisecond
	var passes int32
	setFSBatchHook(t, func() { atomic.AddInt32(&passes, 1) })
	r := newFSRig(t, interval, nil, func(root string) {
		for d := 0; d < 4; d++ {
			if err := putFile(filepath.Join(root, fmt.Sprintf("d%d", d), "seed.txt"), "seed\n"); err != nil {
				t.Fatal(err)
			}
		}
	})
	stop := make(chan struct{})
	var churn sync.WaitGroup
	for d := 0; d < 4; d++ {
		dir := filepath.Join(r.root, fmt.Sprintf("d%d", d))
		churn.Add(1)
		go func() {
			defer churn.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				name := filepath.Join(dir, fmt.Sprintf("churn-%d.tmp", n%4))
				_ = os.WriteFile(name, []byte("x"), 0o644)
				_ = os.Remove(name)
			}
		}()
	}
	r.start(nil)
	waitUntil(t, 5*time.Second, "initial snapshot", func() bool {
		id, _ := r.snap()
		return id != ""
	})
	time.Sleep(200 * time.Millisecond)
	close(stop)
	churn.Wait()
	base := settleBatches(t, &passes, 3*interval)

	if err := os.WriteFile(filepath.Join(r.root, "d2", "seed.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "an edit in a churned directory starts a batch", func() bool {
		return atomic.LoadInt32(&passes) > base
	})
}

// TestAddWatchTreeKeepsDirectoryWithDanglingSymlink: a dangling symlink makes
// fsnotify fail the directory's Add on every attempt, though the directory is
// alive. That is not fatal: the directory stays registered, its regular files
// are watched one by one, and the walk continues into its subdirectories.
func TestAddWatchTreeKeepsDirectoryWithDanglingSymlink(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Skipf("fsnotify unavailable: %v", err)
	}
	defer w.Close()

	d := filepath.Join(root, "d")
	if err := putFile(filepath.Join(d, "seed.txt"), "seed\n"); err != nil {
		t.Fatal(err)
	}
	if err := putFile(filepath.Join(d, "zz.txt"), "zz\n"); err != nil {
		t.Fatal(err)
	}
	if err := putFile(filepath.Join(d, "sub", "seed.txt"), "sub\n"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "missing-target"), filepath.Join(d, "dangling")); err != nil {
		t.Fatal(err)
	}
	watched := map[string]watchEntry{}
	if err := addWatchTreeFor(w, root, "", filter, 0, watched, t.Logf); err != nil {
		t.Fatalf("a dangling symlink must not be fatal: %v", err)
	}
	for _, want := range []string{d, filepath.Join(d, "sub"), filepath.Join(d, "zz.txt")} {
		if _, ok := watched[want]; !ok {
			t.Errorf("%s should be registered; got %v", want, watched)
		}
	}
	if _, ok := watched[filepath.Join(d, "dangling")]; ok {
		t.Error("the dangling symlink itself must not be registered")
	}
}

// TestFSWatchDanglingSymlinkKeepsWatcherAlive: a directory holding a dangling
// symlink must not end the watcher. Creations in it, in its subdirectories, and
// edits to files sorted after the symlink must all start batches.
func TestFSWatchDanglingSymlinkKeepsWatcherAlive(t *testing.T) {
	const interval = 100 * time.Millisecond
	var passes int32
	setFSBatchHook(t, func() { atomic.AddInt32(&passes, 1) })
	r := newFSRig(t, interval, nil, func(root string) {
		for _, f := range []string{"d/seed.txt", "d/zz.txt", "d/sub/seed.txt"} {
			if err := putFile(filepath.Join(root, filepath.FromSlash(f)), "x\n"); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(filepath.Join(root, "missing-target"), filepath.Join(root, "d", "dangling")); err != nil {
			t.Fatal(err)
		}
	})
	r.start(nil)
	waitUntil(t, 5*time.Second, "initial snapshot with d/zz.txt", func() bool {
		_, paths := r.snap()
		return paths["d/zz.txt"]
	})

	base := settleBatches(t, &passes, 3*interval)
	if err := putFile(filepath.Join(r.root, "d", "new.txt"), "new\n"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "a file created beside the dangling symlink starts a batch", func() bool {
		_, paths := r.snap()
		return paths["d/new.txt"] && atomic.LoadInt32(&passes) > base
	})

	base = settleBatches(t, &passes, 3*interval)
	if err := putFile(filepath.Join(r.root, "d", "sub", "new2.txt"), "new\n"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "a file created in a subdirectory starts a batch", func() bool {
		_, paths := r.snap()
		return paths["d/sub/new2.txt"] && atomic.LoadInt32(&passes) > base
	})

	base = settleBatches(t, &passes, 3*interval)
	if err := os.WriteFile(filepath.Join(r.root, "d", "zz.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "an edit to a file sorted after the dangling symlink starts a batch", func() bool {
		return atomic.LoadInt32(&passes) > base
	})
}

// TestFSWatchDanglingSymlinkInNewDirKeepsWatcherAlive: the same must hold when
// the directory and its dangling symlink appear while the watcher is running.
func TestFSWatchDanglingSymlinkInNewDirKeepsWatcherAlive(t *testing.T) {
	const interval = 100 * time.Millisecond
	var passes int32
	setFSBatchHook(t, func() { atomic.AddInt32(&passes, 1) })
	r := newFSRig(t, interval, nil, func(root string) {
		if err := putFile(filepath.Join(root, "seed.txt"), "seed\n"); err != nil {
			t.Fatal(err)
		}
	})
	r.start(nil)
	waitUntil(t, 5*time.Second, "initial snapshot", func() bool {
		id, _ := r.snap()
		return id != ""
	})

	d2 := filepath.Join(r.root, "d2")
	if err := putFile(filepath.Join(d2, "seed.txt"), "seed\n"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(r.root, "missing-target"), filepath.Join(d2, "dangling")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "snapshot of the new directory", func() bool {
		_, paths := r.snap()
		return paths["d2/seed.txt"]
	})

	base := settleBatches(t, &passes, 3*interval)
	if err := putFile(filepath.Join(d2, "new.txt"), "new\n"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "a file created in the new directory starts a batch", func() bool {
		_, paths := r.snap()
		return paths["d2/new.txt"] && atomic.LoadInt32(&passes) > base
	})
}

// TestFSWatchRemovalOfIndividuallyWatchedFileArmsBatch: a file watched one by
// one (because its directory could not be registered as a whole) is still a
// file. Removing a name that a dir-only ignore pattern excludes, such as .env,
// must classify it as a file and start a batch.
func TestFSWatchRemovalOfIndividuallyWatchedFileArmsBatch(t *testing.T) {
	const interval = 100 * time.Millisecond
	var passes int32
	setFSBatchHook(t, func() { atomic.AddInt32(&passes, 1) })
	r := newFSRig(t, interval, nil, func(root string) {
		for _, f := range []string{"d/seed.txt", "d/.env", "d/zz.txt"} {
			if err := putFile(filepath.Join(root, filepath.FromSlash(f)), "x\n"); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(filepath.Join(root, "missing-target"), filepath.Join(root, "d", "dangling")); err != nil {
			t.Fatal(err)
		}
	})
	r.start(nil)
	waitUntil(t, 5*time.Second, "initial snapshot with d/.env", func() bool {
		_, paths := r.snap()
		return paths["d/.env"]
	})

	base := settleBatches(t, &passes, 3*interval)
	if err := os.Remove(filepath.Join(r.root, "d", ".env")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "removing an individually watched .env file starts a batch", func() bool {
		_, paths := r.snap()
		return !paths["d/.env"] && atomic.LoadInt32(&passes) > base
	})
}

// TestWatchErrorHandler: overflow re-registers watches and arms a batch, a
// transient unreadable/vanished entry arms a batch quietly, and a failed
// re-register or an unexpected error stops the watcher with the error.
func TestWatchErrorHandler(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Skipf("fsnotify unavailable: %v", err)
	}
	defer w.Close()

	var checks, arms int
	h := &watchErrorHandler{
		w:       w,
		targets: []WatchTarget{{Config: cfg, Filter: filter}},
		idx:     []int{0},
		watched: map[string]watchEntry{},
		logf:    func(string, ...any) {},
		check:   func() { checks++ },
		armBatch: func() {
			arms++
		},
	}

	stop, err := h.handle(fsnotify.ErrEventOverflow)
	if stop || err != nil {
		t.Fatalf("overflow: stop=%v err=%v, want stop=false err=nil", stop, err)
	}
	if arms != 1 || checks != 1 {
		t.Fatalf("overflow: arms=%d checks=%d, want 1 and 1", arms, checks)
	}
	if _, ok := h.watched[root]; !ok {
		t.Errorf("overflow must re-register the live tree, got %v", h.watched)
	}

	for _, transient := range []error{os.ErrPermission, os.ErrNotExist} {
		before := arms
		stop, err = h.handle(transient)
		if stop || err != nil {
			t.Fatalf("transient %v: stop=%v err=%v, want stop=false err=nil", transient, stop, err)
		}
		if arms != before+1 {
			t.Fatalf("transient %v: arms=%d, want %d", transient, arms, before+1)
		}
	}

	stop, err = h.handle(errors.New("boom"))
	if !stop || err == nil {
		t.Fatalf("unexpected error: stop=%v err=%v, want stop=true with an error", stop, err)
	}

	wClosed, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	if err := wClosed.Close(); err != nil {
		t.Fatal(err)
	}
	h.w = wClosed
	h.watched = map[string]watchEntry{}
	stop, err = h.handle(fsnotify.ErrEventOverflow)
	if !stop || err == nil {
		t.Fatalf("failed re-register: stop=%v err=%v, want stop=true with an error", stop, err)
	}
}

// TestFSWatchCreatedDirectoryChecksHandleGauges: registering a new directory
// checks the handle gauges right away, not only after the next pass.
func TestFSWatchCreatedDirectoryChecksHandleGauges(t *testing.T) {
	var checks int32
	old := handleGaugesFn
	handleGaugesFn = func(int) []handleGauge {
		atomic.AddInt32(&checks, 1)
		return nil
	}
	t.Cleanup(func() { handleGaugesFn = old })
	r := newFSRig(t, time.Hour, nil, func(root string) {
		if err := putFile(filepath.Join(root, "seed.txt"), "seed\n"); err != nil {
			t.Fatal(err)
		}
	})
	r.start(nil)
	waitUntil(t, 5*time.Second, "initial snapshot", func() bool {
		id, _ := r.snap()
		return id != ""
	})
	base := atomic.LoadInt32(&checks)
	if err := os.Mkdir(filepath.Join(r.root, "fresh"), 0o755); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "creating a directory checks the handle gauges", func() bool {
		return atomic.LoadInt32(&checks) > base
	})
}

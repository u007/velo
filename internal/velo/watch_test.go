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
	watched := map[string]int{}
	if err := addWatchTreeFor(w, root, "", filter, 0, watched); err != nil {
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
	if err := addWatchTreeFor(w, root, "node_modules/newpkg", filter, 0, watched); err != nil {
		t.Fatal(err)
	}
	if err := addWatchTreeFor(w, root, ".velo/late", filter, 0, watched); err != nil {
		t.Fatal(err)
	}
	if err := addWatchTreeFor(w, root, "late-src", filter, 0, watched); err != nil {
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
		{syscall.ENOSPC, "fs.inotify.max_user_watches"},
		{syscall.EMFILE, "ulimit -n"},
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

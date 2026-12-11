package velo

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
)

// newFSWatcher is injectable so tests can count watcher creation.
var newFSWatcher = fsnotify.NewWatcher

// WatchTarget is one root to watch.
type WatchTarget struct {
	Engine *Engine
	Config Config
	Filter *Filter
}

// Watch runs one root's watch loop.
func Watch(eng *Engine, cfg Config, filter *Filter, stop <-chan struct{}, logf func(string, ...any)) error {
	return WatchMulti([]WatchTarget{{Engine: eng, Config: cfg, Filter: filter}}, stop, logf)
}

// WatchMulti runs every target in one process. Poll targets get their own
// ticker; all fsnotify targets share ONE watcher (inotify's per-user watcher
// instance limit is small), and every event is routed to the root that owns
// its path. The fsnotify mode is strict: watcher, registration and
// watch-limit failures are returned, never silently downgraded to polling.
func WatchMulti(targets []WatchTarget, stop <-chan struct{}, logf func(string, ...any)) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if len(targets) == 0 {
		return fmt.Errorf("no watch targets")
	}
	var locks []*Lock
	defer func() {
		for _, l := range locks {
			l.Release()
		}
	}()
	// Prepare every store first (the lock file lives inside it), then take the
	// per-store advisory locks.
	for _, t := range targets {
		if err := t.Engine.Store.Ensure(); err != nil {
			return err
		}
	}
	for _, t := range targets {
		l, err := AcquireLock(t.Engine.Store.LockPath())
		if err != nil {
			return err
		}
		locks = append(locks, l)
	}

	done := make(chan struct{})
	var once sync.Once
	closeDone := func() { once.Do(func() { close(done) }) }
	go func() {
		select {
		case <-stop:
			closeDone()
		case <-done:
		}
	}()

	var fsIdx, pollIdx []int
	for i, t := range targets {
		switch t.Config.WatchMode {
		case "fsnotify":
			fsIdx = append(fsIdx, i)
		case "poll", "":
			pollIdx = append(pollIdx, i)
		default:
			return fmt.Errorf("unknown watchMode %q", t.Config.WatchMode)
		}
	}

	var wg sync.WaitGroup
	for _, i := range pollIdx {
		t := targets[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := watchPollLoop(t, done, logf); err != nil {
				logf("watch %s: %v", t.Config.Root, err)
			}
		}()
	}

	var fsErr error
	if len(fsIdx) > 0 {
		fsErr = watchFSMulti(targets, fsIdx, done, logf)
		closeDone()
	}
	wg.Wait()
	return fsErr
}

func runSnapshotOnce(eng *Engine, cfg Config, filter *Filter, stop <-chan struct{}, logf func(string, ...any)) error {
	res, err := eng.Snapshot(SnapshotOptions{Config: cfg, Filter: filter, Stop: stop, Logf: logf})
	if errors.Is(err, ErrInterrupted) {
		logf("snapshot interrupted (%s); stopping", cfg.Root)
		return nil
	}
	if err != nil {
		return err
	}
	if res.Created {
		logf("snapshot %s: +%d ~%d -%d", SnapshotLabel(res.ID), len(res.Added), len(res.Modified), len(res.Deleted))
	}
	return nil
}

func watchPollLoop(t WatchTarget, stop <-chan struct{}, logf func(string, ...any)) error {
	if err := runSnapshotOnce(t.Engine, t.Config, t.Filter, stop, logf); err != nil {
		logf("snapshot error (%s): %v", t.Config.Root, err)
	}
	ticker := time.NewTicker(t.Config.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return nil
		case <-ticker.C:
			if err := runSnapshotOnce(t.Engine, t.Config, t.Filter, stop, logf); err != nil {
				logf("snapshot error (%s): %v", t.Config.Root, err)
			}
		}
	}
}

const (
	debounceQuiet = 300 * time.Millisecond
	debounceCap   = 5 * time.Second
)

// watchFSMulti shares one fsnotify watcher across every fsnotify target.
func watchFSMulti(targets []WatchTarget, idx []int, done <-chan struct{}, logf func(string, ...any)) error {
	w, err := newFSWatcher()
	if err != nil {
		return fmt.Errorf("fsnotify: start watcher: %w", err)
	}
	defer w.Close()

	watched := map[string]int{} // absolute dir -> target index
	for _, i := range idx {
		t := targets[i]
		if err := addWatchTreeFor(w, t.Config.Root, "", t.Filter, i, watched); err != nil {
			return err
		}
	}
	if len(watched) == 0 {
		return fmt.Errorf("fsnotify: no directories could be watched")
	}

	runAll := func() {
		for _, i := range idx {
			t := targets[i]
			if err := runSnapshotOnce(t.Engine, t.Config, t.Filter, done, logf); err != nil {
				logf("snapshot error (%s): %v", t.Config.Root, err)
			}
		}
	}

	var quiet, capTimer *time.Timer
	var quietC, capC <-chan time.Time
	resetTimers := func() {
		if quiet != nil {
			quiet.Stop()
		}
		quiet = time.NewTimer(debounceQuiet)
		quietC = quiet.C
		if capTimer == nil {
			capTimer = time.NewTimer(debounceCap)
			capC = capTimer.C
		}
	}
	stopTimers := func() {
		if quiet != nil {
			quiet.Stop()
			quiet = nil
			quietC = nil
		}
		if capTimer != nil {
			capTimer.Stop()
			capTimer = nil
			capC = nil
		}
	}
	defer stopTimers()

	runAll()
	for {
		select {
		case <-done:
			return nil
		case ev, ok := <-w.Events:
			if !ok {
				return fmt.Errorf("fsnotify: event channel closed")
			}
			owner, ok := ownerOf(ev.Name, targets, idx)
			if !ok {
				continue
			}
			t := targets[owner]
			if underDest(ev.Name, t.Config.DestAbs, t.Filter.destRel) {
				continue
			}
			if ev.Op&fsnotify.Create != 0 {
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					if rel, relErr := filepath.Rel(t.Config.Root, ev.Name); relErr == nil {
						relSlash := filepath.ToSlash(rel)
						if !t.Filter.Ignored(relSlash, true) || t.Filter.MayDescend(relSlash) {
							if err := addWatchTreeFor(w, t.Config.Root, relSlash, t.Filter, owner, watched); err != nil {
								return err
							}
						}
					}
				}
			}
			resetTimers()
		case err, ok := <-w.Errors:
			if !ok {
				return fmt.Errorf("fsnotify: error channel closed")
			}
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				logf("fsnotify: event queue overflow; running a full scan of all roots")
				runAll()
				continue
			}
			return watchLimitError(err)
		case <-quietC:
			stopTimers()
			runAll()
		case <-capC:
			stopTimers()
			runAll()
		}
	}
}

// ownerOf returns the target whose root contains path, preferring the longest
// root when roots nest.
func ownerOf(path string, targets []WatchTarget, idx []int) (int, bool) {
	best := -1
	bestLen := -1
	for _, i := range idx {
		root := targets[i].Config.Root
		rel, err := filepath.Rel(root, path)
		if err != nil {
			continue
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if len(root) > bestLen {
			best = i
			bestLen = len(root)
		}
	}
	return best, best >= 0
}

func underDest(path, destAbs, destRel string) bool {
	if destRel == "" {
		return false
	}
	if path == destAbs {
		return true
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	return abs == destAbs || strings.HasPrefix(abs, destAbs+string(filepath.Separator))
}

// addWatchTreeFor registers root/dirRel and every admitted subdirectory under
// owner. It applies the same ignore filter snapshot scanning uses and never
// watches the store.
func addWatchTreeFor(w *fsnotify.Watcher, root, dirRel string, filter *Filter, owner int, watched map[string]int) error {
	start := filepath.Join(root, filepath.FromSlash(dirRel))
	return filepath.WalkDir(start, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("fsnotify: walk %s: %w", path, walkErr)
		}
		if !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return fmt.Errorf("fsnotify: relative path for %s: %w", path, err)
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash != "." {
			if filter.destRel != "" && (relSlash == filter.destRel || strings.HasPrefix(relSlash, filter.destRel+"/")) {
				return filepath.SkipDir
			}
			// Ignored directories are not watched, with one exception: when an
			// anchored negation or include may match beneath them, scanning
			// descends there, so the watcher must too (logged in decisions).
			if filter.Ignored(relSlash, true) && !filter.MayDescend(relSlash) {
				return filepath.SkipDir
			}
		}
		if _, ok := watched[path]; ok {
			return nil
		}
		if err := w.Add(path); err != nil {
			return watchLimitError(err)
		}
		watched[path] = owner
		return nil
	})
}

// watchLimitError converts kernel watch-limit failures into actionable errors.
func watchLimitError(err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		return fmt.Errorf("fsnotify: watch limit reached (%v); raise fs.inotify.max_user_watches or use watchMode = poll", err)
	}
	if errors.Is(err, syscall.EMFILE) {
		return fmt.Errorf("fsnotify: too many open files (%v); raise ulimit -n or use watchMode = poll", err)
	}
	return fmt.Errorf("fsnotify: %w", err)
}

// StatusSummary compares the live tree against the latest snapshot.
func StatusSummary(cfg Config, filter *Filter, store *Store) ([]LogEntry, error) {
	lastID, err := store.LastID()
	if err != nil {
		return nil, err
	}
	scanned, _, err := Scan(cfg.Root, filter)
	if err != nil {
		return nil, err
	}
	prev := map[string]Entry{}
	if lastID != "" {
		m, err := store.ReadMeta(lastID)
		if err != nil {
			return nil, err
		}
		for _, ent := range m.Entries {
			prev[ent.Path] = ent
		}
	}
	var out []LogEntry
	for rel, fp := range scanned {
		ent, had := prev[rel]
		if !had {
			out = append(out, LogEntry{Status: "A", Path: rel})
			continue
		}
		if ent.Size != fp.Size || ent.MtimeUnixNano != fp.MtimeUnixNano || ent.Mode != fp.Mode {
			out = append(out, LogEntry{Status: "M", Path: rel})
		}
	}
	for rel := range prev {
		if _, ok := scanned[rel]; !ok {
			out = append(out, LogEntry{Status: "D", Path: rel})
		}
	}
	sortEntries(out)
	return out, nil
}

// DiffStatus compares two snapshot manifests (or one snapshot against the
// live tree when bID is empty).
func DiffStatus(store *Store, cfg Config, filter *Filter, aID, bID string) ([]LogEntry, error) {
	if aID == "" {
		aID = bID
		bID = ""
	}
	aMeta, err := store.ReadMeta(aID)
	if err != nil {
		return nil, err
	}
	aEntries := map[string]Entry{}
	for _, ent := range aMeta.Entries {
		aEntries[ent.Path] = ent
	}
	bEntries := map[string]Entry{}
	if bID == "" {
		scanned, _, err := Scan(cfg.Root, filter)
		if err != nil {
			return nil, err
		}
		for rel, fp := range scanned {
			bEntries[rel] = Entry{Path: rel, Size: fp.Size, MtimeUnixNano: fp.MtimeUnixNano, Mode: fp.Mode}
		}
	} else {
		bMeta, err := store.ReadMeta(bID)
		if err != nil {
			return nil, err
		}
		for _, ent := range bMeta.Entries {
			bEntries[ent.Path] = ent
		}
	}
	var out []LogEntry
	for rel, b := range bEntries {
		a, had := aEntries[rel]
		if !had {
			out = append(out, LogEntry{Status: "A", Path: rel})
			continue
		}
		changed := a.Hash != b.Hash
		if b.Hash == "" {
			changed = a.Size != b.Size || a.MtimeUnixNano != b.MtimeUnixNano
		}
		if changed {
			out = append(out, LogEntry{Status: "M", Path: rel})
		}
	}
	for rel := range aEntries {
		if _, ok := bEntries[rel]; !ok {
			out = append(out, LogEntry{Status: "D", Path: rel})
		}
	}
	sortEntries(out)
	return out, nil
}

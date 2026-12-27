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

// fsBatchHook runs at the start of every fsnotify batch pass. Tests count
// passes through it; production leaves it a no-op.
var fsBatchHook = func() {}

// watchEntry is one registered watch: its owning target and whether the path is
// a directory (true) or an individually watched file (false).
type watchEntry struct {
	owner int
	isDir bool
}

// watchFSMulti shares one fsnotify watcher across every fsnotify target.
//
// Batching: the first relevant event arms ONE timer, whose length is the
// smallest fsnotify target interval. Later events never reset it. When it
// fires the timer is cleared and a pass runs synchronously. Events that arrive
// during the pass wait in the watcher's queue and are read only after the pass
// returns, so they arm the next timer only once the last batch is done.
func watchFSMulti(targets []WatchTarget, idx []int, done <-chan struct{}, logf func(string, ...any)) error {
	w, err := newFSWatcher()
	if err != nil {
		if isHandleLimit(err) || errors.Is(err, syscall.ENOSPC) {
			return fmt.Errorf("fsnotify: start watcher (%w); %s", err, watchLimitAdvice(err))
		}
		return fmt.Errorf("fsnotify: start watcher: %w", err)
	}
	defer w.Close()

	watched := map[string]watchEntry{} // absolute path -> owning target and kind
	for _, i := range idx {
		t := targets[i]
		if err := addWatchTreeFor(w, t.Config.Root, "", t.Filter, i, watched, logf); err != nil {
			return err
		}
	}
	if len(watched) == 0 {
		return fmt.Errorf("fsnotify: no directories could be watched")
	}
	// lowHandles warns once per crossing of the handle-ceiling threshold. It is
	// checked after each registration and after each pass; it never stops the watcher.
	var lowHandles lowHandleWarner
	checkHandles := func() { lowHandles.check(logf, handleGaugesFn(len(watched))) }
	checkHandles()

	// runAll runs one pass per fsnotify target. Only a handle-limit error is
	// returned (it ends the watcher); other snapshot errors are logged and the
	// watcher keeps going. Headroom is checked before and after the pass: fsnotify's
	// kqueue backend discards the error when a new file cannot be opened, so the
	// shortage is visible only here.
	runAll := func() error {
		fsBatchHook()
		workers := maxWorkers(targets, idx)
		if err := checkFDHeadroom(workers); err != nil {
			return err
		}
		for _, i := range idx {
			t := targets[i]
			if err := runSnapshotOnce(t.Engine, t.Config, t.Filter, done, logf); err != nil {
				if isHandleLimit(err) {
					return err
				}
				logf("snapshot error (%s): %v", t.Config.Root, err)
			}
		}
		checkHandles()
		return checkFDHeadroom(workers)
	}

	interval := fsBatchInterval(targets, idx)
	var batch *time.Timer // nil while no batch is pending
	var batchC <-chan time.Time
	armBatch := func() {
		if batch != nil {
			return // a pending batch is never pushed back by later events
		}
		batch = time.NewTimer(interval)
		batchC = batch.C
	}
	errHandler := &watchErrorHandler{
		w: w, targets: targets, idx: idx, watched: watched, logf: logf,
		check: checkHandles, armBatch: armBatch,
	}
	defer func() {
		if batch != nil {
			batch.Stop()
		}
	}()

	if err := runAll(); err != nil {
		return watchLimitError(err)
	}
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
			if ev.Op&^fsnotify.Chmod == 0 {
				continue // chmod-only changes never change a snapshot
			}
			rel, err := filepath.Rel(t.Config.Root, ev.Name)
			if err != nil {
				continue
			}
			relSlash := filepath.ToSlash(rel)
			// A removed or renamed folder is forgotten with its subtree, so a
			// recreated one is registered again by the Create that follows. The
			// registered kind decides when the path is gone (Remove/Rename): map
			// membership alone would classify an individually watched file as a
			// directory. A known path's own type decides whenever it exists.
			ent, known := watched[ev.Name]
			isDir := known && ent.isDir
			if info, err := os.Lstat(ev.Name); err == nil {
				isDir = info.IsDir()
			}
			if ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				for _, p := range forgetWatched(watched, ev.Name) {
					unwatchFS(w, p, logf)
				}
			}
			if ev.Op&fsnotify.Create != 0 {
				if info, err := os.Stat(ev.Name); err == nil {
					isDir = info.IsDir()
					if isDir && (!t.Filter.Ignored(relSlash, true) || t.Filter.MayDescend(relSlash)) {
						if _, known := watched[ev.Name]; !known {
							clearStaleWatches(w, ev.Name, logf)
						}
						if err := addWatchTreeFor(w, t.Config.Root, relSlash, t.Filter, owner, watched, logf); err != nil {
							return err
						}
						checkHandles()
					}
				}
			}
			if !fsEventRelevant(t.Filter, relSlash, isDir) {
				continue
			}
			armBatch()
		case err, ok := <-w.Errors:
			if !ok {
				return fmt.Errorf("fsnotify: error channel closed")
			}
			if stop, retErr := errHandler.handle(err); stop {
				return retErr
			}
		case <-batchC:
			batch, batchC = nil, nil
			if err := runAll(); err != nil {
				return watchLimitError(err)
			}
		}
	}
}

// watchErrorHandler handles one error from the watcher's error channel. The
// watcher stops on a failed re-registration or an unexpected error; an overflow
// re-registers and batches, and an unreadable or vanished entry is batched
// without stopping.
type watchErrorHandler struct {
	w        *fsnotify.Watcher
	targets  []WatchTarget
	idx      []int
	watched  map[string]watchEntry
	logf     func(string, ...any)
	check    func()
	armBatch func()
}

// handle returns stop=true when the watcher must exit with the returned error.
func (h *watchErrorHandler) handle(err error) (stop bool, retErr error) {
	if errors.Is(err, fsnotify.ErrEventOverflow) {
		h.logf("fsnotify: event queue overflow; re-registering watches, a batch follows")
		if err := reregisterFSWatches(h.w, h.targets, h.idx, h.watched, h.logf); err != nil {
			return true, err
		}
		h.check()
		h.armBatch()
		return false, nil
	}
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
		// kqueue opens a file that a Remove event just named, and that file may
		// have been replaced by an unreadable one or vanished again. The change
		// still happened, so it is batched; the watcher keeps running.
		h.logf("fsnotify: skipping unreadable or vanished entry: %v", err)
		h.armBatch()
		return false, nil
	}
	return true, watchLimitError(err)
}

// fsBatchInterval is the length of the single batch timer: the smallest
// interval among the fsnotify targets, so no target waits longer than its own.
func fsBatchInterval(targets []WatchTarget, idx []int) time.Duration {
	d := targets[idx[0]].Config.Interval
	for _, i := range idx[1:] {
		if iv := targets[i].Config.Interval; iv < d {
			d = iv
		}
	}
	return d
}

// fsEventRelevant reports whether a change at rel (slash form, relative to the
// root) can change what a snapshot pass captures. It mirrors the scan: a path
// under a directory the scan skips is irrelevant, and so is an ignored path that
// no include re-admits. isDir is the path's kind when it is known.
func fsEventRelevant(f *Filter, rel string, isDir bool) bool {
	if rel == "." {
		return true
	}
	parts := strings.Split(rel, "/")
	for n := 1; n < len(parts); n++ {
		anc := strings.Join(parts[:n], "/")
		if f.Ignored(anc, true) && !f.MayDescend(anc) {
			return false
		}
	}
	if isDir {
		return !f.Ignored(rel, true) || f.MayDescend(rel)
	}
	return !f.Ignored(rel, false)
}

// forgetWatched drops path and everything under it from the registration map
// and returns the dropped paths, so the caller can release fsnotify's side too.
// It runs on Remove and Rename so that a recreated directory is registered again.
func forgetWatched(watched map[string]watchEntry, path string) []string {
	prefix := path + string(filepath.Separator)
	var forgotten []string
	for p := range watched {
		if p == path || strings.HasPrefix(p, prefix) {
			delete(watched, p)
			forgotten = append(forgotten, p)
		}
	}
	return forgotten
}

// unwatchFS releases fsnotify's own watch on path, and with it the internal
// file watches kqueue keeps under a directory. A path fsnotify no longer holds
// (already removed by its event reader, or never added) is not an error.
func unwatchFS(w *fsnotify.Watcher, path string, logf func(string, ...any)) {
	if err := w.Remove(path); err != nil && !errors.Is(err, fsnotify.ErrNonExistentWatch) {
		logf("fsnotify: release watch %s: %v", path, err)
	}
}

// clearStaleWatches drops fsnotify's records under a directory that was renamed
// away and recreated. kqueue keeps the watch on each file inside a renamed
// directory, under the old path, and a new file with the same name would reuse
// that stale descriptor. Add followed by Remove unregisters every internal file
// watch under path. Both calls are best effort.
func clearStaleWatches(w *fsnotify.Watcher, path string, logf func(string, ...any)) {
	if err := w.Add(path); err != nil {
		logf("fsnotify: clear stale watches: add %s: %v", path, err)
	}
	unwatchFS(w, path, logf)
}

// reregisterFSWatches registers every fsnotify target's tree again after an
// event-queue overflow. Each target's records are dropped first, in both our map
// and fsnotify, so a directory that vanished while events were lost is not kept.
func reregisterFSWatches(w *fsnotify.Watcher, targets []WatchTarget, idx []int, watched map[string]watchEntry, logf func(string, ...any)) error {
	for _, i := range idx {
		for p, ent := range watched {
			if ent.owner == i {
				delete(watched, p)
				unwatchFS(w, p, logf)
			}
		}
		t := targets[i]
		if err := addWatchTreeFor(w, t.Config.Root, "", t.Filter, i, watched, logf); err != nil {
			return err
		}
	}
	return nil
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
func addWatchTreeFor(w *fsnotify.Watcher, root, dirRel string, filter *Filter, owner int, watched map[string]watchEntry, logf func(string, ...any)) error {
	start := filepath.Join(root, filepath.FromSlash(dirRel))
	return filepath.WalkDir(start, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// A directory that vanished during the walk has nothing left to watch.
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			if isHandleLimit(walkErr) {
				// Out of handles: a directory skipped here would never be watched.
				return watchLimitError(walkErr)
			}
			if errors.Is(walkErr, fs.ErrPermission) {
				logf("fsnotify: not watching unreadable %s: %v", path, walkErr)
				return nil
			}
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
		switch err := addWatchDir(w, path, logf); {
		case err == nil:
			watched[path] = watchEntry{owner: owner, isDir: true}
			return nil
		case errors.Is(err, errWatchDirGone):
			return filepath.SkipDir // really vanished before it could be watched
		case errors.Is(err, errWatchDirPartial):
			// Not fatal: keep the directory, watch its files one by one, and let
			// the walk continue into its subdirectories (no SkipDir).
			logf("fsnotify: %v; watching its files individually and keeping it", err)
			watched[path] = watchEntry{owner: owner, isDir: true}
			return watchDirFilesIndividually(w, root, path, filter, owner, watched, logf)
		case errors.Is(err, fs.ErrPermission):
			logf("fsnotify: not watching unreadable %s: %v", path, err)
			return filepath.SkipDir
		default:
			return watchLimitError(err)
		}
	})
}

// watchAddAttempts bounds how often one directory is registered again when its
// entries keep vanishing under the registration.
const watchAddAttempts = 10

// errWatchDirGone reports that a directory did not exist when its Add failed.
var errWatchDirGone = errors.New("directory is gone")

// errWatchDirPartial reports that the directory is alive but one of its entries
// keeps failing the Add (a dangling symlink, or one that never settles). The
// directory's own registration is kept; the caller watches its files one by one.
var errWatchDirPartial = errors.New("directory entry keeps failing")

// addWatchDir registers one directory. kqueue opens every entry of a directory
// while registering it, so an entry that is created and deleted during the Add,
// or a dangling symlink, fails the whole call with ENOENT although the directory
// is alive. Such a failure is retried, and the directory is reported gone only
// if Lstat agrees. A failed attempt leaves the directory half-registered, so
// fsnotify's record is released before each retry; a bare re-Add would then
// succeed without listing the entries. When the last attempt still fails, the
// record is kept on purpose: its NOTE_WRITE flag still reports creations and
// deletions in the directory.
func addWatchDir(w *fsnotify.Watcher, path string, logf func(string, ...any)) error {
	var err error
	for attempt := 0; attempt < watchAddAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(5 * time.Millisecond)
		}
		err = w.Add(path)
		if err == nil {
			return nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			unwatchFS(w, path, logf)
			return err
		}
		if _, statErr := os.Lstat(path); errors.Is(statErr, fs.ErrNotExist) {
			unwatchFS(w, path, logf)
			return errWatchDirGone
		} else if statErr != nil {
			unwatchFS(w, path, logf)
			return fmt.Errorf("fsnotify: stat %s: %w", path, statErr)
		}
		if attempt < watchAddAttempts-1 {
			unwatchFS(w, path, logf)
		}
	}
	return fmt.Errorf("%w: %s: %w", errWatchDirPartial, path, err)
}

// watchDirFilesIndividually adds each admitted regular file of dir as its own
// watch. It runs when addWatchDir gave up on the directory: fsnotify stops
// listing at the failing entry, so the files after it would otherwise be
// unwatched. Symlinks and subdirectories are skipped here (the walk visits the
// subdirectories); a file that cannot be watched is logged and skipped.
func watchDirFilesIndividually(w *fsnotify.Watcher, root, dir string, filter *Filter, owner int, watched map[string]watchEntry, logf func(string, ...any)) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if isHandleLimit(err) {
			return watchLimitError(err)
		}
		logf("fsnotify: list %s: %v", dir, err)
		return nil
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		child := filepath.Join(dir, e.Name())
		rel, err := filepath.Rel(root, child)
		if err != nil || filter.Ignored(filepath.ToSlash(rel), false) {
			continue
		}
		if _, ok := watched[child]; ok {
			continue
		}
		if err := w.Add(child); err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				unwatchFS(w, child, logf)
				logf("fsnotify: not watching %s: %v", child, err)
				continue
			}
			return watchLimitError(err)
		}
		watched[child] = watchEntry{owner: owner, isDir: false}
	}
	return nil
}

// watchLimitError converts kernel watch-limit failures into actionable errors.
// The advice is one final line (see watchLimitAdvice).
func watchLimitError(err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		return fmt.Errorf("fsnotify: watch limit reached (%w); %s", err, watchLimitAdvice(err))
	}
	if isHandleLimit(err) {
		return fmt.Errorf("fsnotify: too many open files (%w); %s", err, watchLimitAdvice(err))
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

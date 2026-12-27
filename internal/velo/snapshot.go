package velo

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var copyBufPool = sync.Pool{New: func() any {
	b := make([]byte, 32<<10)
	return &b
}}

func getCopyBuf() *[]byte  { return copyBufPool.Get().(*[]byte) }
func putCopyBuf(b *[]byte) { copyBufPool.Put(b) }

// gcGrace protects objects written by an in-flight snapshot from being
// collected before its manifest lands.
const gcGrace = 10 * time.Minute

// ErrInterrupted reports a snapshot pass aborted by its stop channel. No
// manifest is written for an interrupted pass.
var ErrInterrupted = errors.New("snapshot interrupted")

// stopped reports whether stop is closed; a nil stop never stops.
func stopped(stop <-chan struct{}) bool {
	if stop == nil {
		return false
	}
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// SnapshotOptions carries everything one snapshot pass needs.
type SnapshotOptions struct {
	Config Config
	Filter *Filter
	Now    time.Time
	Stop   <-chan struct{}
	Logf   func(format string, args ...any)
}

// SnapshotResult reports what one pass did.
type SnapshotResult struct {
	ID       string
	Created  bool
	Added    []string
	Modified []string
	Deleted  []string
	Warnings []string
}

// Engine runs snapshot passes for one store, stalling concurrent work on the
// same path.
type Engine struct {
	Store    *Store
	pathLock keyedMutex
}

// NewEngine builds an engine for a store.
func NewEngine(s *Store) *Engine { return &Engine{Store: s} }

type keyedMutex struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	if k.m == nil {
		k.m = make(map[string]*sync.Mutex)
	}
	mu, ok := k.m[key]
	if !ok {
		mu = &sync.Mutex{}
		k.m[key] = mu
	}
	k.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (k *keyedMutex) purge(keys map[string]bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for key := range k.m {
		if !keys[key] {
			delete(k.m, key)
		}
	}
}

// Snapshot performs one scan+snapshot pass. Content-addressed objects are
// written crash-safely (temp in the object directory, encode in the same
// pass, re-stat source, read-only, rename); identical content is stored once
// and shared by every snapshot.
func (e *Engine) Snapshot(opts SnapshotOptions) (SnapshotResult, error) {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	res := SnapshotResult{}
	if err := e.Store.Ensure(); err != nil {
		return res, err
	}

	scanned, warnings, err := ScanStoppable(opts.Config.Root, opts.Filter, opts.Stop)
	if err != nil {
		return res, err
	}
	res.Warnings = append(res.Warnings, warnings...)

	prevID, err := e.Store.LastID()
	if err != nil {
		return res, err
	}
	prevEntries := map[string]Entry{}
	if prevID != "" {
		prev, err := e.Store.ReadMeta(prevID)
		if err != nil {
			return res, fmt.Errorf("read previous snapshot %s: %w", prevID, err)
		}
		for _, ent := range prev.Entries {
			prevEntries[ent.Path] = ent
		}
	}

	newID, err := NewSnapshotID(now, func(id string) (bool, error) {
		if _, err := os.Stat(e.Store.MetaPath(id)); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("stat meta %s: %w", id, err)
		}
		return false, nil
	})
	if err != nil {
		return res, err
	}

	// Hold the write lease for the whole mutation phase: object writes, the
	// manifest, and the inline prune/gc. A concurrent gc waits here briefly.
	writeLock, err := AcquireLockWait(e.Store.WriteLockPath())
	if err != nil {
		return res, err
	}
	defer writeLock.Release()

	paths := sortedPaths(scanned)
	results := make([]Entry, len(paths))
	var warnMu sync.Mutex
	addWarn := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		warnMu.Lock()
		res.Warnings = append(res.Warnings, msg)
		warnMu.Unlock()
		opts.Logf("%s", msg)
	}
	// Gate skips are counted, not logged per file: a big tree can skip
	// hundreds of thousands of files on every pass.
	skips := map[string]int{}
	addSkip := func(reason string) {
		warnMu.Lock()
		skips[reason]++
		warnMu.Unlock()
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	var cancelled atomic.Bool
	// limitMu guards limitErr, the first handle-limit error of this pass. Once
	// set, the workers stop storing files but keep draining jobs so the
	// producer and every goroutine finish.
	var limitMu sync.Mutex
	var limitErr error
	firstLimit := func() error {
		limitMu.Lock()
		defer limitMu.Unlock()
		return limitErr
	}
	workers := opts.Config.Workers
	if workers < 1 {
		workers = 1
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if stopped(opts.Stop) {
					cancelled.Store(true)
					continue
				}
				if firstLimit() != nil {
					continue
				}
				rel := paths[i]
				src := filepath.Join(opts.Config.Root, filepath.FromSlash(rel))
				prevEnt, hadPrev := prevEntries[rel]
				unlock := e.pathLock.lock(rel)
				ent, err := e.storeEntry(src, rel, scanned[rel], prevEnt, hadPrev, opts.Filter, addWarn, addSkip)
				unlock()
				if err != nil {
					if isHandleLimit(err) {
						limitMu.Lock()
						if limitErr == nil {
							limitErr = err
						}
						limitMu.Unlock()
						continue
					}
					addWarn("snapshot %s: %v", rel, err)
					continue
				}
				results[i] = ent
			}
		}()
	}
	for i := range paths {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	// A handle-limit abort wins over a stop: the pass is incomplete either way,
	// and nothing after this point (skips, Added/Modified/Deleted, WriteMeta,
	// SetLastID, prune) may run on a partial result.
	if err := firstLimit(); err != nil {
		return res, err
	}
	if cancelled.Load() {
		return res, ErrInterrupted
	}

	if len(skips) > 0 {
		reasons := make([]string, 0, len(skips))
		total := 0
		for r, n := range skips {
			reasons = append(reasons, fmt.Sprintf("%s %d", r, n))
			total += n
		}
		sort.Strings(reasons)
		addWarn("skipped %d files (%s)", total, strings.Join(reasons, ", "))
	}
	// Forget per-path state for files gone from the tree, on every pass.
	live := make(map[string]bool, len(paths))
	for _, p := range paths {
		live[p] = true
	}
	e.pathLock.purge(live)
	opts.Filter.forgetBinaries(live)

	entries := make([]Entry, 0, len(results))
	seen := make(map[string]bool, len(results))
	for _, ent := range results {
		if ent.Path == "" {
			continue
		}
		entries = append(entries, ent)
		seen[ent.Path] = true
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })

	for _, ent := range entries {
		prevEnt, had := prevEntries[ent.Path]
		if !had {
			res.Added = append(res.Added, ent.Path)
			continue
		}
		if ent.Hash != "" && prevEnt.Hash != "" && ent.Hash != prevEnt.Hash {
			res.Modified = append(res.Modified, ent.Path)
		}
	}
	for rel := range prevEntries {
		if !seen[rel] {
			res.Deleted = append(res.Deleted, rel)
		}
	}
	sort.Strings(res.Added)
	sort.Strings(res.Modified)
	sort.Strings(res.Deleted)

	if len(res.Added) == 0 && len(res.Modified) == 0 && len(res.Deleted) == 0 && prevID != "" {
		res.ID = prevID
		res.Created = false
		return res, nil
	}

	meta := Meta{
		ID:        newID,
		Format:    FormatCAS,
		CreatedAt: now.UTC(),
		Root:      opts.Config.Root,
		Added:     res.Added,
		Modified:  res.Modified,
		Deleted:   res.Deleted,
		Entries:   entries,
	}
	if err := e.Store.WriteMeta(meta); err != nil {
		return res, err
	}
	if err := e.Store.SetLastID(newID); err != nil {
		return res, err
	}
	if err := e.pruneLocked(opts.Config.Retention, newID); err != nil {
		return res, err
	}
	res.ID = newID
	res.Created = true
	return res, nil
}

// storeEntry returns the manifest entry for one scanned file, sharing an
// existing object when the content is already stored.
func (e *Engine) storeEntry(src, rel string, fp Fingerprint, prev Entry, hadPrev bool, filter *Filter, addWarn func(string, ...any), addSkip func(reason string)) (Entry, error) {
	codec := e.Store.codecOrPlain()
	unchanged := hadPrev && prev.Hash != "" && !prev.Skipped &&
		prev.Size == fp.Size && prev.MtimeUnixNano == fp.MtimeUnixNano && prev.Mode == fp.Mode

	if unchanged && filter.cfg.VerifyModified {
		oid, _, err := codec.IdentityFile(src)
		if err != nil && isHandleLimit(err) {
			// Not "modified": the read never happened. Carrying the old entry
			// forward on this would hide the limit, so the pass aborts.
			return Entry{}, fmt.Errorf("verify %s: %w", rel, err)
		} else if err != nil {
			addWarn("verify %s: %v", rel, err)
		} else if oid != prev.Hash {
			unchanged = false
		}
	}
	if unchanged {
		ent := prev
		ent.Path = rel
		return ent, nil
	}

	skipped, reason, err := filter.GateSkipPath(rel, src, fp)
	if err != nil {
		return Entry{}, fmt.Errorf("gate check %s: %w", rel, err)
	}
	if skipped {
		addSkip(reason)
		if hadPrev && prev.Hash != "" {
			ent := prev
			ent.Path = rel
			ent.Skipped = true // previous version carried forward
			return ent, nil
		}
		return Entry{}, nil
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		oid, size, err := e.writeObject(src, rel)
		if err == nil {
			return Entry{
				Path:          rel,
				Hash:          oid,
				Size:          size,
				Mode:          fp.Mode,
				MtimeUnixNano: fp.MtimeUnixNano,
			}, nil
		}
		lastErr = err
		if !errors.Is(err, errSourceChanged) {
			break
		}
	}
	if isHandleLimit(lastErr) {
		// Never carry forward or omit a file because the process ran out of
		// handles: the snapshot would record a deletion it did not see.
		return Entry{}, fmt.Errorf("snapshot %s: %w", rel, lastErr)
	}

	if hadPrev && prev.Hash != "" {
		addWarn("could not snapshot %s (%v); carried previous version forward", rel, lastErr)
		ent := prev
		ent.Path = rel
		ent.Skipped = true
		return ent, nil
	}
	addWarn("could not snapshot %s: %v; file omitted from this snapshot", rel, lastErr)
	return Entry{}, nil
}

// writeObject stores one file as a content-addressed object, returning its
// identity and plaintext size. If the object already exists, nothing is
// written. The source is re-stat'ed before publishing; a file that changes
// mid-copy yields errSourceChanged and the caller retries.
func (e *Engine) writeObject(src, rel string) (string, int64, error) {
	codec := e.Store.codecOrPlain()
	before, err := os.Stat(src)
	if err != nil {
		return "", 0, fmt.Errorf("stat source %s: %w", rel, err)
	}
	f, err := os.Open(src)
	if err != nil {
		return "", 0, fmt.Errorf("open source %s: %w", rel, err)
	}
	oid, size, err := codec.IdentityReader(f)
	f.Close()
	if err != nil {
		return "", 0, fmt.Errorf("hash source %s: %w", rel, err)
	}
	after, err := os.Stat(src)
	if err != nil {
		return "", 0, fmt.Errorf("re-stat source %s: %w", rel, err)
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return "", 0, errSourceChanged
	}
	if codec.Encrypted() && size != after.Size() {
		return "", 0, errSourceChanged
	}

	obj := e.Store.ObjectPath(oid)
	if _, err := os.Stat(obj); err == nil {
		return oid, size, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", 0, fmt.Errorf("stat object %s: %w", oid, err)
	}
	if err := os.MkdirAll(filepath.Dir(obj), 0o700); err != nil {
		return "", 0, fmt.Errorf("create object dir: %w", err)
	}

	in, err := os.Open(src)
	if err != nil {
		return "", 0, fmt.Errorf("open source %s: %w", rel, err)
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(obj), ".tmp-*")
	if err != nil {
		return "", 0, fmt.Errorf("create temp object for %s: %w", rel, err)
	}
	tmpName := tmp.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			os.Remove(tmpName)
		}
	}()
	if _, err := codec.EncodeTo(tmp, in, oid); err != nil {
		tmp.Close()
		return "", 0, fmt.Errorf("encode object %s: %w", rel, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", 0, fmt.Errorf("sync object %s: %w", rel, err)
	}
	if err := tmp.Close(); err != nil {
		return "", 0, fmt.Errorf("close object %s: %w", rel, err)
	}
	final, err := os.Stat(src)
	if err != nil {
		return "", 0, fmt.Errorf("final stat source %s: %w", rel, err)
	}
	if final.Size() != after.Size() || !final.ModTime().Equal(after.ModTime()) {
		return "", 0, errSourceChanged
	}
	if err := os.Chmod(tmpName, 0o400); err != nil {
		return "", 0, fmt.Errorf("chmod object %s: %w", rel, err)
	}
	if err := os.Rename(tmpName, obj); err != nil {
		// Another writer may have published the same object; identical bytes.
		if _, statErr := os.Stat(obj); statErr == nil {
			return oid, size, nil
		}
		return "", 0, fmt.Errorf("publish object %s: %w", rel, err)
	}
	removeTmp = false
	return oid, size, nil
}

var errSourceChanged = errors.New("source changed during copy")

// Prune deletes manifests older than retention (never the latest), removes
// tags pointing at deleted snapshots, then collects unreferenced objects.
// retention == 0 keeps everything. It waits for any in-flight snapshot pass.
func (e *Engine) Prune(retention time.Duration, keepID string) error {
	lock, err := AcquireLockWait(e.Store.WriteLockPath())
	if err != nil {
		return err
	}
	defer lock.Release()
	return e.pruneLocked(retention, keepID)
}

func (e *Engine) pruneLocked(retention time.Duration, keepID string) error {
	if retention == 0 {
		return nil
	}
	ids, err := e.Store.ListIDs()
	if err != nil {
		return err
	}
	if keepID == "" && len(ids) > 0 {
		keepID = ids[0]
	}
	cutoff := time.Now().Add(-retention)
	removedAny := false
	for _, id := range ids {
		if id == keepID {
			continue
		}
		// The id carries the creation time, so pruning never opens manifests.
		created, err := SnapshotTime(id)
		if err != nil {
			return fmt.Errorf("prune: %w", err)
		}
		if created.After(cutoff) {
			continue
		}
		if err := os.Remove(e.Store.MetaPath(id)); err != nil && !errIsNotExist(err) {
			return fmt.Errorf("remove meta %s: %w", id, err)
		}
		removedAny = true
	}
	if !removedAny {
		return nil
	}
	if err := e.cleanDanglingTags(); err != nil {
		return err
	}
	_, err = e.gcLocked(gcGrace)
	return err
}

func (e *Engine) cleanDanglingTags() error {
	tags, err := e.Store.ReadTags()
	if err != nil {
		return err
	}
	live := map[string]bool{}
	ids, err := e.Store.ListIDs()
	if err != nil {
		return err
	}
	for _, id := range ids {
		live[id] = true
	}
	changed := false
	for name, tag := range tags {
		if !live[tag.Snapshot] {
			delete(tags, name)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return e.Store.WriteTags(tags)
}

// GC removes objects no manifest references, older than grace. It waits for
// an in-flight snapshot pass, so it is safe to run while a watch is active.
func (e *Engine) GC(grace time.Duration) (int, error) {
	lock, err := AcquireLockWait(e.Store.WriteLockPath())
	if err != nil {
		return 0, err
	}
	defer lock.Release()
	return e.gcLocked(grace)
}

func (e *Engine) gcLocked(grace time.Duration) (int, error) {
	refs, err := e.referencedHashes()
	if err != nil {
		return 0, err
	}
	removed := 0
	entries, err := os.ReadDir(e.Store.ObjectsDir())
	if err != nil {
		return 0, fmt.Errorf("read objects dir: %w", err)
	}
	cutoff := time.Now().Add(-grace)
	for _, e2 := range entries {
		sub := filepath.Join(e.Store.ObjectsDir(), e2.Name())
		if !e2.IsDir() {
			continue
		}
		objs, err := os.ReadDir(sub)
		if err != nil {
			return removed, fmt.Errorf("read object dir %s: %w", sub, err)
		}
		for _, o := range objs {
			oid := o.Name()
			if stringsHasPrefix(o.Name(), ".tmp-") || refs[oid] {
				continue
			}
			info, err := o.Info()
			if err != nil {
				return removed, fmt.Errorf("stat object %s: %w", oid, err)
			}
			if info.ModTime().After(cutoff) {
				continue
			}
			if err := os.Remove(filepath.Join(sub, oid)); err != nil {
				return removed, fmt.Errorf("remove object %s: %w", oid, err)
			}
			removed++
		}
		if left, err := os.ReadDir(sub); err == nil && len(left) == 0 {
			os.Remove(sub)
		}
	}
	return removed, nil
}

func (e *Engine) referencedHashes() (map[string]bool, error) {
	refs := map[string]bool{}
	ids, err := e.Store.ListIDs()
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		meta, err := e.Store.ReadMeta(id)
		if err != nil {
			return nil, err
		}
		for _, ent := range meta.Entries {
			if ent.Hash != "" {
				refs[ent.Hash] = true
			}
		}
	}
	return refs, nil
}

// Verify re-hashes stored content of a snapshot (latest when id is empty).
func (e *Engine) Verify(id string) ([]string, error) {
	if id == "" {
		var err error
		id, err = e.Store.LastID()
		if err != nil {
			return nil, err
		}
		if id == "" {
			return nil, fmt.Errorf("no snapshots to verify")
		}
	}
	meta, err := e.Store.ReadMeta(id)
	if err != nil {
		return nil, err
	}
	var bad []string
	for _, ent := range meta.Entries {
		if ent.Hash == "" {
			continue
		}
		if err := e.Store.VerifyEntry(id, ent); err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", ent.Path, err))
		}
	}
	return bad, nil
}

// Migrate converts a legacy mirror store into the content-addressed layout.
// Snapshot files are hardlinked into objects where the link function allows
// it; the hardlink-count limit (EMLINK) falls back to a logged copy.
func (e *Engine) Migrate(logf func(string, ...any)) ([]string, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	fi, exists, err := ReadFormat(e.Store.Dir)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("no store at %s", e.Store.Dir)
	}
	if fi.Format == FormatCAS {
		return nil, fmt.Errorf("store %s is already format %d", e.Store.Dir, fi.Format)
	}
	if fi.Encrypted {
		return nil, fmt.Errorf("legacy store is encrypted; migration is not supported")
	}
	var warnings []string
	ids, err := e.Store.ListIDs()
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		meta, err := e.Store.ReadMeta(id)
		if err != nil {
			return warnings, err
		}
		for _, ent := range meta.Entries {
			if ent.Hash == "" {
				continue
			}
			obj := e.Store.ObjectPath(ent.Hash)
			if _, err := os.Stat(obj); err == nil {
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return warnings, fmt.Errorf("stat object %s: %w", ent.Hash, err)
			}
			if err := os.MkdirAll(filepath.Dir(obj), 0o700); err != nil {
				return warnings, fmt.Errorf("create object dir: %w", err)
			}
			src := e.Store.FileIn(id, ent.Path)
			tmp := obj + ".migrate-tmp"
			os.Remove(tmp)
			if err := e.Store.link(src, tmp); err != nil {
				if isLinkLimit(err) {
					warnings = append(warnings, fmt.Sprintf("link limit on %s; copied fresh", ent.Path))
					logf("link limit on %s; copied fresh", ent.Path)
				}
				if copyErr := copyFileStream(src, tmp); copyErr != nil {
					return warnings, fmt.Errorf("migrate %s: %w", ent.Path, copyErr)
				}
			}
			if err := os.Chmod(tmp, 0o400); err != nil {
				os.Remove(tmp)
				return warnings, fmt.Errorf("chmod migrated object: %w", err)
			}
			if err := os.Rename(tmp, obj); err != nil {
				os.Remove(tmp)
				return warnings, fmt.Errorf("publish migrated object %s: %w", ent.Hash, err)
			}
		}
		meta.Format = FormatCAS
		if err := e.Store.WriteMeta(meta); err != nil {
			return warnings, err
		}
	}
	if err := os.RemoveAll(e.Store.SnapshotsDir()); err != nil {
		return warnings, fmt.Errorf("remove legacy snapshots dir: %w", err)
	}
	e.Store.format = FormatCAS
	if err := e.Store.writeFormat(); err != nil {
		return warnings, err
	}
	return warnings, nil
}

// copyFileStream copies any file to dst as an owner-only read-only object.
func copyFileStream(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-stream-*")
	if err != nil {
		return fmt.Errorf("create temp copy %s: %w", dst, err)
	}
	tmpName := tmp.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			os.Remove(tmpName)
		}
	}()
	bufp := getCopyBuf()
	defer putCopyBuf(bufp)
	if _, err := io.CopyBuffer(tmp, in, *bufp); err != nil {
		tmp.Close()
		return fmt.Errorf("copy %s -> %s: %w", src, dst, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp copy %s: %w", tmpName, err)
	}
	if err := os.Chmod(tmpName, 0o400); err != nil {
		return fmt.Errorf("chmod temp copy %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return fmt.Errorf("rename temp copy into %s: %w", dst, err)
	}
	removeTmp = false
	return nil
}

// checksumBytes is used by tests and verification helpers.
func checksumBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func stringsHasPrefix(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	return s[:len(prefix)] == prefix
}

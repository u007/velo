package veto

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

var copyBufPool = sync.Pool{New: func() any {
	b := make([]byte, 32<<10)
	return &b
}}

func getCopyBuf() *[]byte  { return copyBufPool.Get().(*[]byte) }
func putCopyBuf(b *[]byte) { copyBufPool.Put(b) }

// SnapshotOptions carries everything one snapshot pass needs.
type SnapshotOptions struct {
	Config Config
	Filter *Filter
	Now    time.Time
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

// Engine runs snapshot passes for one store and stalls concurrent copies of
// the same path.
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

// Snapshot performs one scan+snapshot pass. It returns Created=false when the
// tree is unchanged. Changed/new files are copied from the live source
// crash-safely (temp file in the target dir, hash in the same pass, re-stat,
// read-only, rename); unchanged files are hardlinked from the previous
// snapshot; the live source is never hardlinked into the store.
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

	scanned, warnings, err := Scan(opts.Config.Root, opts.Filter)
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
		if _, err := os.Stat(e.Store.SnapshotPath(id)); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("stat snapshot %s: %w", id, err)
		}
		return false, nil
	})
	if err != nil {
		return res, err
	}

	tmpDir := filepath.Join(e.Store.SnapshotsDir(), ".tmp-"+newID+"-"+fmt.Sprint(os.Getpid()))
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return res, fmt.Errorf("create snapshot temp dir: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			os.RemoveAll(tmpDir)
		}
	}()

	paths := sortedPaths(scanned)
	for _, rel := range paths {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(tmpDir, filepath.FromSlash(rel))), 0o755); err != nil {
			return res, fmt.Errorf("create snapshot subdir for %s: %w", rel, err)
		}
	}

	results := make([]Entry, len(paths))
	var warnMu sync.Mutex
	linkLimitFiles := 0
	addWarn := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		warnMu.Lock()
		res.Warnings = append(res.Warnings, msg)
		warnMu.Unlock()
		opts.Logf("veto: %s", msg)
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	workers := opts.Config.Workers
	if workers < 1 {
		workers = 1
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				rel := paths[i]
				src := filepath.Join(opts.Config.Root, filepath.FromSlash(rel))
				dst := filepath.Join(tmpDir, filepath.FromSlash(rel))
				prevEnt, hadPrev := prevEntries[rel]
				prevPath := ""
				if hadPrev {
					prevPath = e.Store.FileIn(prevID, rel)
				}
				unlock := e.pathLock.lock(rel)
				ent, linkLimit, err := e.snapshotFile(src, dst, prevPath, rel, scanned[rel], prevEnt, hadPrev, opts.Filter, addWarn)
				if err != nil {
					addWarn("snapshot %s: %v", rel, err)
				}
				unlock()
				if linkLimit {
					warnMu.Lock()
					linkLimitFiles++
					warnMu.Unlock()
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

	if linkLimitFiles > 0 {
		addWarn("hardlink limit reached for %d file(s); copied them as fresh bases", linkLimitFiles)
	}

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

	if err := os.Rename(tmpDir, e.Store.SnapshotPath(newID)); err != nil {
		return res, fmt.Errorf("publish snapshot %s: %w", newID, err)
	}
	cleanup = false

	meta := Meta{
		ID:        newID,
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
	if err := e.Prune(opts.Config.Retention, newID); err != nil {
		return res, err
	}
	live := make(map[string]bool, len(paths))
	for _, p := range paths {
		live[p] = true
	}
	e.pathLock.purge(live)
	res.ID = newID
	res.Created = true
	return res, nil
}

// snapshotFile stores one file in the new snapshot dir and returns its entry.
// The bool result reports that the hardlink-count limit forced a fresh copy.
func (e *Engine) snapshotFile(src, dst, prevPath, rel string, fp Fingerprint, prev Entry, hadPrev bool, filter *Filter, addWarn func(string, ...any)) (Entry, bool, error) {
	unchanged := hadPrev && prev.Hash != "" && !prev.Skipped && prevPath != "" &&
		prev.Size == fp.Size && prev.MtimeUnixNano == fp.MtimeUnixNano && prev.Mode == fp.Mode

	if unchanged {
		if err := os.Link(prevPath, dst); err == nil {
			ent := prev
			ent.Path = rel
			return ent, false, nil
		} else if isLinkLimit(err) {
			if copyErr := copyFileStream(prevPath, dst, prev.Mode); copyErr != nil {
				addWarn("copy fresh base for %s after link limit: %v", rel, copyErr)
				return Entry{}, true, nil
			}
			ent := prev
			ent.Path = rel
			return ent, true, nil
		} else {
			addWarn("link unchanged %s from previous snapshot: %v; copying from source", rel, err)
		}
	}

	// Apply the size and binary gates to new/changed files only: unchanged
	// files carry forward without a content read, keeping scans I/O-light.
	skipped, reason, gateErr := filter.GateSkipPath(rel, src, fp.Size)
	if gateErr != nil {
		return Entry{}, false, fmt.Errorf("gate check %s: %w", rel, gateErr)
	}
	if skipped {
		if hadPrev && prev.Hash != "" && prevPath != "" {
			if err := os.Link(prevPath, dst); err == nil {
				ent := prev
				ent.Path = rel
				ent.Skipped = true
				addWarn("%s skipped (%s); previous version carried forward", rel, reason)
				return ent, false, nil
			} else if isLinkLimit(err) {
				if copyErr := copyFileStream(prevPath, dst, prev.Mode); copyErr == nil {
					ent := prev
					ent.Path = rel
					ent.Skipped = true
					addWarn("%s skipped (%s); previous version carried forward", rel, reason)
					return ent, true, nil
				}
			}
		}
		addWarn("%s skipped (%s)", rel, reason)
		return Entry{}, false, nil
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		ent, err := copyFromSource(src, dst, rel, fp.Mode)
		if err == nil {
			if hadPrev && prev.Hash == ent.Hash && prev.Hash != "" && !prev.Skipped && prevPath != "" {
				// Identical bytes: prefer a link to the previous snapshot.
				if rmErr := os.Remove(dst); rmErr == nil {
					if linkErr := os.Link(prevPath, dst); linkErr == nil {
						ent2 := prev
						ent2.Path = rel
						return ent2, false, nil
					}
				}
				// If the link could not be made, restore the copy.
				if _, statErr := os.Stat(dst); statErr != nil {
					if copyErr := copyFileStreamFromSource(src, dst, fp.Mode); copyErr != nil {
						addWarn("restore copy for %s: %v", rel, copyErr)
					}
				}
			}
			return ent, false, nil
		}
		lastErr = err
		if !errors.Is(err, errSourceChanged) {
			break
		}
	}

	if hadPrev && prev.Hash != "" && prevPath != "" {
		addWarn("could not snapshot %s (%v); carried previous version forward", rel, lastErr)
		if err := os.Link(prevPath, dst); err == nil {
			ent := prev
			ent.Path = rel
			ent.Skipped = true
			return ent, false, nil
		} else if isLinkLimit(err) {
			if copyErr := copyFileStream(prevPath, dst, prev.Mode); copyErr == nil {
				ent := prev
				ent.Path = rel
				ent.Skipped = true
				return ent, true, nil
			}
		}
	}
	addWarn("could not snapshot %s: %v; file omitted from this snapshot", rel, lastErr)
	return Entry{}, false, nil
}

var errSourceChanged = errors.New("source changed during copy")

// copyFromSource copies src into dst via a temp file in dst's directory,
// hashing in the same pass, verifying the source did not change, then making
// the file read-only and renaming it into place.
func copyFromSource(src, dst, rel string, mode uint32) (Entry, error) {
	before, err := os.Stat(src)
	if err != nil {
		return Entry{}, fmt.Errorf("stat source %s: %w", rel, err)
	}
	in, err := os.Open(src)
	if err != nil {
		return Entry{}, fmt.Errorf("open source %s: %w", rel, err)
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-copy-*")
	if err != nil {
		return Entry{}, fmt.Errorf("create temp copy for %s: %w", rel, err)
	}
	tmpName := tmp.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			os.Remove(tmpName)
		}
	}()

	h := sha256.New()
	bufp := getCopyBuf()
	defer putCopyBuf(bufp)
	if _, err := io.CopyBuffer(io.MultiWriter(tmp, h), in, *bufp); err != nil {
		tmp.Close()
		return Entry{}, fmt.Errorf("copy %s: %w", rel, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return Entry{}, fmt.Errorf("sync copy %s: %w", rel, err)
	}
	if err := tmp.Close(); err != nil {
		return Entry{}, fmt.Errorf("close copy %s: %w", rel, err)
	}
	after, err := os.Stat(src)
	if err != nil {
		return Entry{}, fmt.Errorf("re-stat source %s: %w", rel, err)
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return Entry{}, errSourceChanged
	}
	perm := os.FileMode(mode).Perm() &^ 0o222
	if perm == 0 {
		perm = 0o444
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return Entry{}, fmt.Errorf("chmod copy %s: %w", rel, err)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return Entry{}, fmt.Errorf("publish copy %s: %w", rel, err)
	}
	removeTmp = false
	return Entry{
		Path:          rel,
		Hash:          hex.EncodeToString(h.Sum(nil)),
		Size:          after.Size(),
		Mode:          mode,
		MtimeUnixNano: after.ModTime().UnixNano(),
	}, nil
}

// copyFileStream copies any file to dst read-only (used for fresh bases).
func copyFileStream(src, dst string, mode uint32) error {
	return copyFileStreamFromSource(src, dst, mode)
}

func copyFileStreamFromSource(src, dst string, mode uint32) error {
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
	perm := os.FileMode(mode).Perm() &^ 0o222
	if perm == 0 {
		perm = 0o444
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return fmt.Errorf("chmod temp copy %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return fmt.Errorf("rename temp copy into %s: %w", dst, err)
	}
	removeTmp = false
	return nil
}

// Prune deletes snapshots older than retention, never the current/latest one.
// retention == 0 keeps everything.
func (e *Engine) Prune(retention time.Duration, keepID string) error {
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
	for _, id := range ids {
		if id == keepID {
			continue
		}
		meta, err := e.Store.ReadMeta(id)
		if err != nil {
			return fmt.Errorf("read meta %s while pruning: %w", id, err)
		}
		if meta.CreatedAt.After(cutoff) {
			continue
		}
		if err := os.RemoveAll(e.Store.SnapshotPath(id)); err != nil {
			return fmt.Errorf("remove snapshot %s: %w", id, err)
		}
		if err := os.Remove(e.Store.MetaPath(id)); err != nil && !errIsNotExist(err) {
			return fmt.Errorf("remove meta %s: %w", id, err)
		}
	}
	return nil
}

// Verify re-hashes every stored file of a snapshot (latest when id is empty)
// and returns a list of corruptions.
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
		sum, _, err := HashFile(e.Store.FileIn(id, ent.Path))
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", ent.Path, err))
			continue
		}
		if sum != ent.Hash {
			bad = append(bad, fmt.Sprintf("%s: hash mismatch", ent.Path))
		}
	}
	return bad, nil
}

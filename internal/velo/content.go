package velo

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ContentPath returns the on-disk file holding one entry's bytes: the object
// for format 2, or the per-snapshot mirror file for format 1.
func (s *Store) ContentPath(id string, ent Entry) string {
	if s.format == FormatLegacy || ent.Hash == "" {
		return s.FileIn(id, ent.Path)
	}
	return s.ObjectPath(ent.Hash)
}

// DecodeEntryRange writes plaintext bytes [start,end) of one entry.
func (s *Store) DecodeEntryRange(id string, ent Entry, start, end int64, w io.Writer) error {
	if err := ValidateRelPath(ent.Path); err != nil {
		return fmt.Errorf("snapshot %s entry %q: %w", id, ent.Path, err)
	}
	p := s.ContentPath(id, ent)
	f, err := os.Open(p)
	if err != nil {
		return fmt.Errorf("open content %s: %w", p, err)
	}
	defer f.Close()
	if start < 0 {
		start = 0
	}
	if end < 0 || end > ent.Size {
		end = ent.Size
	}
	if start > end {
		return fmt.Errorf("invalid range %d:%d for %s (size %d)", start, end, ent.Path, ent.Size)
	}
	if s.format == FormatLegacy || ent.Hash == "" {
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return fmt.Errorf("seek %s: %w", p, err)
		}
		n, err := io.CopyN(w, f, end-start)
		if err != nil && !errIsEOF(err) {
			return fmt.Errorf("read %s: %w", p, err)
		}
		if n != end-start {
			return fmt.Errorf("short read on %s: got %d of %d bytes", p, n, end-start)
		}
		return nil
	}
	_, err = s.codecOrPlain().DecryptRange(w, f, ent.Hash, ent.Size, start, end)
	return err
}

// ReadEntryBytes loads one entry's plaintext into memory (bounded callers).
func (s *Store) ReadEntryBytes(id string, ent Entry) ([]byte, error) {
	var buf bytes.Buffer
	if err := s.DecodeEntryRange(id, ent, 0, ent.Size, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// EntryMatchesFile reports whether a live file has the same content identity
// as a stored entry. Used by interactive restore to skip identical files.
func (s *Store) EntryMatchesFile(ent Entry, path string) (bool, error) {
	id, _, err := s.codecOrPlain().IdentityFile(path)
	if err != nil {
		return false, err
	}
	return id == ent.Hash, nil
}

// VerifyEntry recomputes one entry's identity and compares it to the manifest.
func (s *Store) VerifyEntry(id string, ent Entry) error {
	p := s.ContentPath(id, ent)
	if s.format == FormatLegacy || ent.Hash == "" {
		sum, _, err := HashFile(p)
		if err != nil {
			return err
		}
		if sum != ent.Hash {
			return fmt.Errorf("hash mismatch")
		}
		return nil
	}
	got, err := s.codecOrPlain().IdentityOfObject(p, ent.Hash, ent.Size)
	if err != nil {
		return err
	}
	if got != ent.Hash {
		return fmt.Errorf("hash mismatch")
	}
	return nil
}

// RestoreEntry copies one entry to destDir as a real file. Without overwrite
// it refuses to replace a differing file; identical files are skipped.
func (s *Store) RestoreEntry(id string, ent Entry, destDir string, overwrite bool) (result string, err error) {
	if err := ValidateRelPath(ent.Path); err != nil {
		return "", fmt.Errorf("snapshot %s entry %q: %w", id, ent.Path, err)
	}
	dst := filepath.Join(destDir, filepath.FromSlash(ent.Path))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", fmt.Errorf("create restore dir for %s: %w", ent.Path, err)
	}
	if info, statErr := os.Stat(dst); statErr == nil {
		if info.IsDir() {
			return "", fmt.Errorf("restore target %s is a directory", dst)
		}
		existing, _, err := s.codecOrPlain().IdentityFile(dst)
		if err != nil {
			return "", err
		}
		if existing == ent.Hash {
			return "identical", nil
		}
		if !overwrite {
			return "", fmt.Errorf("refusing to overwrite %s: contents differ (use --overwrite)", dst)
		}
	} else if !errIsNotExist(statErr) {
		return "", fmt.Errorf("stat restore target %s: %w", dst, statErr)
	}

	srcPath := s.ContentPath(id, ent)
	src, err := os.Open(srcPath)
	if err != nil {
		return "", fmt.Errorf("open content %s: %w", srcPath, err)
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-restore-*")
	if err != nil {
		return "", fmt.Errorf("create temp restore for %s: %w", ent.Path, err)
	}
	tmpName := tmp.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			os.Remove(tmpName)
		}
	}()
	if s.format == FormatLegacy || ent.Hash == "" {
		if _, err := io.Copy(tmp, src); err != nil {
			tmp.Close()
			return "", fmt.Errorf("copy restore %s: %w", ent.Path, err)
		}
	} else if _, err := s.codecOrPlain().DecodeTo(tmp, src, ent.Hash, ent.Size); err != nil {
		tmp.Close()
		return "", fmt.Errorf("decode restore %s: %w", ent.Path, err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close restore %s: %w", ent.Path, err)
	}
	if err := os.Chmod(tmpName, os.FileMode(ent.Mode).Perm()); err != nil {
		return "", fmt.Errorf("chmod restored %s: %w", ent.Path, err)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return "", fmt.Errorf("publish restored %s: %w", ent.Path, err)
	}
	removeTmp = false
	return "written", nil
}

// HashMatches finds stored entries whose identity starts with ref.
type HashMatch struct {
	Snapshot string
	Entry    Entry
}

// FindEntriesByHash returns every (snapshot, entry) matching a full or prefix
// identity, newest snapshot first, optionally narrowed by file name/path.
func (s *Store) FindEntriesByHash(ref, fileFilter string) ([]HashMatch, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if len(ref) < 4 {
		return nil, fmt.Errorf("hash prefix %q is too short (need at least 4 characters)", ref)
	}
	ids, err := s.ListIDs()
	if err != nil {
		return nil, err
	}
	var out []HashMatch
	for _, id := range ids {
		m, err := s.ReadMeta(id)
		if err != nil {
			return nil, err
		}
		for _, ent := range m.Entries {
			if ent.Hash == "" || !strings.HasPrefix(ent.Hash, ref) {
				continue
			}
			if fileFilter != "" && !fileMatches(fileFilter, ent.Path) {
				continue
			}
			out = append(out, HashMatch{Snapshot: id, Entry: ent})
		}
	}
	return out, nil
}

func fileMatches(filter, rel string) bool {
	filter = strings.Trim(filter, "/")
	if filter == "" {
		return true
	}
	if strings.Contains(filter, "/") {
		return strings.Trim(rel, "/") == filter
	}
	return filepath.Base(rel) == filter
}

// DetectRenames matches deleted and added paths that carry the same identity,
// only when that identity is unique on both sides. Empty and skipped files are
// ignored. Returns old path -> new path.
func DetectRenames(oldEntries, newEntries map[string]Entry, deleted, added []string) map[string]string {
	countOld := map[string]int{}
	countNew := map[string]int{}
	for _, p := range deleted {
		if ent, ok := oldEntries[p]; ok && ent.Hash != "" && ent.Size > 0 && !ent.Skipped {
			countOld[ent.Hash]++
		}
	}
	for _, p := range added {
		if ent, ok := newEntries[p]; ok && ent.Hash != "" && ent.Size > 0 && !ent.Skipped {
			countNew[ent.Hash]++
		}
	}
	hashToOld := map[string]string{}
	for _, p := range deleted {
		if ent, ok := oldEntries[p]; ok && countOld[ent.Hash] == 1 && countNew[ent.Hash] == 1 {
			hashToOld[ent.Hash] = p
		}
	}
	out := map[string]string{}
	for _, p := range added {
		if ent, ok := newEntries[p]; ok {
			if oldPath, ok := hashToOld[ent.Hash]; ok {
				out[oldPath] = p
			}
		}
	}
	return out
}

// RenamesFor computes display-time renames for one snapshot against its
// immediate predecessor.
func (s *Store) RenamesFor(id string) (map[string]string, error) {
	ids, err := s.ListIDs()
	if err != nil {
		return nil, err
	}
	idx := -1
	for i, v := range ids {
		if v == id {
			idx = i
			break
		}
	}
	if idx < 0 || idx+1 >= len(ids) {
		return map[string]string{}, nil
	}
	cur, err := s.ReadMeta(id)
	if err != nil {
		return nil, err
	}
	prev, err := s.ReadMeta(ids[idx+1])
	if err != nil {
		return nil, err
	}
	oldEntries := map[string]Entry{}
	newEntries := map[string]Entry{}
	for _, e := range prev.Entries {
		oldEntries[e.Path] = e
	}
	for _, e := range cur.Entries {
		newEntries[e.Path] = e
	}
	return DetectRenames(oldEntries, newEntries, cur.Deleted, cur.Added), nil
}

// TagsFor returns the tag names pointing at id, sorted.
func (s *Store) TagsFor(id string) ([]string, error) {
	tags, err := s.ReadTags()
	if err != nil {
		return nil, err
	}
	var names []string
	for name, tag := range tags {
		if tag.Snapshot == id {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// SnapshotAge is a helper used by --since filtering.
func SnapshotAge(m Meta, now time.Time) time.Duration {
	return now.Sub(m.CreatedAt)
}

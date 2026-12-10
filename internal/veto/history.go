package veto

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// SnapshotInfo is one row of history.
type SnapshotInfo struct {
	Meta Meta
}

// List returns snapshot infos newest first, paginated.
func (s *Store) List(skip, limit int) ([]SnapshotInfo, error) {
	ids, err := s.ListIDs()
	if err != nil {
		return nil, err
	}
	if skip < 0 {
		skip = 0
	}
	if skip >= len(ids) {
		return nil, nil
	}
	ids = ids[skip:]
	if limit > 0 && limit < len(ids) {
		ids = ids[:limit]
	}
	out := make([]SnapshotInfo, 0, len(ids))
	for _, id := range ids {
		m, err := s.ReadMeta(id)
		if err != nil {
			return nil, err
		}
		out = append(out, SnapshotInfo{Meta: m})
	}
	return out, nil
}

// ResolveSnapshotID resolves a full id or a unique prefix to a full snapshot id.
func (s *Store) ResolveSnapshotID(ref string) (string, error) {
	if ref == "" {
		return s.LastID()
	}
	ids, err := s.ListIDs()
	if err != nil {
		return "", err
	}
	for _, id := range ids {
		if id == ref {
			return id, nil
		}
	}
	var matches []string
	for _, id := range ids {
		if strings.HasPrefix(id, ref) {
			matches = append(matches, id)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("no snapshot matches %q", ref)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("snapshot reference %q is ambiguous: %s", ref, strings.Join(matches, ", "))
	}
}

// Changes touching a path filter: a directory matches everything under it.
func pathMatches(filter, rel string) bool {
	filter = strings.Trim(filter, "/")
	if filter == "" {
		return true
	}
	rel = strings.Trim(rel, "/")
	return rel == filter || strings.HasPrefix(rel, filter+"/")
}

// LogEntry is one changed file inside one snapshot.
type LogEntry struct {
	Status string // A, M, D
	Path   string
}

// Log returns snapshots newest first with their change entries, filtered by
// an optional path and paginated.
func (s *Store) Log(pathFilter string, skip, limit int) ([]SnapshotInfo, error) {
	infos, err := s.List(0, 0)
	if err != nil {
		return nil, err
	}
	var kept []SnapshotInfo
	for _, info := range infos {
		m := info.Meta
		if pathFilter == "" {
			kept = append(kept, info)
			continue
		}
		touches := false
		for _, p := range append(append(append([]string{}, m.Added...), m.Modified...), m.Deleted...) {
			if pathMatches(pathFilter, p) {
				touches = true
				break
			}
		}
		if touches {
			kept = append(kept, info)
		}
	}
	if skip < 0 {
		skip = 0
	}
	if skip >= len(kept) {
		return nil, nil
	}
	kept = kept[skip:]
	if limit > 0 && limit < len(kept) {
		kept = kept[:limit]
	}
	return kept, nil
}

// ChangeEntries returns the A/M/D entries of one snapshot, sorted by path.
func ChangeEntries(m Meta) []LogEntry {
	out := make([]LogEntry, 0, len(m.Added)+len(m.Modified)+len(m.Deleted))
	for _, p := range m.Added {
		out = append(out, LogEntry{Status: "A", Path: p})
	}
	for _, p := range m.Modified {
		out = append(out, LogEntry{Status: "M", Path: p})
	}
	for _, p := range m.Deleted {
		out = append(out, LogEntry{Status: "D", Path: p})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path == out[j].Path {
			return out[i].Status < out[j].Status
		}
		return out[i].Path < out[j].Path
	})
	return out
}

// shortID returns the timestamp part of a snapshot id (strip the .000Z tail).
func shortID(id string) string {
	id = strings.TrimSuffix(id, "Z")
	id = strings.ReplaceAll(id, "-", "")
	return id
}

// FormatLogBlock renders one snapshot in git-log-like block form.
func FormatLogBlock(m Meta, w *bufio.Writer) error {
	msg := fmt.Sprintf("snapshot %s", m.ID)
	if _, err := fmt.Fprintln(w, msg); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Date:   %s\n", m.CreatedAt.Format(time.RFC3339)); err != nil {
		return err
	}
	entries := ChangeEntries(m)
	if len(entries) == 0 {
		if _, err := fmt.Fprintln(w, "\n    (no file changes)"); err != nil {
			return err
		}
	}
	if len(entries) > 0 {
		if _, err := fmt.Fprintln(w, ""); err != nil {
			return err
		}
		for _, e := range entries {
			if _, err := fmt.Fprintf(w, "    %s  %s\n", e.Status, e.Path); err != nil {
				return err
			}
		}
	}
	_, err := fmt.Fprintln(w)
	return err
}

// FormatLogOneline renders one line per snapshot.
func FormatLogOneline(m Meta) string {
	return fmt.Sprintf("%s %s +%d ~%d -%d",
		shortID(m.ID), m.CreatedAt.Format("2006-01-02 15:04:05"),
		len(m.Added), len(m.Modified), len(m.Deleted))
}

// FormatNameStatus renders one line per changed file (git status --short).
func FormatNameStatus(entries []LogEntry, w *bufio.Writer) error {
	for _, e := range entries {
		if _, err := fmt.Fprintf(w, "%s  %s\n", e.Status, e.Path); err != nil {
			return err
		}
	}
	return nil
}

// ReadEntryChunk writes bytes [start,end) of one snapshot entry to w, using
// Seek so bytes before start are never read into memory.
func (s *Store) ReadEntryChunk(id string, ent Entry, start, end int64, w io.Writer) error {
	if err := ValidateRelPath(ent.Path); err != nil {
		return fmt.Errorf("snapshot %s entry %q: %w", id, ent.Path, err)
	}
	p := s.FileIn(id, ent.Path)
	f, err := os.Open(p)
	if err != nil {
		return fmt.Errorf("open snapshot file %s: %w", p, err)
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

// FindEntriesByHash returns every (snapshot, entry) whose content hash matches
// ref (full or prefix >= 4 chars), newest snapshot first, optionally narrowed
// to a path.
func (s *Store) FindEntriesByHash(ref, fileFilter string) ([]HashMatch, error) {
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
			if ent.Hash == "" || !strings.HasPrefix(ent.Hash, strings.ToLower(ref)) {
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
	return path.Base(rel) == filter
}

// HashMatch is one content-hash hit in one snapshot.
type HashMatch struct {
	Snapshot string
	Entry    Entry
}

// ParseRange parses "START:END", "START:", ":END" or "N" (single byte offset
// to EOF) into a [start,end) pair. end == -1 means "to EOF".
func ParseRange(spec string, size int64) (int64, int64, error) {
	if spec == "" {
		return 0, size, nil
	}
	if !strings.Contains(spec, ":") {
		v, err := parseI64(spec)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid range %q: %w", spec, err)
		}
		if v < 0 || v > size {
			return 0, 0, fmt.Errorf("invalid range %q: start out of bounds (size %d)", spec, size)
		}
		return v, size, nil
	}
	parts := strings.SplitN(spec, ":", 2)
	var start, end int64
	var err error
	if parts[0] == "" {
		start = 0
	} else if start, err = parseI64(parts[0]); err != nil {
		return 0, 0, fmt.Errorf("invalid range %q: %w", spec, err)
	}
	end = size
	if parts[1] != "" {
		if end, err = parseI64(parts[1]); err != nil {
			return 0, 0, fmt.Errorf("invalid range %q: %w", spec, err)
		}
	}
	if start < 0 || end < 0 || start > end || end > size {
		return 0, 0, fmt.Errorf("invalid range %q for size %d", spec, size)
	}
	return start, end, nil
}

func parseI64(s string) (int64, error) {
	var v int64
	_, err := fmt.Sscanf(strings.TrimSpace(s), "%d", &v)
	if err != nil {
		return 0, fmt.Errorf("not a number: %q", s)
	}
	return v, err
}

// RestoreEntry copies one snapshot entry to destDir (as a real copy, never a
// link) and reports whether it wrote, skipped an identical file, or refused.
func (s *Store) RestoreEntry(id string, ent Entry, destDir string, overwrite bool) (result string, err error) {
	if err := ValidateRelPath(ent.Path); err != nil {
		return "", fmt.Errorf("snapshot %s entry %q: %w", id, ent.Path, err)
	}
	src := s.FileIn(id, ent.Path)
	dst := filepath.Join(destDir, filepath.FromSlash(ent.Path))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", fmt.Errorf("create restore dir for %s: %w", ent.Path, err)
	}
	if info, err := os.Stat(dst); err == nil {
		if info.IsDir() {
			return "", fmt.Errorf("restore target %s is a directory", dst)
		}
		existingHash, _, err := HashFile(dst)
		if err != nil {
			return "", err
		}
		if existingHash == ent.Hash {
			return "identical", nil
		}
		if !overwrite {
			return "", fmt.Errorf("refusing to overwrite %s: contents differ (use --overwrite)", dst)
		}
	} else if !errIsNotExist(err) {
		return "", fmt.Errorf("stat restore target %s: %w", dst, err)
	}
	if err := copyFileStreamFromSource(src, dst, ent.Mode); err != nil {
		return "", err
	}
	if err := os.Chmod(dst, os.FileMode(ent.Mode).Perm()); err != nil {
		return "", fmt.Errorf("chmod restored %s: %w", dst, err)
	}
	return "written", nil
}

package velo

import (
	"bufio"
	"fmt"
	"sort"
	"strings"
	"time"
)

// SnapshotInfo is one row of history.
type SnapshotInfo struct {
	Meta Meta
	Tags []string
}

// List returns snapshot infos newest first, paginated, with their tags.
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
	tags, err := s.ReadTags()
	if err != nil {
		return nil, err
	}
	out := make([]SnapshotInfo, 0, len(ids))
	for _, id := range ids {
		m, err := s.ReadMeta(id)
		if err != nil {
			return nil, err
		}
		out = append(out, SnapshotInfo{Meta: m, Tags: tagsForID(tags, id)})
	}
	return out, nil
}

func tagsForID(tags map[string]Tag, id string) []string {
	var names []string
	for name, tag := range tags {
		if tag.Snapshot == id {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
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

// pathMatches reports whether a path filter covers rel; a directory matches
// everything under it.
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
	Status string // A, M, D, R
	Path   string
}

// Log returns snapshots newest first, filtered by an optional path and an
// optional since duration, then paginated.
func (s *Store) Log(pathFilter string, since time.Duration, skip, limit int) ([]SnapshotInfo, error) {
	infos, err := s.List(0, 0)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var kept []SnapshotInfo
	for _, info := range infos {
		m := info.Meta
		if since > 0 && now.Sub(m.CreatedAt) > since {
			continue
		}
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
	sortEntries(out)
	return out
}

// ChangeEntriesRenamed folds display-time renames (old path -> new path) into
// the A/M/D list, producing R entries.
func ChangeEntriesRenamed(m Meta, renames map[string]string) []LogEntry {
	if len(renames) == 0 {
		return ChangeEntries(m)
	}
	toNew := map[string]string{}
	for oldPath, newPath := range renames {
		toNew[oldPath] = newPath
	}
	var out []LogEntry
	for _, p := range m.Added {
		renamedFrom := ""
		for oldPath, newPath := range toNew {
			if newPath == p {
				renamedFrom = oldPath
				break
			}
		}
		if renamedFrom != "" {
			out = append(out, LogEntry{Status: "R", Path: renamedFrom + " -> " + p})
			continue
		}
		out = append(out, LogEntry{Status: "A", Path: p})
	}
	for _, p := range m.Modified {
		out = append(out, LogEntry{Status: "M", Path: p})
	}
	for _, p := range m.Deleted {
		if _, ok := toNew[p]; ok {
			continue
		}
		out = append(out, LogEntry{Status: "D", Path: p})
	}
	sortEntries(out)
	return out
}

func sortEntries(e []LogEntry) {
	sort.Slice(e, func(i, j int) bool {
		if e[i].Path == e[j].Path {
			return e[i].Status < e[j].Status
		}
		return e[i].Path < e[j].Path
	})
}

// shortID keeps the timestamp id readable without the trailing Z.
func shortID(id string) string {
	return strings.TrimSuffix(id, "Z")
}

// FormatLogBlock renders one snapshot in git-log-like block form.
func FormatLogBlock(m Meta, tags []string, renames map[string]string, w *bufio.Writer) error {
	if _, err := fmt.Fprintf(w, "snapshot %s\n", m.ID); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Date:   %s\n", FormatSnapshotTime(m.CreatedAt)); err != nil {
		return err
	}
	if len(tags) > 0 {
		if _, err := fmt.Fprintf(w, "Tags:   %s\n", strings.Join(tags, ", ")); err != nil {
			return err
		}
	}
	entries := ChangeEntriesRenamed(m, renames)
	if len(entries) == 0 {
		if _, err := fmt.Fprintln(w, "\n    (no file changes)"); err != nil {
			return err
		}
	} else {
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

// FormatLogOneline renders one line per snapshot, with tags when present.
func FormatLogOneline(m Meta, tags []string) string {
	prefix := ""
	if len(tags) > 0 {
		prefix = "(" + strings.Join(tags, ", ") + ") "
	}
	return fmt.Sprintf("%s%s %s +%d ~%d -%d",
		prefix, shortID(m.ID), FormatSnapshotTime(m.CreatedAt),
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

// ParseRange parses "START:END", "START:", ":END" or "N" (N to EOF) into a
// [start,end) pair. END is exclusive.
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
	return v, nil
}

// FormatSnapshotTime renders a snapshot creation time in one consistent,
// human-readable local form.
func FormatSnapshotTime(t time.Time) string {
	return t.Local().Format("2006-01-02 15:04:05 -0700")
}

// SnapshotLabel renders a snapshot id together with its creation time. The
// time is cosmetic, so an id that does not parse is shown bare.
func SnapshotLabel(id string) string {
	t, err := SnapshotTime(id)
	if err != nil {
		return id
	}
	return id + " (" + FormatSnapshotTime(t) + ")"
}

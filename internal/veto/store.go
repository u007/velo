package veto

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SnapshotIDLayout is the on-disk snapshot id format (UTC, lexically sortable).
const SnapshotIDLayout = "20060102T150405.000Z"

// Entry is one file recorded in a snapshot manifest.
type Entry struct {
	Path          string `json:"path"`
	Hash          string `json:"hash,omitempty"`
	Size          int64  `json:"size"`
	Mode          uint32 `json:"mode"`
	MtimeUnixNano int64  `json:"mtimeUnixNano"`
	Skipped       bool   `json:"skipped,omitempty"`
}

// Meta is a snapshot manifest.
type Meta struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"createdAt"`
	Root      string    `json:"root"`
	Added     []string  `json:"added"`
	Modified  []string  `json:"modified"`
	Deleted   []string  `json:"deleted"`
	Entries   []Entry   `json:"entries"`
}

// Store is the backup destination for one watched root.
type Store struct {
	Root string
	Dir  string
}

// NewStore builds a Store for root backed by dest.
func NewStore(root, dest string) *Store {
	return &Store{Root: root, Dir: dest}
}

func (s *Store) SnapshotsDir() string { return filepath.Join(s.Dir, "snapshots") }
func (s *Store) MetaDir() string      { return filepath.Join(s.Dir, "meta") }
func (s *Store) SnapshotPath(id string) string {
	return filepath.Join(s.SnapshotsDir(), id)
}
func (s *Store) MetaPath(id string) string { return filepath.Join(s.MetaDir(), id+".json") }
func (s *Store) LastPath() string          { return filepath.Join(s.Dir, "LAST") }
func (s *Store) LockPath() string          { return filepath.Join(s.Dir, ".lock") }
func (s *Store) FileIn(id, rel string) string {
	return filepath.Join(s.SnapshotPath(id), filepath.FromSlash(rel))
}

// Ensure creates the store layout, verifies hardlink support, and cleans any
// stale temp directories left by a crash. It is idempotent.
func (s *Store) Ensure() error {
	for _, dir := range []string{s.Dir, s.SnapshotsDir(), s.MetaDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create store dir %s: %w", dir, err)
		}
	}
	if err := CheckHardlinkSupport(s.Dir); err != nil {
		return err
	}
	return s.cleanTempDirs()
}

func (s *Store) cleanTempDirs() error {
	entries, err := os.ReadDir(s.SnapshotsDir())
	if err != nil {
		return fmt.Errorf("read snapshots dir: %w", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			p := filepath.Join(s.SnapshotsDir(), e.Name())
			if err := os.RemoveAll(p); err != nil {
				return fmt.Errorf("remove stale temp dir %s: %w", p, err)
			}
		}
	}
	return nil
}

// CheckHardlinkSupport writes a probe file in dir and hardlinks it; the probe
// files are removed afterwards. A filesystem without hardlink support fails
// loudly instead of silently degrading to copies.
func CheckHardlinkSupport(dir string) error {
	f, err := os.CreateTemp(dir, ".hardlink-probe-*")
	if err != nil {
		return fmt.Errorf("hardlink probe: create file in %s: %w", dir, err)
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		os.Remove(name)
		return fmt.Errorf("hardlink probe: close %s: %w", name, err)
	}
	link := name + ".link"
	defer os.Remove(name)
	if err := os.Link(name, link); err != nil {
		return fmt.Errorf("dest %s does not support hardlinks (%v); choose a dest on NTFS, APFS, ext4 or another hardlink-capable filesystem", dir, err)
	}
	if err := os.Remove(link); err != nil {
		return fmt.Errorf("hardlink probe: remove %s: %w", link, err)
	}
	return nil
}

// LastID returns the latest snapshot id, or "" when the store is empty.
func (s *Store) LastID() (string, error) {
	data, err := os.ReadFile(s.LastPath())
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read LAST: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

// SetLastID atomically records the latest snapshot id.
func (s *Store) SetLastID(id string) error {
	return writeFileAtomic(s.LastPath(), []byte(id+"\n"), 0o644)
}

// ListIDs returns snapshot ids newest first.
func (s *Store) ListIDs() ([]string, error) {
	entries, err := os.ReadDir(s.SnapshotsDir())
	if err != nil {
		return nil, fmt.Errorf("read snapshots dir: %w", err)
	}
	var ids []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		ids = append(ids, e.Name())
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	return ids, nil
}

// ReadMeta loads one snapshot manifest.
func (s *Store) ReadMeta(id string) (Meta, error) {
	var m Meta
	data, err := os.ReadFile(s.MetaPath(id))
	if err != nil {
		return m, fmt.Errorf("read meta %s: %w", id, err)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("parse meta %s: %w", id, err)
	}
	return m, nil
}

// WriteMeta atomically writes one snapshot manifest.
func (s *Store) WriteMeta(m Meta) error {
	if err := os.MkdirAll(s.MetaDir(), 0o755); err != nil {
		return fmt.Errorf("create meta dir: %w", err)
	}
	sort.Slice(m.Entries, func(i, j int) bool { return m.Entries[i].Path < m.Entries[j].Path })
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encode meta %s: %w", m.ID, err)
	}
	return writeFileAtomic(s.MetaPath(m.ID), append(data, '\n'), 0o644)
}

// NewSnapshotID returns a unique UTC timestamp id, suffixing -1, -2... when
// two snapshots land in the same millisecond.
func NewSnapshotID(now time.Time, exists func(string) (bool, error)) (string, error) {
	base := now.UTC().Format(SnapshotIDLayout)
	id := base
	for i := 1; i < 1000; i++ {
		taken, err := exists(id)
		if err != nil {
			return "", err
		}
		if !taken {
			return id, nil
		}
		id = base + "-" + strconv.Itoa(i)
	}
	return "", fmt.Errorf("could not allocate snapshot id near %s", base)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp for %s: %w", path, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp for %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp for %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp for %s: %w", path, err)
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return fmt.Errorf("chmod temp for %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename temp into %s: %w", path, err)
	}
	return nil
}

// ValidateRelPath rejects absolute paths and any ".." segment so a hand-edited
// manifest or a user argument cannot escape the root.
func ValidateRelPath(rel string) error {
	if rel == "" {
		return fmt.Errorf("empty path")
	}
	if filepath.IsAbs(rel) {
		return fmt.Errorf("path %q must be relative", rel)
	}
	clean := filepath.ToSlash(filepath.Clean(rel))
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("path %q escapes the root", rel)
	}
	return nil
}

func errIsNotExist(err error) bool { return errors.Is(err, os.ErrNotExist) }

func errIsEOF(err error) bool { return errors.Is(err, io.EOF) }

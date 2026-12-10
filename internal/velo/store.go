package velo

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SnapshotIDLayout is the on-disk snapshot id format (UTC, lexically sortable).
const SnapshotIDLayout = "20060102T150405.000Z"

// Store formats: 1 = per-snapshot mirror tree (read-only legacy), 2 =
// content-addressed objects plus manifests.
const (
	FormatLegacy = 1
	FormatCAS    = 2
)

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
	Format    int       `json:"format"`
	CreatedAt time.Time `json:"createdAt"`
	Root      string    `json:"root"`
	Added     []string  `json:"added"`
	Modified  []string  `json:"modified"`
	Deleted   []string  `json:"deleted"`
	Entries   []Entry   `json:"entries"`
}

// FormatInfo is the store-level format descriptor.
type FormatInfo struct {
	Format    int  `json:"format"`
	Encrypted bool `json:"encrypted"`
}

// Tag is a human label pointing at one snapshot.
type Tag struct {
	Snapshot  string    `json:"snapshot"`
	Message   string    `json:"message,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

type tagFile struct {
	Tags map[string]Tag `json:"tags"`
}

// Store is the backup destination for one watched root.
type Store struct {
	Root string
	Dir  string

	format    int
	codec     *Codec
	link      func(src, dst string) error
	probeOnce sync.Once
	probeErr  error
	tagsMu    sync.Mutex
}

// NewStore builds a Store for root backed by dest. The link function is
// injectable so tests can force the hardlink-limit path.
func NewStore(root, dest string) *Store {
	return &Store{Root: root, Dir: dest, link: os.Link}
}

// SetCodec installs the plain or encrypted codec before the store is used.
func (s *Store) SetCodec(c *Codec) {
	if c == nil {
		c = PlainCodec()
	}
	s.codec = c
}

func (s *Store) codecOrPlain() *Codec {
	if s.codec != nil {
		return s.codec
	}
	return PlainCodec()
}

func (s *Store) SnapshotsDir() string { return filepath.Join(s.Dir, "snapshots") }
func (s *Store) MetaDir() string      { return filepath.Join(s.Dir, "meta") }
func (s *Store) ObjectsDir() string   { return filepath.Join(s.Dir, "objects") }
func (s *Store) FormatPath() string   { return filepath.Join(s.Dir, "FORMAT") }
func (s *Store) TagsPath() string     { return filepath.Join(s.Dir, "tags.json") }
func (s *Store) LastPath() string     { return filepath.Join(s.Dir, "LAST") }
func (s *Store) LockPath() string     { return filepath.Join(s.Dir, ".lock") }

// WriteLockPath guards store mutations. Snapshot passes hold it while writing
// objects and the manifest; gc and prune take it so they never overlap a pass.
func (s *Store) WriteLockPath() string { return filepath.Join(s.Dir, ".write.lock") }

func (s *Store) SnapshotPath(id string) string { return filepath.Join(s.SnapshotsDir(), id) }
func (s *Store) MetaPath(id string) string     { return filepath.Join(s.MetaDir(), id+".json") }
func (s *Store) FileIn(id, rel string) string {
	return filepath.Join(s.SnapshotPath(id), filepath.FromSlash(rel))
}
func (s *Store) ObjectPath(oid string) string {
	if len(oid) < 2 {
		return filepath.Join(s.ObjectsDir(), oid)
	}
	return filepath.Join(s.ObjectsDir(), oid[:2], oid)
}

// Format reports the store format discovered by Ensure (1 or 2).
func (s *Store) Format() int { return s.format }

// Encrypted reports whether the store's objects are encrypted.
func (s *Store) Encrypted() bool { return s.codecOrPlain().Encrypted() }

// ReadFormat inspects a destination directory without creating anything.
func ReadFormat(dir string) (FormatInfo, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "FORMAT"))
	if err == nil {
		var fi FormatInfo
		if err := json.Unmarshal(data, &fi); err != nil {
			return fi, true, fmt.Errorf("parse %s: %w", filepath.Join(dir, "FORMAT"), err)
		}
		return fi, true, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return FormatInfo{}, false, fmt.Errorf("read FORMAT: %w", err)
	}
	if st, err := os.Stat(filepath.Join(dir, "snapshots")); err == nil && st.IsDir() {
		return FormatInfo{Format: FormatLegacy}, true, nil
	}
	return FormatInfo{}, false, nil
}

// Ensure prepares the store. Existing format-1 stores must be migrated first.
func (s *Store) Ensure() error {
	for _, dir := range []string{s.Dir, s.MetaDir(), s.ObjectsDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create store dir %s: %w", dir, err)
		}
	}
	fi, exists, err := ReadFormat(s.Dir)
	if err != nil {
		return err
	}
	switch {
	case !exists:
		s.format = FormatCAS
		if err := s.writeFormat(); err != nil {
			return err
		}
	case fi.Format == FormatLegacy:
		s.format = FormatLegacy
		return fmt.Errorf("store %s uses the legacy mirror layout; run 'velo migrate' to convert it to the content-addressed format", s.Dir)
	case fi.Format == FormatCAS:
		s.format = FormatCAS
		if fi.Encrypted != s.Encrypted() {
			return fmt.Errorf("store %s is %s but this run is %s; pass the matching key/config",
				s.Dir, encWord(fi.Encrypted), encWord(s.Encrypted()))
		}
	default:
		return fmt.Errorf("store %s has unknown format %d", s.Dir, fi.Format)
	}
	s.probeOnce.Do(func() { s.probeErr = CheckHardlinkSupport(s.Dir) })
	if s.probeErr != nil {
		return s.probeErr
	}
	return s.cleanTempFiles()
}

// Restrict removes group and other access from every file and directory in
// the store. `velo init` runs it once, so stores made before owner-only
// permissions are tightened without touching each snapshot pass.
func (s *Store) Restrict() error {
	return filepath.WalkDir(s.Dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("restrict store: walk %s: %w", path, err)
		}
		info, err := d.Info()
		if err != nil {
			return fmt.Errorf("restrict store: stat %s: %w", path, err)
		}
		perm := info.Mode().Perm()
		want := perm &^ 0o077
		if d.IsDir() {
			want = 0o700
		}
		if perm == want {
			return nil
		}
		if err := os.Chmod(path, want); err != nil {
			return fmt.Errorf("restrict store: chmod %s: %w", path, err)
		}
		return nil
	})
}

// Open attaches to an existing store without creating or probing anything.
func (s *Store) Open() error {
	fi, exists, err := ReadFormat(s.Dir)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("no store at %s; run 'velo init' first", s.Dir)
	}
	s.format = fi.Format
	if fi.Encrypted != s.Encrypted() {
		return fmt.Errorf("store %s is %s but this run is %s; pass the matching key/config",
			s.Dir, encWord(fi.Encrypted), encWord(s.Encrypted()))
	}
	return nil
}

func encWord(b bool) string {
	if b {
		return "encrypted"
	}
	return "unencrypted"
}

func (s *Store) writeFormat() error {
	fi := FormatInfo{Format: FormatCAS, Encrypted: s.Encrypted()}
	data, err := json.Marshal(fi)
	if err != nil {
		return fmt.Errorf("encode FORMAT: %w", err)
	}
	return writeFileAtomic(s.FormatPath(), append(data, '\n'), 0o600)
}

func (s *Store) cleanTempFiles() error {
	entries, err := os.ReadDir(s.ObjectsDir())
	if err != nil {
		return fmt.Errorf("read objects dir: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			if strings.HasPrefix(e.Name(), ".tmp-") {
				if err := os.Remove(filepath.Join(s.ObjectsDir(), e.Name())); err != nil {
					return fmt.Errorf("remove stale temp %s: %w", e.Name(), err)
				}
			}
			continue
		}
		sub := filepath.Join(s.ObjectsDir(), e.Name())
		subEntries, err := os.ReadDir(sub)
		if err != nil {
			return fmt.Errorf("read objects dir %s: %w", sub, err)
		}
		for _, se := range subEntries {
			if strings.HasPrefix(se.Name(), ".tmp-") {
				if err := os.Remove(filepath.Join(sub, se.Name())); err != nil {
					return fmt.Errorf("remove stale temp %s: %w", se.Name(), err)
				}
			}
		}
	}
	return nil
}

// CheckHardlinkSupport writes a probe file in dir and hardlinks it.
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
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read LAST: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

// SetLastID atomically records the latest snapshot id.
func (s *Store) SetLastID(id string) error {
	return writeFileAtomic(s.LastPath(), []byte(id+"\n"), 0o600)
}

// ListIDs returns snapshot ids newest first, from the meta directory (both
// formats keep manifests there).
func (s *Store) ListIDs() ([]string, error) {
	entries, err := os.ReadDir(s.MetaDir())
	if err != nil {
		return nil, fmt.Errorf("read meta dir: %w", err)
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		ids = append(ids, strings.TrimSuffix(e.Name(), ".json"))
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
	// Manifests are gzip-compressed; plain JSON is from stores written before.
	if bytes.HasPrefix(data, gzipMagic) {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return m, fmt.Errorf("open compressed meta %s: %w", id, err)
		}
		if data, err = io.ReadAll(zr); err != nil {
			return m, fmt.Errorf("decompress meta %s: %w", id, err)
		}
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("parse meta %s: %w", id, err)
	}
	if m.Format == 0 {
		m.Format = FormatLegacy
	}
	return m, nil
}

// WriteMeta atomically writes one snapshot manifest.
func (s *Store) WriteMeta(m Meta) error {
	if err := os.MkdirAll(s.MetaDir(), 0o700); err != nil {
		return fmt.Errorf("create meta dir: %w", err)
	}
	if m.Format == 0 {
		m.Format = FormatCAS
	}
	sort.Slice(m.Entries, func(i, j int) bool { return m.Entries[i].Path < m.Entries[j].Path })
	// Compressed: a manifest lists every path, ~10x smaller as gzip.
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(m); err != nil {
		return fmt.Errorf("encode meta %s: %w", m.ID, err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("compress meta %s: %w", m.ID, err)
	}
	return writeFileAtomic(s.MetaPath(m.ID), buf.Bytes(), 0o600)
}

var gzipMagic = []byte{0x1f, 0x8b}

// ReadTags loads the tag table (empty when absent).
func (s *Store) ReadTags() (map[string]Tag, error) {
	s.tagsMu.Lock()
	defer s.tagsMu.Unlock()
	return s.readTagsLocked()
}

func (s *Store) readTagsLocked() (map[string]Tag, error) {
	data, err := os.ReadFile(s.TagsPath())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Tag{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read tags: %w", err)
	}
	var tf tagFile
	if err := json.Unmarshal(data, &tf); err != nil {
		return nil, fmt.Errorf("parse tags: %w", err)
	}
	if tf.Tags == nil {
		tf.Tags = map[string]Tag{}
	}
	return tf.Tags, nil
}

// WriteTags atomically replaces the tag table.
func (s *Store) WriteTags(tags map[string]Tag) error {
	s.tagsMu.Lock()
	defer s.tagsMu.Unlock()
	return s.writeTagsLocked(tags)
}

func (s *Store) writeTagsLocked(tags map[string]Tag) error {
	if tags == nil {
		tags = map[string]Tag{}
	}
	data, err := json.MarshalIndent(tagFile{Tags: tags}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode tags: %w", err)
	}
	return writeFileAtomic(s.TagsPath(), append(data, '\n'), 0o600)
}

// SetTag writes one tag pointing at snapshot id.
func (s *Store) SetTag(name, snapID, message string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("tag name must not be empty")
	}
	s.tagsMu.Lock()
	defer s.tagsMu.Unlock()
	tags, err := s.readTagsLocked()
	if err != nil {
		return err
	}
	tags[name] = Tag{Snapshot: snapID, Message: message, CreatedAt: time.Now().UTC()}
	return s.writeTagsLocked(tags)
}

// DeleteTag removes one tag.
func (s *Store) DeleteTag(name string) error {
	s.tagsMu.Lock()
	defer s.tagsMu.Unlock()
	tags, err := s.readTagsLocked()
	if err != nil {
		return err
	}
	if _, ok := tags[name]; !ok {
		return fmt.Errorf("no such tag %q", name)
	}
	delete(tags, name)
	return s.writeTagsLocked(tags)
}

// NewSnapshotID returns a unique UTC timestamp id, suffixing -1, -2... when
// two snapshots land in the same millisecond.
// SnapshotTime returns the creation time encoded in a snapshot id, ignoring
// the "-N" suffix added when two snapshots share a millisecond.
func SnapshotTime(id string) (time.Time, error) {
	base, _, _ := strings.Cut(id, "-")
	t, err := time.Parse(SnapshotIDLayout, base)
	if err != nil {
		return time.Time{}, fmt.Errorf("snapshot id %q has no valid time: %w", id, err)
	}
	return t, nil
}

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

// ValidateRelPath rejects absolute paths and any ".." segment.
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
func errIsEOF(err error) bool      { return errors.Is(err, io.EOF) }

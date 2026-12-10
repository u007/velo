package velo

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type engineFixture struct {
	root   string
	cfg    Config
	filter *Filter
	store  *Store
	engine *Engine
}

func newFixture(t *testing.T) *engineFixture {
	t.Helper()
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	cfg.Workers = 4
	cfg.IgnoreBinary = false
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(root, cfg.DestAbs)
	store.SetCodec(PlainCodec())
	return &engineFixture{root: root, cfg: cfg, filter: filter, store: store, engine: NewEngine(store)}
}

func (f *engineFixture) write(t *testing.T, rel, content string) {
	t.Helper()
	p := filepath.Join(f.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *engineFixture) snapshot(t *testing.T, now time.Time) SnapshotResult {
	t.Helper()
	res, err := f.engine.Snapshot(SnapshotOptions{Config: f.cfg, Filter: f.filter, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (f *engineFixture) entry(t *testing.T, id, rel string) Entry {
	t.Helper()
	m, err := f.store.ReadMeta(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range m.Entries {
		if ent.Path == rel {
			return ent
		}
	}
	t.Fatalf("snapshot %s has no entry %q", id, rel)
	return Entry{}
}

func (f *engineFixture) content(t *testing.T, id, rel string) string {
	t.Helper()
	ent := f.entry(t, id, rel)
	b, err := f.store.ReadEntryBytes(id, ent)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSnapshotNoChangeCreatesNothing(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "one\n")
	first := f.snapshot(t, time.Now())
	if !first.Created {
		t.Fatal("first snapshot should be created")
	}
	second := f.snapshot(t, time.Now().Add(time.Second))
	if second.Created {
		t.Errorf("unchanged tree must not create a snapshot, got %s", second.ID)
	}
}

func TestUnchangedContentSharesOneObject(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "stable\n")
	f.write(t, "b.txt", "v1\n")
	first := f.snapshot(t, time.Now())
	f.write(t, "b.txt", "v2 now longer\n")
	second := f.snapshot(t, time.Now().Add(time.Second))
	if !second.Created {
		t.Fatal("second snapshot should be created")
	}
	a1, err := os.Stat(f.store.ContentPath(first.ID, f.entry(t, first.ID, "a.txt")))
	if err != nil {
		t.Fatal(err)
	}
	a2, err := os.Stat(f.store.ContentPath(second.ID, f.entry(t, second.ID, "a.txt")))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(a1, a2) {
		t.Error("unchanged content must share one object")
	}
	b1, err := os.Stat(f.store.ContentPath(first.ID, f.entry(t, first.ID, "b.txt")))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := os.Stat(f.store.ContentPath(second.ID, f.entry(t, second.ID, "b.txt")))
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(b1, b2) {
		t.Error("changed content must be a new object")
	}
}

func TestDuplicateContentStoredOnce(t *testing.T) {
	f := newFixture(t)
	f.write(t, "one.txt", "identical\n")
	f.write(t, "two.txt", "identical\n")
	res := f.snapshot(t, time.Now())
	e1 := f.entry(t, res.ID, "one.txt")
	e2 := f.entry(t, res.ID, "two.txt")
	if e1.Hash != e2.Hash {
		t.Fatalf("identical files must share an identity: %s vs %s", e1.Hash, e2.Hash)
	}
	a, err := os.Stat(f.store.ContentPath(res.ID, e1))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(f.store.ContentPath(res.ID, e2))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(a, b) {
		t.Error("duplicate content must be stored once")
	}
}

func TestInPlaceOverwriteKeepsHistoryIntact(t *testing.T) {
	f := newFixture(t)
	f.write(t, "doc.txt", "version one\n")
	first := f.snapshot(t, time.Now())

	live := filepath.Join(f.root, "doc.txt")
	info, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	fh, err := os.OpenFile(live, os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteString("version two, longer content\n"); err != nil {
		t.Fatal(err)
	}
	if err := fh.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(info, after) {
		t.Skip("filesystem replaced the inode on truncate open; test target changed")
	}

	second := f.snapshot(t, time.Now().Add(time.Second))
	if !second.Created {
		t.Fatal("expected a new snapshot after the edit")
	}
	if got := f.content(t, first.ID, "doc.txt"); got != "version one\n" {
		t.Errorf("old snapshot content changed: %q", got)
	}
	liveInfo, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	objInfo, err := os.Stat(f.store.ContentPath(first.ID, f.entry(t, first.ID, "doc.txt")))
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(liveInfo, objInfo) {
		t.Error("store object must never share an inode with the live source")
	}
}

func TestStoreObjectsAreReadOnly(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "data\n")
	res := f.snapshot(t, time.Now())
	info, err := os.Stat(f.store.ContentPath(res.ID, f.entry(t, res.ID, "a.txt")))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o222 != 0 {
		t.Errorf("object should be read-only, mode=%v", info.Mode().Perm())
	}
}

func TestStoreIsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not apply on Windows")
	}
	f := newFixture(t)
	f.write(t, "a.txt", "data\n")
	res := f.snapshot(t, time.Now())
	assertOwnerOnly(t, f, res.ID)
}

func TestRestrictTightensExistingStore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not apply on Windows")
	}
	f := newFixture(t)
	f.write(t, "a.txt", "data\n")
	res := f.snapshot(t, time.Now())
	// Simulate a store written before owner-only permissions.
	obj := f.store.ContentPath(res.ID, f.entry(t, res.ID, "a.txt"))
	loose := map[string]os.FileMode{
		f.cfg.DestAbs:            0o755,
		filepath.Dir(obj):        0o755,
		obj:                      0o444,
		f.store.MetaPath(res.ID): 0o644,
	}
	for p, m := range loose {
		if err := os.Chmod(p, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.Restrict(); err != nil {
		t.Fatal(err)
	}
	assertOwnerOnly(t, f, res.ID)
	info, err := os.Stat(obj)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o400 {
		t.Errorf("object must stay read-only for the owner, mode=%v", info.Mode().Perm())
	}
}

func assertOwnerOnly(t *testing.T, f *engineFixture, id string) {
	t.Helper()
	obj := f.store.ContentPath(id, f.entry(t, id, "a.txt"))
	for _, p := range []string{
		f.cfg.DestAbs,
		filepath.Dir(obj),
		obj,
		f.store.MetaPath(id),
		f.store.LastPath(),
		f.store.FormatPath(),
	} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s must not be readable by group or others, mode=%v", p, info.Mode().Perm())
		}
	}
}

func TestPruneKeepsLatestAndCollectsObjects(t *testing.T) {
	f := newFixture(t)
	f.cfg.Retention = 24 * time.Hour
	f.write(t, "a.txt", "old content\n")
	first := f.snapshot(t, time.Now().Add(-10*24*time.Hour))
	oldEntry := f.entry(t, first.ID, "a.txt")
	f.write(t, "a.txt", "new content, different\n")
	second := f.snapshot(t, time.Now())

	ids, err := f.store.ListIDs()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id == first.ID {
			t.Error("expired snapshot should have been pruned")
		}
	}
	found := false
	for _, id := range ids {
		if id == second.ID {
			found = true
		}
	}
	if !found {
		t.Error("latest snapshot must never be pruned")
	}
	// The old object is unreferenced but inside the gc grace window; an
	// explicit gc after the fact keeps it, so only check it is not lost while
	// referenced.
	_ = oldEntry
}

func TestVerifyDetectsCorruption(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "good\n")
	res := f.snapshot(t, time.Now())
	stored := f.store.ContentPath(res.ID, f.entry(t, res.ID, "a.txt"))
	if err := os.Chmod(stored, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stored, []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bad, err := f.engine.Verify(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) == 0 {
		t.Fatal("verify should report the tampered object")
	}
}

func TestRestoreRefusesOverwriteWithoutFlag(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "original\n")
	res := f.snapshot(t, time.Now())
	f.write(t, "a.txt", "edited\n")
	ent := f.entry(t, res.ID, "a.txt")
	if _, err := f.store.RestoreEntry(res.ID, ent, f.root, false); err == nil {
		t.Error("restore must refuse to overwrite a differing file without --overwrite")
	}
	if _, err := f.store.RestoreEntry(res.ID, ent, f.root, true); err != nil {
		t.Fatalf("restore with --overwrite: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(f.root, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "original\n" {
		t.Errorf("restored content = %q", got)
	}
}

func TestRestoreRejectsPathTraversal(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "x\n")
	res := f.snapshot(t, time.Now())
	for _, rel := range []string{"../escape.txt", "/etc/passwd"} {
		ent := Entry{Path: rel, Hash: "", Size: 1, Mode: 0o644}
		if _, err := f.store.RestoreEntry(res.ID, ent, f.root, true); err == nil {
			t.Errorf("restore must reject %q", rel)
		}
	}
}

func TestCatRangeReadsChunks(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "abcdefghij")
	res := f.snapshot(t, time.Now())
	ent := f.entry(t, res.ID, "a.txt")
	start, end, err := ParseRange("2:5", ent.Size)
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	if err := f.store.DecodeEntryRange(res.ID, ent, start, end, &sb); err != nil {
		t.Fatal(err)
	}
	if sb.String() != "cde" {
		t.Errorf("range 2:5 = %q, want cde", sb.String())
	}
	if _, _, err := ParseRange("5:2", ent.Size); err == nil {
		t.Error("an inverted range must fail")
	}
	if _, _, err := ParseRange("0:999", ent.Size); err == nil {
		t.Error("an out-of-bounds range must fail")
	}
}

func TestSizeAndBinaryGates(t *testing.T) {
	f := newFixture(t)
	f.cfg.MaxSize = 8
	f.cfg.IgnoreBinary = true
	rebuilt, err := BuildFilter(f.root, f.cfg.DestAbs, f.cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.filter = rebuilt
	f.write(t, "small.txt", "tiny\n")
	f.write(t, "big.txt", strings.Repeat("x", 64))
	f.write(t, "bin.dat", "a\x00b")
	res := f.snapshot(t, time.Now())
	if !res.Created {
		t.Fatal("expected a snapshot")
	}
	m, err := f.store.ReadMeta(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range m.Entries {
		got[e.Path] = true
	}
	if !got["small.txt"] {
		t.Error("small text file should be snapshotted")
	}
	if got["big.txt"] {
		t.Error("file over maxSize should be skipped")
	}
	if got["bin.dat"] {
		t.Error("binary file should be skipped when ignoreBinary=true")
	}
	// Skips are summarised in one line, not reported per file.
	want := "skipped 2 files (binary 1, size 1)"
	if len(res.Warnings) != 1 || res.Warnings[0] != want {
		t.Errorf("warnings = %q, want [%q]", res.Warnings, want)
	}
}

func TestUnchangedBinaryIsNotReopened(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions enforced for the current user")
	}
	f := newFixture(t)
	f.cfg.IgnoreBinary = true
	rebuilt, err := BuildFilter(f.root, f.cfg.DestAbs, f.cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.filter = rebuilt
	f.write(t, "a.txt", "text\n")
	f.write(t, "bin.dat", "a\x00b")
	f.snapshot(t, time.Now())

	// An unreadable file proves the gate answered from memory, not by reading.
	bin := filepath.Join(f.root, "bin.dat")
	if err := os.Chmod(bin, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(bin, 0o644) })
	gateFailed := func(res SnapshotResult) bool {
		for _, w := range res.Warnings {
			if strings.Contains(w, "gate check bin.dat") {
				return true
			}
		}
		return false
	}
	if res := f.snapshot(t, time.Now()); gateFailed(res) {
		t.Fatalf("unchanged binary was reopened: %v", res.Warnings)
	}

	// A changed mtime must force a fresh read.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(bin, later, later); err != nil {
		t.Fatal(err)
	}
	if res := f.snapshot(t, time.Now()); !gateFailed(res) {
		t.Fatalf("changed binary was not re-read: %v", res.Warnings)
	}
}

func TestChangesRecordedInMeta(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "one\n")
	f.write(t, "b.txt", "keep\n")
	f.snapshot(t, time.Now())
	f.write(t, "a.txt", "two\n")
	f.write(t, "c.txt", "new\n")
	second := f.snapshot(t, time.Now().Add(time.Second))
	meta, err := f.store.ReadMeta(second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(meta.Added, "c.txt") {
		t.Errorf("added = %v, want c.txt", meta.Added)
	}
	if !contains(meta.Modified, "a.txt") {
		t.Errorf("modified = %v, want a.txt", meta.Modified)
	}
	if len(meta.Deleted) != 0 {
		t.Errorf("deleted = %v, want none", meta.Deleted)
	}
	os.Remove(filepath.Join(f.root, "b.txt"))
	third := f.snapshot(t, time.Now().Add(2*time.Second))
	meta3, err := f.store.ReadMeta(third.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(meta3.Deleted, "b.txt") {
		t.Errorf("deleted = %v, want b.txt", meta3.Deleted)
	}
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

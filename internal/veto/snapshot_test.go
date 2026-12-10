package veto

import (
	"os"
	"path/filepath"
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
	cfg.DestAbs = filepath.Join(root, ".veto")
	cfg.Workers = 4
	cfg.IgnoreBinary = false // keep the gate out of the way except where tested
	filter, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(root, cfg.DestAbs)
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

func TestUnchangedFileSharesInodeAcrossSnapshots(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "stable\n")
	f.write(t, "b.txt", "v1\n")
	first := f.snapshot(t, time.Now())
	// Change only b.txt so a second snapshot is created.
	f.write(t, "b.txt", "v2 now longer\n")
	second := f.snapshot(t, time.Now().Add(time.Second))
	if !second.Created {
		t.Fatal("second snapshot should be created")
	}
	a1, err := os.Stat(f.store.FileIn(first.ID, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	a2, err := os.Stat(f.store.FileIn(second.ID, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(a1, a2) {
		t.Error("unchanged file should be hardlinked across snapshots (same inode)")
	}
	b1, err := os.Stat(f.store.FileIn(first.ID, "b.txt"))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := os.Stat(f.store.FileIn(second.ID, "b.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(b1, b2) {
		t.Error("changed file must be a separate copy, not a link")
	}
}

func TestInPlaceOverwriteKeepsHistoryIntact(t *testing.T) {
	f := newFixture(t)
	f.write(t, "doc.txt", "version one\n")
	first := f.snapshot(t, time.Now())

	// Overwrite the live file in place, as editors often do (same inode).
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

	stored, err := os.ReadFile(f.store.FileIn(first.ID, "doc.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(stored) != "version one\n" {
		t.Errorf("old snapshot content changed: %q", stored)
	}
	liveInfo, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	storedInfo, err := os.Stat(f.store.FileIn(first.ID, "doc.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(liveInfo, storedInfo) {
		t.Error("store file must never share an inode with the live source")
	}
	// The manifest hash of the old snapshot must still match its content.
	oldMeta, err := f.store.ReadMeta(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := HashFile(f.store.FileIn(first.ID, "doc.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range oldMeta.Entries {
		if ent.Path == "doc.txt" && ent.Hash != got {
			t.Errorf("old snapshot hash drifted: meta=%s file=%s", ent.Hash, got)
		}
	}
}

func TestStoreFilesAreReadOnly(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "data\n")
	res := f.snapshot(t, time.Now())
	info, err := os.Stat(f.store.FileIn(res.ID, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o222 != 0 {
		t.Errorf("store file should be read-only, mode=%v", info.Mode().Perm())
	}
}

func TestPruneKeepsLatest(t *testing.T) {
	f := newFixture(t)
	f.cfg.Retention = 24 * time.Hour
	f.write(t, "a.txt", "old\n")
	first := f.snapshot(t, time.Now().Add(-10*24*time.Hour))
	f.write(t, "a.txt", "new content\n")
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
}

func TestVerifyDetectsCorruption(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "good\n")
	res := f.snapshot(t, time.Now())
	stored := f.store.FileIn(res.ID, "a.txt")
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
		t.Fatal("verify should report the tampered file")
	}
}

func TestRestoreRefusesOverwriteWithoutFlag(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "original\n")
	res := f.snapshot(t, time.Now())
	f.write(t, "a.txt", "edited\n")

	ent := Entry{Path: "a.txt", Hash: "", Size: 100, Mode: 0o644}
	meta, err := f.store.ReadMeta(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range meta.Entries {
		if e.Path == "a.txt" {
			ent = e
		}
	}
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
	meta, err := f.store.ReadMeta(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	ent := meta.Entries[0]
	start, end, err := ParseRange("2:5", ent.Size)
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	if err := f.store.ReadEntryChunk(res.ID, ent, start, end, &sb); err != nil {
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
	meta, err := f.store.ReadMeta(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range meta.Entries {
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
}

func TestChangesRecordedInMeta(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "one\n")
	f.write(t, "b.txt", "keep\n")
	first := f.snapshot(t, time.Now())
	f.write(t, "a.txt", "two\n")
	f.write(t, "c.txt", "new\n")
	_ = first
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
	f.write(t, "b.txt", "")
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

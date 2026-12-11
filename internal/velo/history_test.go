package velo

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func jsonMarshal(v any) ([]byte, error) { return json.MarshalIndent(v, "", "  ") }

func TestRenameDetectionDisplay(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "same content\n")
	f.snapshot(t, time.Now())
	if err := os.Remove(filepath.Join(f.root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	f.write(t, "b.txt", "same content\n")
	res := f.snapshot(t, time.Now().Add(time.Second))
	renames, err := f.store.RenamesFor(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if renames["a.txt"] != "b.txt" {
		t.Fatalf("renames = %v, want a.txt -> b.txt", renames)
	}
	meta, err := f.store.ReadMeta(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	entries := ChangeEntriesRenamed(meta, renames)
	found := false
	for _, e := range entries {
		if e.Status == "R" && e.Path == "a.txt -> b.txt" {
			found = true
		}
	}
	if !found {
		t.Errorf("entries = %v, want an R entry", entries)
	}
}

func TestRenameIgnoresEmptyAndDuplicates(t *testing.T) {
	oldEntries := map[string]Entry{
		"a": {Path: "a", Hash: "h1", Size: 10},
		"b": {Path: "b", Hash: "h1", Size: 10}, // same hash: not unique
		"e": {Path: "e", Hash: "h2", Size: 0},  // empty file
	}
	newEntries := map[string]Entry{
		"x": {Path: "x", Hash: "h1", Size: 10},
		"y": {Path: "y", Hash: "h2", Size: 0},
	}
	if got := DetectRenames(oldEntries, newEntries, []string{"a", "b", "e"}, []string{"x", "y"}); len(got) != 0 {
		t.Errorf("renames = %v, want none", got)
	}
}

func TestLogSinceAndPath(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "old\n")
	old := f.snapshot(t, time.Now().Add(-10*24*time.Hour))
	f.write(t, "b.txt", "new\n")
	recent := f.snapshot(t, time.Now())

	infos, err := f.store.Log("", 24*time.Hour, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, info := range infos {
		if info.Meta.ID == old.ID {
			t.Error("--since must drop the old snapshot")
		}
	}
	found := false
	for _, info := range infos {
		if info.Meta.ID == recent.ID {
			found = true
		}
	}
	if !found {
		t.Error("--since must keep the recent snapshot")
	}
	infos, err = f.store.Log("b.txt", 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].Meta.ID != recent.ID {
		t.Errorf("path filter returned %d snapshots", len(infos))
	}
}

func TestTagsAndPruneCleanup(t *testing.T) {
	f := newFixture(t)
	// Keep the first snapshot inside the default 1d retention so it survives
	// the second snapshot's automatic prune.
	f.write(t, "a.txt", "old\n")
	old := f.snapshot(t, time.Now().Add(-1*time.Hour))
	f.write(t, "a.txt", "new content\n")
	recent := f.snapshot(t, time.Now())

	if err := f.store.SetTag("v1", old.ID, "first"); err != nil {
		t.Fatal(err)
	}
	tags, err := f.store.ReadTags()
	if err != nil {
		t.Fatal(err)
	}
	if tags["v1"].Snapshot != old.ID || tags["v1"].Message != "first" {
		t.Fatalf("tags = %+v", tags)
	}
	if err := f.engine.Prune(30*time.Minute, recent.ID); err != nil {
		t.Fatal(err)
	}
	tags, err = f.store.ReadTags()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := tags["v1"]; ok {
		t.Error("dangling tag should be removed with its snapshot")
	}
}

func TestStatusSummaryDetectsModification(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "one\n")
	f.snapshot(t, time.Now())
	if entries, err := StatusSummary(f.cfg, f.filter, f.store); err != nil {
		t.Fatal(err)
	} else if len(entries) != 0 {
		t.Fatalf("clean tree reported %v", entries)
	}
	f.write(t, "a.txt", "two, changed\n")
	entries, err := StatusSummary(f.cfg, f.filter, f.store)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Status != "M" || entries[0].Path != "a.txt" {
		t.Fatalf("status = %v", entries)
	}
}

func TestUnifiedDiff(t *testing.T) {
	got := UnifiedDiff("a", "b", []byte("one\ntwo\n"), []byte("one\nthree\n"))
	if !strings.Contains(got, "-two") || !strings.Contains(got, "+three") {
		t.Errorf("diff = %q", got)
	}
	if !strings.HasPrefix(got, "--- a") {
		t.Errorf("diff header = %q", got)
	}
	bin := UnifiedDiff("a", "b", []byte("x\x00y"), []byte("x\x00z"))
	if !strings.Contains(bin, "Binary files") {
		t.Errorf("binary diff = %q", bin)
	}
}

func TestConfigNewKeys(t *testing.T) {
	root := t.TempDir()
	conf := filepath.Join(root, ConfigFileName)
	content := "watchMode = fsnotify\nverifyModified = true\nencrypt = true\nkey = /tmp/velo-test-key\n"
	if err := os.WriteFile(conf, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(root, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WatchMode != "fsnotify" || !cfg.VerifyModified || !cfg.Encrypt {
		t.Fatalf("config = %+v", cfg)
	}
	if err := os.WriteFile(conf, []byte("watchMode = bogus\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(root, Overrides{}); err == nil {
		t.Error("invalid watchMode must fail")
	}
}

func TestSnapshotTimeFromID(t *testing.T) {
	want := time.Date(2026, 12, 10, 4, 34, 47, 709e6, time.UTC)
	for _, id := range []string{"20261210T043447.709Z", "20261210T043447.709Z-2"} {
		got, err := SnapshotTime(id)
		if err != nil || !got.Equal(want) {
			t.Errorf("SnapshotTime(%q) = %v, %v; want %v", id, got, err, want)
		}
	}
	if _, err := SnapshotTime("not-an-id"); err == nil {
		t.Error("an id without a time must fail")
	}
}

func TestManifestIsCompressed(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "data\n")
	res := f.snapshot(t, time.Now())
	raw, err := os.ReadFile(f.store.MetaPath(res.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, gzipMagic) {
		t.Fatalf("manifest is not gzip: %q", raw[:min(len(raw), 16)])
	}
	if got := f.content(t, res.ID, "a.txt"); got != "data\n" {
		t.Errorf("round trip content = %q", got)
	}
}

func TestFormatSnapshotTime(t *testing.T) {
	in := time.Date(2026, 12, 11, 19, 5, 20, 0, time.UTC)
	got := FormatSnapshotTime(in)
	want := in.Local().Format("2006-01-02 15:04:05 -0700")
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestSnapshotLabel(t *testing.T) {
	label := SnapshotLabel("20261211T190520.000Z")
	if !strings.Contains(label, "20261211T190520.000Z (") {
		t.Fatalf("label missing id and time: %s", label)
	}
	if got := SnapshotLabel("not-a-snapshot"); got != "not-a-snapshot" {
		t.Fatalf("bad id should stay bare, got %q", got)
	}
}

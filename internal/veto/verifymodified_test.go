package veto

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestVerifyModifiedDetectsSameSizeSameMtimeEdit proves the optional
// hash-based change detection catches an edit that size+mtime alone miss.
func TestVerifyModifiedDetectsSameSizeSameMtimeEdit(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "aaaa\n")
	first := f.snapshot(t, time.Now())
	live := filepath.Join(f.root, "a.txt")
	info, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	mtime := info.ModTime()

	// Same size, different bytes, then restore the original mtime.
	if err := os.WriteFile(live, []byte("bbbb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(live, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	// Default detection keeps low I/O and misses this edit.
	second := f.snapshot(t, time.Now().Add(time.Second))
	if second.Created {
		t.Fatal("size+mtime detection should miss the same-size, same-mtime edit")
	}

	// With verifyModified the edit is caught.
	f.cfg.VerifyModified = true
	rebuilt, err := BuildFilter(f.root, f.cfg.DestAbs, f.cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.filter = rebuilt
	third := f.snapshot(t, time.Now().Add(2*time.Second))
	if !third.Created {
		t.Fatal("verifyModified should create a snapshot for the changed bytes")
	}
	if got := f.content(t, third.ID, "a.txt"); got != "bbbb\n" {
		t.Errorf("snapshot content = %q, want bbbb", got)
	}
	// The old snapshot still holds the original bytes.
	if got := f.content(t, first.ID, "a.txt"); got != "aaaa\n" {
		t.Errorf("old snapshot content = %q, want aaaa", got)
	}
}

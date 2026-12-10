package veto

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeOrphan(t *testing.T, store *Store, oid string, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(store.ObjectsDir(), oid[:2])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, oid)
	if err := os.WriteFile(p, []byte("orphan"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGCRunsWhileWatchHoldsStoreLock(t *testing.T) {
	f := newFixture(t)
	f.write(t, "keep.txt", "keep")
	res := f.snapshot(t, time.Now())

	watch, err := AcquireLock(f.store.LockPath())
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Release()

	orphan := writeOrphan(t, f.store, strings.Repeat("a", 64), 2*gcGrace)
	removed, err := f.engine.GC(gcGrace)
	if err != nil {
		t.Fatalf("gc while watch lock held: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed %d object(s), want 1", removed)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan object still present: %v", err)
	}
	ent := f.entry(t, res.ID, "keep.txt")
	if _, err := os.Stat(filepath.Join(f.store.ObjectsDir(), ent.Hash[:2], ent.Hash)); err != nil {
		t.Fatalf("referenced object was collected: %v", err)
	}
}

func TestPruneRunsWhileWatchHoldsStoreLock(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "a")
	old := f.snapshot(t, time.Now().Add(-48*time.Hour))
	f.write(t, "b.txt", "b")
	f.snapshot(t, time.Now())

	watch, err := AcquireLock(f.store.LockPath())
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Release()

	if err := f.engine.Prune(time.Hour, ""); err != nil {
		t.Fatalf("prune while watch lock held: %v", err)
	}
	if _, err := os.Stat(f.store.MetaPath(old.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired snapshot %s still present: %v", old.ID, err)
	}
}

func TestGCWaitsForSnapshotWriteLock(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "a")
	f.snapshot(t, time.Now())

	pass, err := AcquireLock(f.store.WriteLockPath())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.engine.GC(gcGrace)
		done <- err
	}()
	select {
	case <-done:
		t.Fatal("gc ran while the snapshot write lock was held")
	case <-time.After(100 * time.Millisecond):
	}
	if err := pass.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("gc after release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("gc did not finish after the write lock was released")
	}
}

func TestSnapshotWaitsForWriteLock(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "a")
	f.snapshot(t, time.Now())
	f.write(t, "a.txt", "b")

	pass, err := AcquireLock(f.store.WriteLockPath())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.engine.Snapshot(SnapshotOptions{Config: f.cfg, Filter: f.filter})
		done <- err
	}()
	select {
	case <-done:
		t.Fatal("snapshot ran while the write lock was held")
	case <-time.After(100 * time.Millisecond):
	}
	if err := pass.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("snapshot after release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot did not finish after the write lock was released")
	}
}

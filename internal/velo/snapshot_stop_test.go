package velo

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSnapshotStopsBeforeScan proves a closed stop aborts before any work and
// leaves no snapshot behind.
func TestSnapshotStopsBeforeScan(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "hello")
	stop := make(chan struct{})
	close(stop)

	start := time.Now()
	_, err := f.engine.Snapshot(SnapshotOptions{Config: f.cfg, Filter: f.filter, Stop: stop})
	if !errors.Is(err, ErrInterrupted) {
		t.Fatalf("err = %v, want ErrInterrupted", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("interrupted pass took %s", elapsed)
	}
	last, err := f.store.LastID()
	if err != nil {
		t.Fatal(err)
	}
	if last != "" {
		t.Fatalf("interrupted pass created snapshot %q", last)
	}
}

// TestSnapshotStopsMidPass proves a stop closed while files are being stored
// aborts the pass without writing a manifest.
func TestSnapshotStopsMidPass(t *testing.T) {
	f := newFixture(t)
	const files = 3000
	for i := 0; i < files; i++ {
		f.write(t, fmt.Sprintf("d%02d/f%04d.txt", i%50, i), fmt.Sprintf("content-%d", i))
	}
	f.cfg.Workers = 1
	stop := make(chan struct{})
	done := make(chan struct{})
	var res SnapshotResult
	var err error
	go func() {
		defer close(done)
		res, err = f.engine.Snapshot(SnapshotOptions{Config: f.cfg, Filter: f.filter, Stop: stop})
	}()

	// Close stop only after the pass has begun writing objects, so the scan
	// phase is provably finished and the worker loop is the abort path.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if countObjects(t, f.store.ObjectsDir()) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pass never started writing objects")
		}
		time.Sleep(2 * time.Millisecond)
	}
	start := time.Now()
	close(stop)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("interrupted pass did not return")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("abort took %s", elapsed)
	}
	if !errors.Is(err, ErrInterrupted) {
		t.Fatalf("err = %v, want ErrInterrupted", err)
	}
	if res.ID != "" || res.Created {
		t.Fatalf("interrupted pass reported snapshot %q (created=%v)", res.ID, res.Created)
	}
	if n := countObjects(t, f.store.MetaDir()); n != 0 {
		t.Fatalf("interrupted pass wrote %d manifest(s)", n)
	}
	last, err := f.store.LastID()
	if err != nil {
		t.Fatal(err)
	}
	if last != "" {
		t.Fatalf("interrupted pass created snapshot %q", last)
	}
}

// countObjects counts regular files under dir, 0 when it does not exist yet.
func countObjects(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

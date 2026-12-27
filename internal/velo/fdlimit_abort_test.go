//go:build darwin || linux

package velo

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// limitFreeFDs lowers the soft RLIMIT_NOFILE so exactly free handles are
// available for new opens, and returns an idempotent restore. Open handles
// always take the lowest free number, so probing that many handles finds the
// free slots; the limit is then set just above the highest one. Not parallel:
// the limit is process-wide.
func limitFreeFDs(t *testing.T, free int) func() {
	t.Helper()
	var saved syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &saved); err != nil {
		t.Fatalf("getrlimit: %v", err)
	}
	n := free
	if n == 0 {
		n = 1 // one probe learns the lowest free number
	}
	probes := make([]*os.File, 0, n)
	for i := 0; i < n; i++ {
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatalf("probe open: %v", err)
		}
		probes = append(probes, f)
	}
	top := int(probes[len(probes)-1].Fd())
	for _, f := range probes {
		f.Close()
	}
	cur := top + 1
	if free == 0 {
		cur = top
	}
	lowered := saved
	lowered.Cur = uint64(cur)
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lowered); err != nil {
		t.Fatalf("setrlimit %d: %v", cur, err)
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &saved); err != nil {
			t.Errorf("restore rlimit: %v", err)
		}
	}
	t.Cleanup(restore)
	return restore
}

// isFDExhaustion reports whether err is the process handle limit.
func isFDExhaustion(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE)
}

// TestFDLimitSnapshotAbortsWhenHandlesExhausted: with two free handles the
// lock takes one and the worker's temp file open fails. The pass must abort
// with the limit error and must not write a manifest, advance LAST, or carry
// the changed file forward as if it were merely unreadable.
func TestFDLimitSnapshotAbortsWhenHandlesExhausted(t *testing.T) {
	f := newFixture(t)
	f.cfg.Workers = 1
	f.cfg.Retention = 0
	f.write(t, "a.txt", "alpha")
	f.write(t, "b.txt", "bravo")
	if _, err := f.engine.Snapshot(SnapshotOptions{Config: f.cfg, Filter: f.filter}); err != nil {
		t.Fatalf("baseline snapshot: %v", err)
	}
	lastBefore, err := f.store.LastID()
	if err != nil {
		t.Fatal(err)
	}
	idsBefore, err := f.store.ListIDs()
	if err != nil {
		t.Fatal(err)
	}

	f.write(t, "a.txt", "alpha, changed and longer")
	if err := os.Remove(filepath.Join(f.root, "b.txt")); err != nil {
		t.Fatal(err)
	}

	restore := limitFreeFDs(t, 2)
	_, snapErr := f.engine.Snapshot(SnapshotOptions{Config: f.cfg, Filter: f.filter, Now: time.Now().UTC().Add(time.Second)})
	restore()

	if !isFDExhaustion(snapErr) {
		t.Fatalf("Snapshot err = %v, want EMFILE/ENFILE", snapErr)
	}
	lastAfter, err := f.store.LastID()
	if err != nil {
		t.Fatal(err)
	}
	if lastAfter != lastBefore {
		t.Fatalf("LAST moved from %q to %q on a handle-limit abort", lastBefore, lastAfter)
	}
	idsAfter, err := f.store.ListIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(idsAfter) != len(idsBefore) {
		t.Fatalf("manifest count %d -> %d on a handle-limit abort", len(idsBefore), len(idsAfter))
	}
}

// TestFDLimitScanAbortsWithZeroHandles: with no handle free the root cannot be
// listed. The scan must fail, not return an empty, partial result.
func TestFDLimitScanAbortsWithZeroHandles(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "alpha")
	restore := limitFreeFDs(t, 0)
	entries, warnings, err := ScanStoppable(f.root, f.filter, nil)
	restore()
	if !isFDExhaustion(err) {
		t.Fatalf("ScanStoppable err = %v (entries=%d, warnings=%v), want EMFILE/ENFILE", err, len(entries), warnings)
	}
}

// TestFDLimitStoreEntryVerifyModifiedAborts: the VerifyModified identity read
// fails on a handle limit. The unchanged entry must not be trusted and carried
// forward on that read failure.
func TestFDLimitStoreEntryVerifyModifiedAborts(t *testing.T) {
	f := newFixture(t)
	f.filter.cfg.VerifyModified = true
	f.write(t, "a.txt", "alpha")
	path := filepath.Join(f.root, "a.txt")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fp := Fingerprint{Size: fi.Size(), MtimeUnixNano: fi.ModTime().UnixNano(), Mode: uint32(fi.Mode().Perm())}
	prev := Entry{Path: "a.txt", Hash: "deadbeef", Size: fp.Size, MtimeUnixNano: fp.MtimeUnixNano, Mode: fp.Mode}

	restore := limitFreeFDs(t, 0)
	ent, err := f.engine.storeEntry(path, "a.txt", fp, prev, true, f.filter,
		func(string, ...any) {}, func(string) {})
	restore()
	if !isFDExhaustion(err) {
		t.Fatalf("storeEntry err = %v (entry=%+v), want EMFILE/ENFILE", err, ent)
	}
}

// TestFDLimitStoreEntryWriteFailureAborts: a changed file whose temp object
// cannot be created must abort, not be carried forward as the previous version.
func TestFDLimitStoreEntryWriteFailureAborts(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a.txt", "alpha")
	path := filepath.Join(f.root, "a.txt")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fp := Fingerprint{Size: fi.Size(), MtimeUnixNano: fi.ModTime().UnixNano(), Mode: uint32(fi.Mode().Perm())}
	prev := Entry{Path: "a.txt", Hash: "deadbeef", Size: fp.Size + 1, MtimeUnixNano: fp.MtimeUnixNano, Mode: fp.Mode}

	restore := limitFreeFDs(t, 1)
	ent, err := f.engine.storeEntry(path, "a.txt", fp, prev, true, f.filter,
		func(string, ...any) {}, func(string) {})
	restore()
	if !isFDExhaustion(err) {
		t.Fatalf("storeEntry err = %v (entry=%+v), want EMFILE/ENFILE", err, ent)
	}
}

// TestFDLimitGateAbortsWithZeroHandles: the binary gate reads the file. A
// failed read is an error, not a verdict. Not discriminating on old code: the
// old storeEntry already returned the gate error; only the worker swallowed it.
func TestFDLimitGateAbortsWithZeroHandles(t *testing.T) {
	f := newFixture(t)
	f.filter.cfg.IgnoreBinary = true
	f.write(t, "a.txt", "alpha")
	path := filepath.Join(f.root, "a.txt")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fp := Fingerprint{Size: fi.Size(), MtimeUnixNano: fi.ModTime().UnixNano(), Mode: uint32(fi.Mode().Perm())}
	prev := Entry{Path: "a.txt", Hash: "deadbeef", Size: fp.Size + 1, MtimeUnixNano: fp.MtimeUnixNano, Mode: fp.Mode}

	restore := limitFreeFDs(t, 0)
	ent, err := f.engine.storeEntry(path, "a.txt", fp, prev, true, f.filter,
		func(string, ...any) {}, func(string) {})
	restore()
	if !isFDExhaustion(err) {
		t.Fatalf("storeEntry err = %v (entry=%+v), want EMFILE/ENFILE", err, ent)
	}
}

// TestFDLimitNestedGitignoreRootListAborts: the root cannot be listed at all,
// so the nested .gitignore scan must fail rather than report "no nested files".
func TestFDLimitNestedGitignoreRootListAborts(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", ".gitignore"), []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	restore := limitFreeFDs(t, 0)
	got, warnings, err := findNestedGitignores(root, "", nil)
	restore()
	if !isFDExhaustion(err) {
		t.Fatalf("findNestedGitignores err = %v (dirs=%d, warnings=%v), want EMFILE/ENFILE", err, len(got), warnings)
	}
}

// TestFDLimitNestedGitignoreReadAborts: the nested .gitignore read itself hits
// the limit. The failed read must not be cached as "no rules".
func TestFDLimitNestedGitignoreReadAborts(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", ".gitignore"), []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var restore func()
	lower := func(rel string) bool {
		// Runs just before the read of sub/.gitignore; lower the limit once.
		if restore == nil && rel == "sub" {
			restore = limitFreeFDs(t, 0)
		}
		return false
	}
	got, warnings, err := findNestedGitignores(root, "", lower)
	if restore != nil {
		restore()
	}
	if !isFDExhaustion(err) {
		t.Fatalf("findNestedGitignores err = %v (dirs=%d, warnings=%v), want EMFILE/ENFILE", err, len(got), warnings)
	}
}

// TestFDLimitCountCalibration: with the soft limit lowered so a known number of
// handles are free, the computed free count must match it exactly. A wrong
// platform self-count (fdDarwinSelf, or 1 on linux) shows up here as an
// off-by-one.
func TestFDLimitCountCalibration(t *testing.T) {
	const free = 64
	restore := limitFreeFDs(t, free)
	defer restore()
	got, ok := fdFree()
	if !ok {
		t.Skip("handle count unavailable on this platform")
	}
	if got != free {
		t.Fatalf("fdFree() = %d with %d handles free (off by %d); the platform self-count is wrong", got, free, got-free)
	}
}

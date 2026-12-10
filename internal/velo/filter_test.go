package velo

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParsePatternAnchoring(t *testing.T) {
	p, err := ParsePattern("/build")
	if err != nil || p == nil {
		t.Fatalf("ParsePattern: %v", err)
	}
	if !p.Anchored {
		t.Fatal("leading slash must anchor the pattern")
	}
	if !p.Matches("build", true) {
		t.Error("/build should match root-level build")
	}
	if p.Matches("src/build", true) {
		t.Error("/build must not match src/build")
	}
}

func TestPatternBasenameAnyDepth(t *testing.T) {
	p, err := ParsePattern("*.log")
	if err != nil || p == nil {
		t.Fatal(err)
	}
	if !p.Matches("a/b/c.log", false) {
		t.Error("*.log should match at any depth")
	}
	if !p.Matches("c.log", false) {
		t.Error("*.log should match at the root")
	}
}

func TestPatternDirectoryMatching(t *testing.T) {
	p, err := ParsePattern("node_modules/")
	if err != nil || p == nil {
		t.Fatal(err)
	}
	if !p.Matches("node_modules", true) {
		t.Error("should match the directory itself")
	}
	if !p.Matches("node_modules/foo/bar.js", false) {
		t.Error("should match files under the directory")
	}
	if p.Matches("node_modules", false) {
		t.Error("dir-only pattern must not match a file")
	}
	if !p.Matches("web/node_modules/x.js", false) {
		t.Error("should match a nested directory")
	}
	if p.Matches("web/node_modules", false) {
		t.Error("dir-only pattern must not match a nested file")
	}
}

func TestFilterDefaultsKeepEnv(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.Ignored(".env", false) {
		t.Error(".env must not be ignored by default")
	}
	if f.Ignored(".env.local", false) {
		t.Error(".env.local must not be ignored by default")
	}
	if !f.Ignored("node_modules/x.js", false) {
		t.Error("node_modules must be ignored by default")
	}
	if !f.Ignored("__pycache__/x.pyc", false) {
		t.Error("__pycache__ must be ignored by default")
	}
}

func TestFilterLastMatchWins(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, []string{"!*.log"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Add an ignore for *.log first, then the CLI negation wins.
	f2, err := BuildFilter(root, cfg.DestAbs, cfg, []string{"*.log", "!keep.log"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f2.Ignored("keep.log", false) {
		t.Error("a later negation must re-include keep.log")
	}
	if !f2.Ignored("other.log", false) {
		t.Error("other.log should be ignored")
	}
	_ = f
}

func TestFilterIncludeBeatsIgnoreAndGates(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, []string{"dist/"}, []string{"dist/keep.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if f.Ignored("dist/keep.txt", false) {
		t.Error("an explicit include must beat an ignore")
	}
	if !f.Ignored("dist/other.txt", false) {
		t.Error("non-included files in dist stay ignored")
	}
	excluded, reason := f.GateExcluded("dist/keep.txt", 100<<20, true)
	if excluded {
		t.Errorf("include must bypass size and binary gates, got %s", reason)
	}
	excluded, reason = f.GateExcluded("big.bin", 100<<20, true)
	if !excluded || reason != "size" {
		t.Errorf("a big file must be gated by size, got excluded=%v reason=%s", excluded, reason)
	}
}

func TestFilterNeverIncludesDest(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, ".velo")
	cfg := DefaultConfig(root)
	cfg.DestAbs = dest
	f, err := BuildFilter(root, dest, cfg, nil, []string{".velo/**", ".velo"})
	if err != nil {
		t.Fatal(err)
	}
	if !f.Ignored(".velo", true) {
		t.Error("the store directory itself must always be ignored")
	}
	if !f.Ignored(".velo/snapshots/x/file", false) {
		t.Error("files inside the store must always be ignored")
	}
	if f.Included(".velo/snapshots/x/file", false) {
		t.Error("an include must never bring back the store")
	}
}

func TestIsBinaryFile(t *testing.T) {
	dir := t.TempDir()
	text := filepath.Join(dir, "a.txt")
	bin := filepath.Join(dir, "b.bin")
	if err := os.WriteFile(text, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("he\x00lo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := IsBinaryFile(text); err != nil || b {
		t.Errorf("text file: binary=%v err=%v", b, err)
	}
	if b, err := IsBinaryFile(bin); err != nil || !b {
		t.Errorf("binary file: binary=%v err=%v", b, err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := IsBinaryFile(empty); err != nil || b {
		t.Errorf("empty file should be text with no error: binary=%v err=%v", b, err)
	}
}

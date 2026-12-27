package velo

import (
	"os"
	"path/filepath"
	"strings"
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

func TestGitignoreIgnoredEnvStillTracked(t *testing.T) {
	root := t.TempDir()
	// A project .gitignore that ignores .env.
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.Ignored(".env", false) {
		t.Error(".env must still be tracked even though .gitignore ignores it")
	}
	if f.Ignored(".env.local", false) {
		t.Error(".env.local must still be tracked even though .gitignore ignores .env")
	}
}

func TestGitignoreIgnoresEnvFolder(t *testing.T) {
	root := t.TempDir()
	// GitHub's Python .gitignore template lists `.env`, which matches both
	// files and directories. The built-in .env/ folder ignore must keep a
	// .env/ virtualenv out even though the env negation keeps .env files tracked.
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".env", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env", "lib", "x.py"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env.local"), []byte("SECRET=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !f.Ignored(".env", true) {
		t.Error(".env/ folder must be ignored even though .env files are tracked")
	}
	if f.Ignored(".env.local", false) {
		t.Error(".env.local file must still be tracked")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[".env.local"]; !ok {
		t.Error(".env.local must be scanned")
	}
	if _, ok := got[".env"]; ok {
		t.Error(".env/ folder itself must not be scanned")
	}
	if _, ok := got[".env/lib/x.py"]; ok {
		t.Error(".env/lib/x.py must not be scanned because .env/ is ignored")
	}
}

func TestCliIgnoreCanOptOutEnv(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, []string{".env"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !f.Ignored(".env", false) {
		t.Error("--ignore .env must be able to drop .env despite the built-in negation")
	}
}

func TestNodeModulesEnvLocalNotScanned(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "node_modules", "pkg", ".env.local"), []byte("SECRET=2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// An unanchored negation never forces velo to descend into an ignored folder.
	if !f.Ignored("node_modules", true) {
		t.Error("node_modules must be ignored")
	}
	if f.MayDescend("node_modules") {
		t.Error("MayDescend(node_modules) must be false")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["node_modules/pkg/.env.local"]; ok {
		t.Error("node_modules/pkg/.env.local must not be scanned")
	}
}

func TestVeloignoreIgnoredEnvDropsIt(t *testing.T) {
	root := t.TempDir()
	// .veloignore comes after the built-in env negation, so it can drop .env.
	if err := os.WriteFile(filepath.Join(root, ".veloignore"), []byte(".env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !f.Ignored(".env", false) {
		t.Error(".veloignore .env must drop .env even though it is tracked by default")
	}
}

func TestVeloignoreUnignoresFolderGitignoreIgnores(t *testing.T) {
	root := t.TempDir()
	// .gitignore ignores config/, .veloignore re-includes config/keep.txt via an
	// anchored negation. .veloignore is evaluated after .gitignore, so it wins.
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("config/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".veloignore"), []byte("!config/keep.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config", "keep.txt"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.Ignored("config/keep.txt", false) {
		t.Error("config/keep.txt must be tracked via .veloignore negation despite config/ in .gitignore")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["config/keep.txt"]; !ok {
		t.Error("config/keep.txt must be scanned because .veloignore re-includes it")
	}
}

func TestMayDescendNodeModulesStaysFalse(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !f.Ignored("node_modules", true) {
		t.Error("node_modules must be ignored by default")
	}
	if f.MayDescend("node_modules") {
		t.Error("MayDescend(node_modules) must be false; unanchored negations do not descend")
	}
}

func TestNodeModulesEnvNotScanned(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("SECRET=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "node_modules", "pkg", ".env"), []byte("SECRET=2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[".env"]; !ok {
		t.Error("root .env must be scanned")
	}
	if _, ok := got["node_modules/pkg/.env"]; ok {
		t.Error("node_modules/pkg/.env must not be scanned")
	}
}

func TestGitignoreBadLineSkippedWithWarning(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.log\n!\nbuild/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Warnings) == 0 {
		t.Error("expected a warning for the unparseable lone '!' line")
	}
	if !f.Ignored("app.log", false) {
		t.Error("*.log must still be ignored despite the bad line")
	}
	if !f.Ignored("build", true) {
		t.Error("build/ must still be ignored")
	}
}

func TestGitignoreBadLineStrictVeloignore(t *testing.T) {
	root := t.TempDir()
	// .veloignore stays strict: an unparseable line fails to build the filter.
	if err := os.WriteFile(filepath.Join(root, ".veloignore"), []byte("!\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	if _, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil); err == nil {
		t.Error(".veloignore with an unparseable line must fail (strict)")
	}
}

func TestParsePatternEscapes(t *testing.T) {
	// \# is a literal hash, not a comment
	p, err := ParsePattern("\\#file")
	if err != nil || p == nil {
		t.Fatalf("ParsePattern: %v", err)
	}
	if !p.Matches("#file", false) {
		t.Error("\\#file should match literal #file")
	}
	if p.Matches("file", false) {
		t.Error("\\#file should not match file")
	}

	// \! is a literal bang, not a negation
	p, err = ParsePattern("\\!bang")
	if err != nil || p == nil {
		t.Fatalf("ParsePattern: %v", err)
	}
	if p.Neg {
		t.Error("\\!bang should not be negated")
	}
	if !p.Matches("!bang", false) {
		t.Error("\\!bang should match literal !bang")
	}

	// \\ is a literal backslash
	p, err = ParsePattern("\\\\path")
	if err != nil || p == nil {
		t.Fatalf("ParsePattern: %v", err)
	}
	if !p.Matches("\\path", false) {
		t.Error("\\\\path should match literal \\path")
	}

	// Trailing backslash is invalid
	if _, err := ParsePattern("trail\\"); err == nil {
		t.Error("trailing backslash should be invalid")
	}
}

func TestNestedGitignore(t *testing.T) {
	root := t.TempDir()
	// Root .gitignore ignores logs/
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("logs/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nested .gitignore in subdir/ un-ignores logs/ under subdir only
	if err := os.MkdirAll(filepath.Join(root, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", ".gitignore"), []byte("!logs/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "subdir", "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", "logs", "app.log"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Also a log at root level should still be ignored
	if err := os.WriteFile(filepath.Join(root, "logs", "app.log"), []byte("x\n"), 0o644); err != nil {
		if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "logs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "logs", "app.log"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Root logs/ is ignored
	if !f.Ignored("logs", true) {
		t.Error("root logs/ must be ignored by root .gitignore")
	}
	if !f.Ignored("logs/app.log", false) {
		t.Error("logs/app.log must be ignored by root .gitignore")
	}
	// But subdir/logs/ is re-included by nested .gitignore
	if f.Ignored("subdir/logs", true) {
		t.Error("subdir/logs must be tracked due to nested .gitignore negation")
	}
	if f.Ignored("subdir/logs/app.log", false) {
		t.Error("subdir/logs/app.log must be tracked due to nested .gitignore negation")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["subdir/logs/app.log"]; !ok {
		t.Error("subdir/logs/app.log must be scanned")
	}
	if _, ok := got["logs/app.log"]; ok {
		t.Error("logs/app.log must not be scanned")
	}
}

func TestNestedGitignoreNegationBringsBackFile(t *testing.T) {
	root := t.TempDir()
	// Root .gitignore ignores all .log files
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nested .gitignore in subdir/ re-includes keep.log
	if err := os.MkdirAll(filepath.Join(root, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", ".gitignore"), []byte("!keep.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", "keep.log"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", "other.log"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Root *.log ignores keep.log normally...
	if !f.Ignored("subdir/other.log", false) {
		t.Error("subdir/other.log must be ignored by root *.log")
	}
	// ...but nested !keep.log re-includes it
	if f.Ignored("subdir/keep.log", false) {
		t.Error("subdir/keep.log must be re-included by nested .gitignore negation")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["subdir/keep.log"]; !ok {
		t.Error("subdir/keep.log must be scanned")
	}
	if _, ok := got["subdir/other.log"]; ok {
		t.Error("subdir/other.log must not be scanned")
	}
}

func TestNestedGitignoreMatchesAtAnyDepth(t *testing.T) {
	root := t.TempDir()
	// Root .gitignore ignores nothing about logs
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nested .gitignore in subdir/ ignores *.log at any depth under subdir
	if err := os.MkdirAll(filepath.Join(root, "subdir", "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", ".gitignore"), []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", "app.log"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", "a", "b.log"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", "a", "b", "deep.log"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !f.Ignored("subdir/app.log", false) {
		t.Error("subdir/app.log must be ignored by nested *.log")
	}
	if !f.Ignored("subdir/a/b.log", false) {
		t.Error("subdir/a/b.log must be ignored by nested *.log")
	}
	if !f.Ignored("subdir/a/b/deep.log", false) {
		t.Error("subdir/a/b/deep.log must be ignored by nested *.log")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["subdir/app.log"]; ok {
		t.Error("subdir/app.log must not be scanned")
	}
	if _, ok := got["subdir/a/b.log"]; ok {
		t.Error("subdir/a/b.log must not be scanned")
	}
	if _, ok := got["subdir/a/b/deep.log"]; ok {
		t.Error("subdir/a/b/deep.log must not be scanned")
	}
}

func TestNestedGitignoreLiteralBang(t *testing.T) {
	root := t.TempDir()
	// Root .gitignore ignores nothing
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nested .gitignore has \!bang which should match a literal file named "!bang"
	if err := os.MkdirAll(filepath.Join(root, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", ".gitignore"), []byte("\\!bang\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", "!bang"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// \!bang IS a positive ignore pattern for literal "!bang" files (not a negation)
	if !f.Ignored("subdir/!bang", false) {
		t.Error("subdir/!bang must be ignored by \\!bang pattern")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["subdir/!bang"]; ok {
		t.Error("subdir/!bang must not be scanned")
	}
}

func TestNestedGitignoreDeeperOverridesShallower(t *testing.T) {
	root := t.TempDir()
	// Root .gitignore ignores logs/
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("logs/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nested .gitignore in subdir/ re-includes logs/
	if err := os.MkdirAll(filepath.Join(root, "subdir", "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", ".gitignore"), []byte("!logs/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Deeper nested .gitignore in subdir/deep/ ignores logs/ again
	if err := os.MkdirAll(filepath.Join(root, "subdir", "deep", "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", "deep", ".gitignore"), []byte("logs/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", "logs", "keep.log"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "subdir", "deep", "logs", "drop.log"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// subdir/logs is re-included by subdir/.gitignore !logs/
	if f.Ignored("subdir/logs", true) {
		t.Error("subdir/logs must be tracked (subdir/.gitignore !logs/)")
	}
	if f.Ignored("subdir/logs/keep.log", false) {
		t.Error("subdir/logs/keep.log must be tracked")
	}
	// But subdir/deep/logs is re-ignored by deeper .gitignore
	if !f.Ignored("subdir/deep/logs", true) {
		t.Error("subdir/deep/logs must be ignored by deeper .gitignore")
	}
	if !f.Ignored("subdir/deep/logs/drop.log", false) {
		t.Error("subdir/deep/logs/drop.log must be ignored")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["subdir/logs/keep.log"]; !ok {
		t.Error("subdir/logs/keep.log must be scanned")
	}
	if _, ok := got["subdir/deep/logs/drop.log"]; ok {
		t.Error("subdir/deep/logs/drop.log must not be scanned")
	}
}

func TestVeloignoreKeepsEnvInGitignoredFolder(t *testing.T) {
	root := t.TempDir()
	// .gitignore ignores config/
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("config/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// .veloignore re-includes config/.env
	if err := os.WriteFile(filepath.Join(root, ".veloignore"), []byte("!/config/.env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config", ".env"), []byte("SECRET=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.Ignored("config/.env", false) {
		t.Error("config/.env must be tracked via .veloignore negation despite config/ in .gitignore")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["config/.env"]; !ok {
		t.Error("config/.env must be scanned")
	}
}

func TestNestedGitignoreReadErrorWarns(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based test skipped when running as root")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	giPath := filepath.Join(root, "subdir", ".gitignore")
	if err := os.WriteFile(giPath, []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(giPath, 0o000); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The read error should produce a warning, not a hard failure.
	if len(f.Warnings) == 0 {
		t.Error("expected a warning for unreadable nested .gitignore")
	}
}

func TestNestedGitignoreInsideIgnoredFolderSkipped(t *testing.T) {
	root := t.TempDir()
	// Root .gitignore ignores build/
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A .gitignore inside build/ tries to re-include keep.txt
	if err := os.MkdirAll(filepath.Join(root, "build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "build", ".gitignore"), []byte("!keep.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "build", "keep.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// build/ is ignored at root level
	if !f.Ignored("build", true) {
		t.Error("build must be ignored by root .gitignore")
	}
	// build/keep.txt stays excluded because build/.gitignore was never read
	if !f.Ignored("build/keep.txt", false) {
		t.Error("build/keep.txt must stay excluded")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["build/keep.txt"]; ok {
		t.Error("build/keep.txt must not be scanned")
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

// newTestFilter builds a default Filter for root with the dest store under it.
func newTestFilter(t *testing.T, root string) *Filter {
	t.Helper()
	cfg := DefaultConfig(root)
	cfg.DestAbs = filepath.Join(root, ".velo")
	f, err := BuildFilter(root, cfg.DestAbs, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// writeTestFile writes content to root/rel, creating parent directories.
func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// MayMatchUnder must compare segments left to right: a "**" only opens the
// directory it actually reaches, not every directory because "**" appears
// somewhere in the pattern.
func TestMayMatchUnderSegmentwise(t *testing.T) {
	cases := []struct {
		pattern string
		dir     string
		want    bool
	}{
		// !web/**/x may open web/..., never .git or build.
		{"!web/**/x", ".git", false},
		{"!web/**/x", "build", false},
		{"!web/**/x", "x", false},
		{"!web/**/x", "web", true},
		{"!web/**/x", "web/foo", true},
		{"!web/**/x", "web/foo/bar", true},
		// A literal prefix stops at the first mismatching segment.
		{"web/dist/.gitkeep", "web", true},
		{"web/dist/.gitkeep", "web/dist", true},
		{"web/dist/.gitkeep", "web/a", false},
		{"web/dist/.gitkeep", "web/dist/.gitkeep", false},
		{"web/dist/.gitkeep", "web/dist/x", false},
		// A pattern that ends at the directory cannot match strictly under it.
		{"web/x", "web/x", false},
		{"web/x", "web/x/y", false},
		{"web/x", "web/y", false},
		// A leading "**" may reach anywhere; a trailing one covers all below.
		{"**/x", ".git", true},
		{"**/x", "a/b", true},
		{"web/**", "web/a", true},
		{"web/**", "x", false},
		// Glob segments match as globs.
		{"web/a*/b", "web/ab", true},
		{"web/a*/b", "web/zz", false},
	}
	for _, c := range cases {
		p, err := ParsePattern(c.pattern)
		if err != nil || p == nil {
			t.Fatalf("ParsePattern(%q): %v", c.pattern, err)
		}
		if got := p.MayMatchUnder(c.dir); got != c.want {
			t.Errorf("ParsePattern(%q).MayMatchUnder(%q) = %v, want %v", c.pattern, c.dir, got, c.want)
		}
	}
}

// A root negation with "**" in the middle must not force descent into
// default-ignored folders; it still descends into the folder it can reach.
func TestMayDescendRootDoubleStarNegation(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, ".gitignore", "!web/**/x\n")
	f := newTestFilter(t, root)
	cases := []struct {
		dir  string
		want bool
	}{
		{".git", false},
		{"build", false},
		{"web/foo", true},
	}
	for _, c := range cases {
		if got := f.MayDescend(c.dir); got != c.want {
			t.Errorf("MayDescend(%q) = %v, want %v", c.dir, got, c.want)
		}
	}
}

// Git anchors a nested pattern when a "/" appears at the beginning or middle
// of it; a trailing "/" does not count. Anchored patterns match only directly
// under the .gitignore's directory.
func TestNestedGitignoreAnchoring(t *testing.T) {
	cases := []struct {
		name      string
		gitignore string // contents of web/.gitignore
		path      string
		isDir     bool
		want      bool // ignored
	}{
		// "!dist/.gitkeep" anchors to web/: it re-includes web/dist/.gitkeep only.
		{"middle slash negation, direct", "!dist/.gitkeep\n", "web/dist/.gitkeep", false, false},
		{"middle slash negation, nested", "!dist/.gitkeep\n", "web/a/dist/.gitkeep", false, true},
		// "src/app/" anchors to web/ even with its trailing slash.
		{"middle slash ignore, direct", "src/app/\n", "web/src/app", true, true},
		{"middle slash ignore, nested", "src/app/\n", "web/x/src/app", true, false},
		// "logs/" has only a trailing slash, so it stays unanchored.
		{"trailing slash only, nested", "logs/\n", "web/x/logs", true, true},
		// A leading slash anchors, as before.
		{"leading slash, direct", "/top\n", "web/top", false, true},
		{"leading slash, nested", "/top\n", "web/x/top", false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, root, "web/.gitignore", c.gitignore)
			f := newTestFilter(t, root)
			if got := f.Ignored(c.path, c.isDir); got != c.want {
				t.Errorf("Ignored(%q, isDir=%v) = %v, want %v", c.path, c.isDir, got, c.want)
			}
		})
	}
}

// A loose nested negation (no slash) is scoped to its directory but must not
// make MayDescend walk an ignored folder: git never re-includes beneath one.
func TestMayDescendLooseNestedNegationDoesNotForceDescent(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "ios/.gitignore", "*.pbxuser\n!default.pbxuser\n")
	writeTestFile(t, root, "ios/default.pbxuser", "x\n")
	writeTestFile(t, root, "ios/x.pbxuser", "x\n")
	writeTestFile(t, root, "ios/node_modules/default.pbxuser", "x\n")
	f := newTestFilter(t, root)
	if f.MayDescend("ios/node_modules") {
		t.Error("MayDescend(ios/node_modules) must be false: a loose nested negation must not force descent")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["ios/default.pbxuser"]; !ok {
		t.Error("ios/default.pbxuser must be scanned (re-included by nested negation)")
	}
	for _, rel := range []string{"ios/x.pbxuser", "ios/node_modules/default.pbxuser"} {
		if _, ok := got[rel]; ok {
			t.Errorf("%s must not be scanned", rel)
		}
	}
}

// An anchored nested negation descends only toward the folder it can reach:
// "!dist/.gitkeep" in web/.gitignore descends into web/dist, not web/a/dist,
// and the file it re-includes is scanned.
func TestNestedGitignoreAnchoredNegationDescent(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "web/.gitignore", "!dist/.gitkeep\n")
	writeTestFile(t, root, "web/dist/.gitkeep", "x\n")
	writeTestFile(t, root, "web/dist/assets/app.js", "x\n")
	writeTestFile(t, root, "web/a/dist/.gitkeep", "x\n")
	f := newTestFilter(t, root)
	if !f.MayDescend("web/dist") {
		t.Error("MayDescend(web/dist) must be true: !dist/.gitkeep can match beneath it")
	}
	for _, dir := range []string{"web/a/dist", "web/dist/assets"} {
		if f.MayDescend(dir) {
			t.Errorf("MayDescend(%q) must be false: !dist/.gitkeep cannot match beneath it", dir)
		}
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["web/dist/.gitkeep"]; !ok {
		t.Error("web/dist/.gitkeep must be scanned (re-included by nested negation)")
	}
	for _, rel := range []string{"web/a/dist/.gitkeep", "web/dist/assets/app.js"} {
		if _, ok := got[rel]; ok {
			t.Errorf("%s must not be scanned", rel)
		}
	}
}

// A nested directory named "#notes" is a literal directory name, not a
// comment. Its .gitignore lines must be scoped under it without spurious
// warnings, and the directory name must not be glob-interpreted.
func TestNestedGitignoreLiteralDirName(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "#notes/.gitignore", "*.log\n")
	writeTestFile(t, root, "#notes/app.log", "x\n")
	writeTestFile(t, root, "app.log", "x\n")
	f := newTestFilter(t, root)
	for _, w := range f.Warnings {
		if strings.Contains(w, "#notes") {
			t.Errorf("unexpected warning naming #notes: %q", w)
		}
	}
	if !f.Ignored("#notes/app.log", false) {
		t.Error("#notes/app.log must be ignored by nested *.log")
	}
	if f.Ignored("app.log", false) {
		t.Error("root app.log must not be ignored by nested #notes/.gitignore")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["#notes/app.log"]; ok {
		t.Error("#notes/app.log must not be scanned")
	}
	if _, ok := got["app.log"]; !ok {
		t.Error("root app.log must be scanned")
	}
}

// A directory named "[id]" contains glob characters but must match itself
// literally, not "i/" or "d/".
func TestNestedGitignoreGlobDirNameLiteral(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "[id]/.gitignore", "*.log\n")
	writeTestFile(t, root, "[id]/app.log", "x\n")
	writeTestFile(t, root, "i/app.log", "x\n")
	writeTestFile(t, root, "d/app.log", "x\n")
	f := newTestFilter(t, root)
	for _, w := range f.Warnings {
		t.Errorf("unexpected warning: %q", w)
	}
	if !f.Ignored("[id]/app.log", false) {
		t.Error("[id]/app.log must be ignored by nested *.log")
	}
	if f.Ignored("i/app.log", false) {
		t.Error("i/app.log must not be ignored by [id]/.gitignore")
	}
	if f.Ignored("d/app.log", false) {
		t.Error("d/app.log must not be ignored by [id]/.gitignore")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["[id]/app.log"]; ok {
		t.Error("[id]/app.log must not be scanned")
	}
	if _, ok := got["i/app.log"]; !ok {
		t.Error("i/app.log must be scanned")
	}
	if _, ok := got["d/app.log"]; !ok {
		t.Error("d/app.log must be scanned")
	}
}

// An unanchored nested negation ("!foo") is Loose: it must not force descent
// into directories based on name matching alone. It still re-includes matching
// files at any depth under its directory when they are reached.
func TestNestedGitignoreUnanchoredNegationIsLoose(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "web/.gitignore", "!keep.txt\n")
	writeTestFile(t, root, "web/keep.txt", "x\n")
	writeTestFile(t, root, "web/dist/keep.txt", "x\n")
	f := newTestFilter(t, root)
	if f.MayDescend("web/dist") {
		t.Error("MayDescend(web/dist) must be false: unanchored !keep.txt does not descend")
	}
	if f.Ignored("web/keep.txt", false) {
		t.Error("web/keep.txt must be re-included by nested !keep.txt")
	}
	if f.Ignored("web/dist/keep.txt", false) {
		t.Error("web/dist/keep.txt must be re-included by nested !keep.txt at any depth")
	}
}

// A nested negation starting with "**" ("!**/foo") is Loose like an unanchored
// pattern: it matches a basename at any depth but must not force descent.
func TestNestedGitignoreStarStarNegationIsLoose(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "web/.gitignore", "!**/keep.txt\n")
	writeTestFile(t, root, "web/keep.txt", "x\n")
	writeTestFile(t, root, "web/dist/keep.txt", "x\n")
	f := newTestFilter(t, root)
	if f.MayDescend("web/dist") {
		t.Error("MayDescend(web/dist) must be false: nested !**/keep.txt is Loose and does not force descent")
	}
	if f.Ignored("web/dist/keep.txt", false) {
		t.Error("web/dist/keep.txt must be re-included by nested !**/keep.txt")
	}
}

// A bare nested "**" must not match the directory itself, only paths below it.
// With "**" followed by "!keep.txt", web is not ignored and web/keep.txt is
// scanned. web/deep/keep.txt is not scanned: web/deep is ignored by "**" and
// the unanchored "!keep.txt" cannot force descent into an ignored directory.
func TestNestedGitignoreStarStarMatchesNotSelf(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "web/.gitignore", "**\n!keep.txt\n")
	writeTestFile(t, root, "web/keep.txt", "x\n")
	writeTestFile(t, root, "web/deep/keep.txt", "x\n")
	f := newTestFilter(t, root)
	// web itself must not be ignored by bare "**"
	if f.Ignored("web", true) {
		t.Error("web must not be ignored by nested bare **")
	}
	// web is walked into; !keep.txt re-includes web/keep.txt
	if f.Ignored("web/keep.txt", false) {
		t.Error("web/keep.txt must be re-included by nested !keep.txt")
	}
	// web/deep is ignored by "**"; unanchored !keep.txt cannot descend into it
	if f.MayDescend("web/deep") {
		t.Error("MayDescend(web/deep) must be false: unanchored negation does not descend into ignored dir")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["web/keep.txt"]; !ok {
		t.Error("web/keep.txt must be scanned")
	}
	if _, ok := got["web/deep/keep.txt"]; ok {
		t.Error("web/deep/keep.txt must not be scanned")
	}
}

// A nested "!**/dist/.gitkeep" is not Loose: it descends into subdirectories
// and re-includes dist/.gitkeep at any depth under web.
func TestNestedGitignoreStarStarDistGitkeepDescends(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "web/.gitignore", "!**/dist/.gitkeep\n")
	writeTestFile(t, root, "web/dist/.gitkeep", "x\n")
	writeTestFile(t, root, "web/a/dist/.gitkeep", "x\n")
	f := newTestFilter(t, root)
	if f.Ignored("web/dist/.gitkeep", false) {
		t.Error("web/dist/.gitkeep must be re-included by nested !**/dist/.gitkeep")
	}
	if f.Ignored("web/a/dist/.gitkeep", false) {
		t.Error("web/a/dist/.gitkeep must be re-included by nested !**/dist/.gitkeep")
	}
	got, _, err := Scan(root, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["web/dist/.gitkeep"]; !ok {
		t.Error("web/dist/.gitkeep must be scanned")
	}
	if _, ok := got["web/a/dist/.gitkeep"]; !ok {
		t.Error("web/a/dist/.gitkeep must be scanned")
	}
}

// A user-written anchored nested negation must still descend into the folder
// it can reach, and must not descend into unrelated ignored folders.
func TestMayDescendNestedAnchoredNegationStillDescends(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "ios/.gitignore", "c/\na/\n!a/**/b\n")
	f := newTestFilter(t, root)
	if !f.MayDescend("ios/a") {
		t.Error("MayDescend(ios/a) must be true: nested !a/**/b can match beneath it")
	}
	if f.MayDescend("ios/c") {
		t.Error("MayDescend(ios/c) must be false: nested !a/**/b cannot match beneath ios/c")
	}
}

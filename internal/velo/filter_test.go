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

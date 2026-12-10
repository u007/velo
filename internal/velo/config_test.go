package velo

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseDuration(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"12s", 12 * time.Second},
		{"7d", 7 * 24 * time.Hour},
		{"2w", 14 * 24 * time.Hour},
		{"30m", 30 * time.Minute},
		{"1h30m", 90 * time.Minute},
		{"0", 0},
	}
	for _, c := range cases {
		got, err := ParseDuration(c.in)
		if err != nil {
			t.Fatalf("ParseDuration(%q): %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("ParseDuration(%q) = %s, want %s", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"", "seven days", "12x", "d"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Errorf("ParseDuration(%q) should fail", bad)
		}
	}
}

func TestParseSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"20MB", 20 << 20},
		{"20MiB", 20 << 20},
		{"1KB", 1 << 10},
		{"0", 0},
		{"1024", 1024},
		{"1.5MB", 1572864},
	}
	for _, c := range cases {
		got, err := ParseSize(c.in)
		if err != nil {
			t.Fatalf("ParseSize(%q): %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("ParseSize(%q) = %d, want %d", c.in, got, c.want)
		}
	}
	if _, err := ParseSize("20XB"); err == nil {
		t.Error("ParseSize should reject unknown units")
	}
}

func TestSplitListQuotingAndEscaping(t *testing.T) {
	got := SplitList(`a,b,"c, d",e\,f,"g\"h"`)
	want := []string{"a", "b", "c, d", "e,f", `g"h`}
	if len(got) != len(want) {
		t.Fatalf("SplitList = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("SplitList[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	// A bare backslash-space is not an escape; the space stays literal.
	if got := SplitList(`x\ y`); len(got) != 1 || got[0] != `x\ y` {
		t.Errorf(`SplitList("x\\ y") = %#v, want ["x\\ y"]`, got)
	}
}

func TestLoadConfigPrecedence(t *testing.T) {
	root := t.TempDir()
	conf := filepath.Join(root, ConfigFileName)
	content := "interval = 30s\nretention = 0\nworkers = 3\nmaxSize = 1MB\nignoreBinary = false\nignore = a,b\ndest = .backup\n"
	if err := writeFileForTest(conf, content); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(root, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Interval != 30*time.Second || cfg.Retention != 0 || cfg.Workers != 3 || cfg.MaxSize != 1<<20 || cfg.IgnoreBinary {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if cfg.DestAbs != filepath.Join(root, ".backup") {
		t.Errorf("DestAbs = %s", cfg.DestAbs)
	}
	// CLI overrides beat the file.
	w := 5
	nb := true
	cfg2, err := LoadConfig(root, Overrides{Interval: "5s", Workers: &w, IgnoreBinary: &nb})
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Interval != 5*time.Second || cfg2.Workers != 5 || !cfg2.IgnoreBinary {
		t.Errorf("CLI overrides not applied: %+v", cfg2)
	}
}

func TestLoadConfigRejectsBadDest(t *testing.T) {
	root := t.TempDir()
	if _, err := LoadConfig(root, Overrides{Dest: "."}); err == nil {
		t.Error("dest resolving to the root must be rejected")
	}
	if _, err := LoadConfig(root, Overrides{Dest: ".."}); err == nil {
		t.Error("dest that is a parent of the root must be rejected")
	}
	if err := writeFileForTest(filepath.Join(root, ConfigFileName), "bogusKey = 1\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(root, Overrides{}); err == nil {
		t.Error("unknown config key must fail loudly")
	}
}

func writeFileForTest(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644)
}

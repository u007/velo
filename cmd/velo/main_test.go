package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"velo/skills"
)

func TestParseYes(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{"y\n", true},
		{"Y\n", true},
		{"yes\n", true},
		{" YES \n", true},
		{"n\n", false},
		{"no\n", false},
		{"\n", false},
		{"garbage\n", false},
		{"yeah\n", false},
	}
	for _, c := range cases {
		if got := parseYes(c.line); got != c.want {
			t.Errorf("parseYes(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

func TestAskOverwriteAccepts(t *testing.T) {
	for _, answer := range []string{"y\n", "YES\n", " yes \n"} {
		var out bytes.Buffer
		ok, err := askOverwrite("src/a.txt", strings.NewReader(answer), &out)
		if err != nil {
			t.Fatalf("answer %q: %v", answer, err)
		}
		if !ok {
			t.Errorf("answer %q should be accepted", answer)
		}
		if !strings.Contains(out.String(), "src/a.txt") || !strings.Contains(out.String(), "[y/N]") {
			t.Errorf("prompt text = %q", out.String())
		}
	}
}

func TestAskOverwriteDeclines(t *testing.T) {
	for _, answer := range []string{"n\n", "\n", "no\n", "garbage\n"} {
		var out bytes.Buffer
		ok, err := askOverwrite("a.txt", strings.NewReader(answer), &out)
		if err != nil {
			t.Fatalf("answer %q: %v", answer, err)
		}
		if ok {
			t.Errorf("answer %q must decline", answer)
		}
	}
}

func TestAskOverwriteReadError(t *testing.T) {
	if _, err := askOverwrite("a.txt", strings.NewReader(""), io.Discard); err == nil {
		t.Fatal("EOF without an answer must return an error")
	}
}

func TestVerifyFlagParsed(t *testing.T) {
	p, err := parseArgs([]string{"push", "remote:path", "--verify"})
	if err != nil {
		t.Fatal(err)
	}
	if !p.bools["verify"] {
		t.Fatal("--verify did not set the verify flag")
	}
}

// shellRclone writes a fake rclone script that logs its arguments and exits
// with the given status.
func shellRclone(t *testing.T, exit int, argsPath string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "rclone")
	body := "#!/bin/sh\n"
	if argsPath != "" {
		body += "printf '%s\\n' \"$@\" > \"" + argsPath + "\"\n"
	}
	body += "exit " + strconv.Itoa(exit) + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func TestRcloneCheckRunsOneWay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rclone is a POSIX shell script")
	}
	argsPath := filepath.Join(t.TempDir(), "args")
	bin := shellRclone(t, 0, argsPath)
	var out, errOut bytes.Buffer
	if err := rcloneCheck(bin, "/local", "remote:b", &out, &errOut); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "check\n--one-way\n--exclude\n.lock\n--exclude\n.write.lock\n--exclude\ndaemon.pid\n--exclude\ndaemon.log\n/local\nremote:b\n"
	if string(got) != want {
		t.Fatalf("rclone args = %q, want %q", got, want)
	}
}

func TestRcloneCheckFailureIsLoud(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rclone is a POSIX shell script")
	}
	bin := shellRclone(t, 3, "")
	err := rcloneCheck(bin, "/local", "remote:b", io.Discard, io.Discard)
	if err == nil {
		t.Fatal("a failing rclone check must return an error")
	}
	if !strings.Contains(err.Error(), "rclone check /local -> remote:b failed") {
		t.Fatalf("error = %v", err)
	}
}

func TestInstallSkillWritesEmbeddedSkill(t *testing.T) {
	home := t.TempDir()
	path, err := installSkill(home)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".claude", "skills", "velo", "SKILL.md"); path != want {
		t.Fatalf("path = %s, want %s", path, want)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, skills.Velo) || !bytes.HasPrefix(got, []byte("---\nname: velo")) {
		t.Errorf("installed skill does not match the embedded velo skill")
	}
}

func TestAddStoreToGitignore(t *testing.T) {
	root := t.TempDir()
	gi := filepath.Join(root, ".gitignore")
	if err := os.WriteFile(gi, []byte("node_modules"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, ".velo")
	for i := 0; i < 2; i++ {
		if _, err := addStoreToGitignore(root, dest); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(gi)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "node_modules\n/.velo/\n" {
		t.Errorf(".gitignore = %q", got)
	}
	// A store outside the root leaves .gitignore alone.
	if _, err := addStoreToGitignore(root, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(gi); !bytes.Equal(again, got) {
		t.Errorf("outside store changed .gitignore to %q", again)
	}
}

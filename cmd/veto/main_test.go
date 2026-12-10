package main

import (
	"bytes"
	"io"
	"strings"
	"testing"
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

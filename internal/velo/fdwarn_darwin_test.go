//go:build darwin

package velo

import (
	"strings"
	"testing"
)

// TestFDWarnDarwinRaiseAdvice: the advice doubles the knob, never exceeds
// kern.maxfiles, and names kern.maxfiles first when the per-process knob is
// already at the system ceiling (raising it alone would be a no-op).
func TestFDWarnDarwinRaiseAdvice(t *testing.T) {
	if got := darwinRaiseAdviceText("kern.maxfilesperproc", 128, 10000); got != "raise kern.maxfilesperproc (now 128): sudo sysctl -w kern.maxfilesperproc=256" {
		t.Errorf("normal per-process advice = %q", got)
	}
	if got := darwinRaiseAdviceText("kern.maxfiles", 10, 0); got != "raise kern.maxfiles (now 10): sudo sysctl -w kern.maxfiles=20" {
		t.Errorf("system advice = %q", got)
	}
	got := darwinRaiseAdviceText("kern.maxfilesperproc", 100, 100)
	if !strings.Contains(got, "raise kern.maxfiles first") || strings.Contains(got, "maxfilesperproc=100") {
		t.Errorf("at the system ceiling, advice = %q, want kern.maxfiles first and no no-op value", got)
	}
	if got := darwinRaiseAdviceText("kern.maxfilesperproc", 0, 0); !strings.Contains(got, "<higher value>") {
		t.Errorf("unknown value advice = %q", got)
	}
}

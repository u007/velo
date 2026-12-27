//go:build !darwin && !linux

package velo

// handleGauges is unsupported here: the ceilings are unknown, so no warning is
// ever logged on this platform.
func handleGauges(int) []handleGauge { return nil }

// watchLimitKnob has no platform setting to name here.
func watchLimitKnob(err error) string { return "" }

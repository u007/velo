package main

import (
	"io"
	"os"
	"testing"
	"time"
)

// TestInstallStopHandlerGracefulThenForced proves the first interrupt only
// asks the watch loops to stop, and the second exits immediately.
func TestInstallStopHandlerGracefulThenForced(t *testing.T) {
	sig := make(chan os.Signal, 2)
	stop := make(chan struct{})
	exits := make(chan int, 1)
	installStopHandler(sig, stop, io.Discard, func(code int) { exits <- code })

	sig <- os.Interrupt
	select {
	case <-stop:
	case <-time.After(2 * time.Second):
		t.Fatal("first signal did not request a graceful stop")
	}
	select {
	case code := <-exits:
		t.Fatalf("first signal must not exit, exited with %d", code)
	case <-time.After(100 * time.Millisecond):
	}

	sig <- os.Interrupt
	select {
	case code := <-exits:
		if code != 130 {
			t.Fatalf("forced exit code = %d, want 130", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second signal did not force an exit")
	}
}

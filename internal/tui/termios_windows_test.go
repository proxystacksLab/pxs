//go:build windows

package tui

import (
	"os"
	"testing"
)

var _ os.Signal = windowsResizeSignal{}

func TestWindowsTermiosCompileSurface(t *testing.T) {
	if IsTTY(-1) {
		t.Fatal("invalid handle must not be reported as a TTY")
	}
	if cols, rows := TermSize(-1); cols != 100 || rows != 30 {
		t.Fatalf("invalid handle should use fallback size, got %dx%d", cols, rows)
	}
	if got := TermWidth(-1); got != 100 {
		t.Fatalf("invalid handle should use fallback width, got %d", got)
	}
	if restore, err := MakeRaw(-1); err == nil {
		if restore != nil {
			restore()
		}
		t.Fatal("MakeRaw unexpectedly succeeded for invalid handle")
	}

	ch := make(chan os.Signal, 1)
	stop := NotifyResize(ch)
	stop()
	stop()
}

//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !windows

package tui

import (
	"errors"
	"os"
)

func IsTTY(_ int) bool { return false }

func MakeRaw(_ int) (func(), error) {
	return nil, errors.New("raw mode unsupported on this platform")
}

func TermSize(_ int) (cols, rows int) { return 100, 30 }

func TermWidth(_ int) int { return 100 }

func NotifyResize(_ chan<- os.Signal) func() { return func() {} }

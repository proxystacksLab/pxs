//go:build windows

package tui

import (
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	stdInputHandle  = ^uint32(9)  // -10
	stdOutputHandle = ^uint32(10) // -11
	stdErrorHandle  = ^uint32(11) // -12

	enableEchoInput             = 0x0004
	enableLineInput             = 0x0002
	enableProcessedInput        = 0x0001
	enableVirtualTerminalInput  = 0x0200
	enableProcessedOutput       = 0x0001
	enableVirtualTerminalOutput = 0x0004
)

var (
	kernel32DLL                    = syscall.NewLazyDLL("kernel32.dll")
	procGetStdHandle               = kernel32DLL.NewProc("GetStdHandle")
	procGetConsoleMode             = kernel32DLL.NewProc("GetConsoleMode")
	procSetConsoleMode             = kernel32DLL.NewProc("SetConsoleMode")
	procGetConsoleScreenBufferInfo = kernel32DLL.NewProc("GetConsoleScreenBufferInfo")
)

type coord struct {
	x int16
	y int16
}

type smallRect struct {
	left   int16
	top    int16
	right  int16
	bottom int16
}

type consoleScreenBufferInfo struct {
	size              coord
	cursorPosition    coord
	attributes        uint16
	window            smallRect
	maximumWindowSize coord
}

func stdConsoleHandle(which uint32) syscall.Handle {
	h, _, _ := procGetStdHandle.Call(uintptr(which))
	return syscall.Handle(h)
}

// consoleHandle accepts either the small standard fd numbers used by the rest
// of the TUI or the real Windows handle value returned by os.File.Fd().
func consoleHandle(fd int) syscall.Handle {
	switch fd {
	case 0:
		return stdConsoleHandle(stdInputHandle)
	case 1:
		return stdConsoleHandle(stdOutputHandle)
	case 2:
		return stdConsoleHandle(stdErrorHandle)
	default:
		return syscall.Handle(fd)
	}
}

func getConsoleMode(handle syscall.Handle) (uint32, error) {
	var mode uint32
	ok, _, err := procGetConsoleMode.Call(uintptr(handle), uintptr(unsafe.Pointer(&mode)))
	if ok == 0 {
		return 0, err
	}
	return mode, nil
}

func setConsoleMode(handle syscall.Handle, mode uint32) error {
	ok, _, err := procSetConsoleMode.Call(uintptr(handle), uintptr(mode))
	if ok == 0 {
		return err
	}
	return nil
}

// IsTTY checks whether file descriptor/handle fd refers to a Windows console.
func IsTTY(fd int) bool {
	_, err := getConsoleMode(consoleHandle(fd))
	return err == nil
}

// MakeRaw switches the console input handle to byte-at-a-time virtual-terminal
// input and enables virtual-terminal processing on stdout. The returned closure
// restores both original console modes.
func MakeRaw(fd int) (func(), error) {
	inputHandle := consoleHandle(fd)
	outputHandle := consoleHandle(1)

	origInputMode, err := getConsoleMode(inputHandle)
	if err != nil {
		return nil, fmt.Errorf("get input console mode: %w", err)
	}
	origOutputMode, err := getConsoleMode(outputHandle)
	if err != nil {
		return nil, fmt.Errorf("get output console mode: %w", err)
	}

	rawInputMode := origInputMode
	rawInputMode &^= enableEchoInput | enableLineInput | enableProcessedInput
	rawInputMode |= enableVirtualTerminalInput
	if err := setConsoleMode(inputHandle, rawInputMode); err != nil {
		return nil, fmt.Errorf("set input console mode: %w", err)
	}

	outputMode := origOutputMode | enableProcessedOutput | enableVirtualTerminalOutput
	if err := setConsoleMode(outputHandle, outputMode); err != nil {
		_ = setConsoleMode(inputHandle, origInputMode)
		return nil, fmt.Errorf("set output console mode: %w", err)
	}

	var once sync.Once
	restore := func() {
		once.Do(func() {
			_ = setConsoleMode(inputHandle, origInputMode)
			_ = setConsoleMode(outputHandle, origOutputMode)
		})
	}
	return restore, nil
}

// TermSize queries the console screen buffer's visible window size (defaulting to 100x30).
func TermSize(fd int) (cols, rows int) {
	var info consoleScreenBufferInfo
	ok, _, _ := procGetConsoleScreenBufferInfo.Call(uintptr(consoleHandle(fd)), uintptr(unsafe.Pointer(&info)))
	if ok == 0 {
		return 100, 30
	}
	cols = int(info.window.right-info.window.left) + 1
	rows = int(info.window.bottom-info.window.top) + 1
	if cols <= 0 {
		cols = 100
	}
	if rows <= 0 {
		rows = 30
	}
	return cols, rows
}

// TermWidth queries the visible console width (defaulting to 100).
func TermWidth(fd int) int {
	cols, _ := TermSize(fd)
	return cols
}

type windowsResizeSignal struct{}

func (windowsResizeSignal) String() string { return "window size changed" }
func (windowsResizeSignal) Signal()        {}

// NotifyResize polls the console size because Windows has no SIGWINCH equivalent.
func NotifyResize(ch chan<- os.Signal) func() {
	done := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		lastCols, lastRows := TermSize(1)
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				cols, rows := TermSize(1)
				if cols == lastCols && rows == lastRows {
					continue
				}
				lastCols, lastRows = cols, rows
				select {
				case ch <- windowsResizeSignal{}:
				default:
				}
			}
		}
	}()
	return func() {
		once.Do(func() { close(done) })
	}
}

//go:build linux

package tui

import (
	"os"
	"os/signal"
	"syscall"
	"unsafe"
)

const (
	ioctlReadTermios  = syscall.TCGETS
	ioctlWriteTermios = syscall.TCSETS
)

// IsTTY checks whether file descriptor fd refers to an interactive terminal.
func IsTTY(fd int) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ioctlReadTermios, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// MakeRaw puts terminal fd into raw character-at-a-time mode using pure Go stdlib syscalls
// and returns a restore closure that resets the original termios state.
func MakeRaw(fd int) (func(), error) {
	var orig syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ioctlReadTermios, uintptr(unsafe.Pointer(&orig)))
	if errno != 0 {
		return nil, errno
	}

	raw := orig
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	// Keep OPOST enabled so \n continues translating cleanly to \r\n on stdout!
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0

	_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ioctlWriteTermios, uintptr(unsafe.Pointer(&raw)))
	if errno != 0 {
		return nil, errno
	}

	restore := func() {
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ioctlWriteTermios, uintptr(unsafe.Pointer(&orig)))
	}
	return restore, nil
}

// TermSize queries current terminal column and row size via TIOCGWINSZ (defaulting to 100x30).
func TermSize(fd int) (cols, rows int) {
	type winsize struct {
		Row    uint16
		Col    uint16
		Xpixel uint16
		Ypixel uint16
	}
	var ws winsize
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws)))
	if errno != 0 {
		return 100, 30
	}
	cols = int(ws.Col)
	rows = int(ws.Row)
	if cols <= 0 {
		cols = 100
	}
	if rows <= 0 {
		rows = 30
	}
	return cols, rows
}

// TermWidth queries current terminal column width via TIOCGWINSZ (defaulting to 100).
func TermWidth(fd int) int {
	cols, _ := TermSize(fd)
	return cols
}

func NotifyResize(ch chan<- os.Signal) func() {
	signal.Notify(ch, syscall.SIGWINCH)
	return func() {
		signal.Stop(ch)
	}
}

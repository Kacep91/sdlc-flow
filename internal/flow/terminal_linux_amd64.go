//go:build linux && amd64

package flow

import (
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

func terminalSize(file *os.File) (int, bool) {
	var size struct{ row, col, xpixel, ypixel uint16 }
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&size)))
	runtime.KeepAlive(file)
	if errno != 0 {
		return -1, false
	}
	return int(size.col), true
}

func inputReady(file *os.File, ms int) (bool, error) {
	const pollIn = 1
	pfd := struct {
		fd              int32
		events, revents int16
	}{fd: int32(file.Fd()), events: pollIn}
	n, _, errno := syscall.Syscall(syscall.SYS_POLL, uintptr(unsafe.Pointer(&pfd)), 1, uintptr(ms))
	runtime.KeepAlive(file)
	if errno == syscall.EINTR {
		return false, nil
	}
	if errno != 0 {
		return false, errno
	}
	return n > 0, nil
}

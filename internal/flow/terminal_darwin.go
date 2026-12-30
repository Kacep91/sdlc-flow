//go:build darwin && cgo

package flow

/*
#include <sys/ioctl.h>
#include <poll.h>

static int terminal_width(int fd) {
	struct winsize size;
	return ioctl(fd, TIOCGWINSZ, &size) == 0 ? size.ws_col : -1;
}
*/
import "C"

import (
	"errors"
	"os"
	"syscall"
)

func terminalSize(file *os.File) (int, bool) {
	width := int(C.terminal_width(C.int(file.Fd())))
	return width, width >= 0
}

func inputReady(file *os.File, ms int) (bool, error) {
	pfd := C.struct_pollfd{fd: C.int(file.Fd()), events: C.POLLIN}
	n, err := C.poll(&pfd, 1, C.int(ms))
	if n < 0 && !errors.Is(err, syscall.EINTR) {
		return false, err
	}
	return n > 0, nil
}

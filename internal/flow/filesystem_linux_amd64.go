//go:build linux && amd64

package flow

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	atSymlinkNoFollow = 0x100
	atRemoveDir       = 0x200
	sysRenameat2      = 316
	renameNoReplace   = 1
	renameExchange    = 2
)

func openAt(dir *os.File, name string, flags int, mode uint32) (*os.File, error) {
	fd, err := syscall.Openat(int(dir.Fd()), name, flags|syscall.O_CLOEXEC, mode)
	runtime.KeepAlive(dir)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

func mkdirAt(dir *os.File, name string, mode uint32) error {
	err := syscall.Mkdirat(int(dir.Fd()), name, mode)
	runtime.KeepAlive(dir)
	return err
}

func (d *runDirectory) exists(name string) (bool, error) {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return false, &os.PathError{Op: "fstatat", Path: name, Err: err}
	}
	var info syscall.Stat_t
	_, _, errno := syscall.Syscall6(syscall.SYS_NEWFSTATAT, d.dir.Fd(), uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&info)), atSymlinkNoFollow, 0, 0)
	runtime.KeepAlive(d.dir)
	switch errno {
	case 0:
		return true, nil
	case syscall.ENOENT:
		return false, nil
	default:
		return false, &os.PathError{Op: "fstatat", Path: name, Err: errno}
	}
}

func (d *runDirectory) unlink(name string) error {
	err := syscall.Unlinkat(int(d.dir.Fd()), name)
	runtime.KeepAlive(d.dir)
	if err != nil {
		return &os.PathError{Op: "unlinkat", Path: name, Err: err}
	}
	return nil
}

func (d *runDirectory) rmdir(name string) error {
	p, err := syscall.BytePtrFromString(name)
	if err == nil {
		_, _, errno := syscall.Syscall(syscall.SYS_UNLINKAT, d.dir.Fd(), uintptr(unsafe.Pointer(p)), atRemoveDir)
		runtime.KeepAlive(d.dir)
		if errno != 0 {
			err = errno
		}
	}
	if err != nil {
		return &os.PathError{Op: "unlinkat", Path: name, Err: err}
	}
	return nil
}

func (d *runDirectory) link(old, new string) error {
	err := d.moveAt(syscall.SYS_LINKAT, old, new, 0)
	if err != nil {
		return &os.LinkError{Op: "linkat", Old: old, New: new, Err: err}
	}
	return nil
}

func (d *runDirectory) rename(old, new string) error {
	fd := int(d.dir.Fd())
	err := syscall.Renameat(fd, old, fd, new)
	runtime.KeepAlive(d.dir)
	if err != nil {
		return &os.LinkError{Op: "renameat", Old: old, New: new, Err: err}
	}
	return nil
}

func (d *runDirectory) renameGuarded(old, new string, swap bool) error {
	flags := uintptr(renameNoReplace)
	if swap {
		flags = renameExchange
	}
	if err := d.moveAt(sysRenameat2, old, new, flags); err != nil {
		return &os.LinkError{Op: "renameat2", Old: old, New: new, Err: err}
	}
	return nil
}

func (d *runDirectory) moveAt(call uintptr, old, new string, flags uintptr) error {
	p, err := syscall.BytePtrFromString(old)
	if err != nil {
		return err
	}
	q, err := syscall.BytePtrFromString(new)
	if err != nil {
		return err
	}
	fd := d.dir.Fd()
	_, _, errno := syscall.Syscall6(call, fd, uintptr(unsafe.Pointer(p)), fd, uintptr(unsafe.Pointer(q)), flags, 0)
	runtime.KeepAlive(d.dir)
	if errno != 0 {
		return errno
	}
	return nil
}

func copyFileMetadata(*os.File, *os.File) error {
	return errors.New("applying patches is unsupported on Linux")
}

func changeTime(info os.FileInfo) syscall.Timespec {
	return info.Sys().(*syscall.Stat_t).Ctim
}

func folderCaseSensitivity(*os.File) (int, error) {
	return 0, errors.New("reading a plain folder is unsupported on Linux")
}

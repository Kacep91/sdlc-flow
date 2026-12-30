//go:build darwin && cgo

package flow

/*
#include <copyfile.h>
#include <fcntl.h>
#include <stdlib.h>
#include <stdio.h>
#include <unistd.h>
#include <sys/acl.h>
#include <sys/stat.h>

static int open_at(int dir, const char* path, int flags, mode_t mode) {
 return openat(dir, path, flags, mode);
}
static int exists_at(int dir, const char* path) {
 struct stat info;
 return fstatat(dir, path, &info, AT_SYMLINK_NOFOLLOW);
}
*/
import "C"

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

func openAt(dir *os.File, name string, flags int, mode uint32) (*os.File, error) {
	p := C.CString(name)
	defer C.free(unsafe.Pointer(p))
	fd, err := C.open_at(C.int(dir.Fd()), p, C.int(flags|syscall.O_CLOEXEC), C.mode_t(mode))
	if fd < 0 {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

func (d *runDirectory) exists(name string) (bool, error) {
	p := C.CString(name)
	defer C.free(unsafe.Pointer(p))
	n, err := C.exists_at(C.int(d.dir.Fd()), p)
	if n == 0 {
		return true, nil
	}
	if errors.Is(err, syscall.ENOENT) {
		return false, nil
	}
	return false, &os.PathError{Op: "fstatat", Path: name, Err: err}
}

func (d *runDirectory) unlink(name string) error {
	p := C.CString(name)
	defer C.free(unsafe.Pointer(p))
	if n, err := C.unlinkat(C.int(d.dir.Fd()), p, 0); n != 0 {
		return &os.PathError{Op: "unlinkat", Path: name, Err: err}
	}
	return nil
}

func (d *runDirectory) link(old, new string) error {
	p, q := C.CString(old), C.CString(new)
	defer C.free(unsafe.Pointer(p))
	defer C.free(unsafe.Pointer(q))
	fd := C.int(d.dir.Fd())
	if n, err := C.linkat(fd, p, fd, q, 0); n != 0 {
		return &os.LinkError{Op: "linkat", Old: old, New: new, Err: err}
	}
	return nil
}

func (d *runDirectory) rename(old, new string) error {
	p, q := C.CString(old), C.CString(new)
	defer C.free(unsafe.Pointer(p))
	defer C.free(unsafe.Pointer(q))
	fd := C.int(d.dir.Fd())
	if n, err := C.renameat(fd, p, fd, q); n != 0 {
		return &os.LinkError{Op: "renameat", Old: old, New: new, Err: err}
	}
	return nil
}

func (d *runDirectory) renameGuarded(old, new string, swap bool) error {
	p, q := C.CString(old), C.CString(new)
	defer C.free(unsafe.Pointer(p))
	defer C.free(unsafe.Pointer(q))
	fd, flags := C.int(d.dir.Fd()), C.uint(C.RENAME_EXCL)
	if swap {
		flags = C.RENAME_SWAP
	}
	if n, err := C.renameatx_np(fd, p, fd, q, flags); n != 0 {
		return &os.LinkError{Op: "renameatx_np", Old: old, New: new, Err: err}
	}
	return nil
}

func mkdirAt(dir *os.File, name string, mode uint32) error {
	p := C.CString(name)
	defer C.free(unsafe.Pointer(p))
	if n, err := C.mkdirat(C.int(dir.Fd()), p, C.mode_t(mode)); n != 0 {
		return err
	}
	return nil
}

func (d *runDirectory) rmdir(name string) error {
	p := C.CString(name)
	defer C.free(unsafe.Pointer(p))
	if n, err := C.unlinkat(C.int(d.dir.Fd()), p, C.AT_REMOVEDIR); n != 0 {
		return &os.PathError{Op: "unlinkat", Path: name, Err: err}
	}
	return nil
}

func copyFileMetadata(src, dst *os.File) error {
	from, to := C.int(src.Fd()), C.int(dst.Fd())
	// COPYFILE_ACL объединяет права исходника с унаследованными.
	// До записи данных заменяем ACL целиком, даже если у исходника его нет
	acl, err := C.acl_get_fd_np(from, C.ACL_TYPE_EXTENDED)
	if acl == nil && errors.Is(err, syscall.ENOENT) {
		acl, err = C.acl_init(0)
	}
	if acl == nil {
		return err
	}
	defer C.acl_free(unsafe.Pointer(acl))
	if n, err := C.acl_set_fd_np(to, acl, C.ACL_TYPE_EXTENDED); n != 0 {
		return &os.PathError{Op: "acl_set_fd_np", Path: dst.Name(), Err: err}
	}
	if n, err := C.fcopyfile(from, to, nil, C.COPYFILE_STAT|C.COPYFILE_XATTR); n != 0 {
		return &os.PathError{Op: "fcopyfile", Path: src.Name(), Err: err}
	}
	return nil
}

func changeTime(info os.FileInfo) syscall.Timespec {
	return info.Sys().(*syscall.Stat_t).Ctimespec
}

func folderCaseSensitivity(dir *os.File) (int, error) {
	return syscall.Fpathconf(int(dir.Fd()), C._PC_CASE_SENSITIVE)
}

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
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
	"unsafe"
)

const caseSensitiveVolume = C._PC_CASE_SENSITIVE
const dirFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC

func openAt(dir *os.File, name string, flags int, mode uint32) (*os.File, error) {
	p := C.CString(name)
	defer C.free(unsafe.Pointer(p))
	fd, err := C.open_at(C.int(dir.Fd()), p, C.int(flags|syscall.O_CLOEXEC), C.mode_t(mode))
	if fd < 0 {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

func openDirectory(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || !utf8.ValidString(path) || strings.ContainsRune(path, 0) {
		return nil, errors.New("invalid absolute directory path")
	}
	fd, err := syscall.Open("/", dirFlags, 0)
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(fd), "/")
	for _, part := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			dir.Close()
			return nil, errors.New("parent traversal in directory path")
		}
		next, err := openAt(dir, part, dirFlags, 0)
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

func openPrivate(path string) (*os.File, error) {
	dir, err := openDirectory(path)
	if err != nil {
		return nil, err
	}
	var info syscall.Stat_t
	if err = syscall.Fstat(int(dir.Fd()), &info); err == nil && (int(info.Uid) != os.Geteuid() || info.Mode&07777 != 0700) {
		err = errors.New("out must be owned and mode 0700")
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func createOut(path string) error {
	parent, err := openDirectory(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer parent.Close()
	p := C.CString(filepath.Base(path))
	defer C.free(unsafe.Pointer(p))
	if n, err := C.mkdirat(C.int(parent.Fd()), p, 0700); n != 0 {
		return &os.PathError{Op: "mkdirat", Path: path, Err: err}
	}
	return parent.Sync()
}

func syncDirectory(path string) error {
	dir, err := openDirectory(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func readLimited(reader io.Reader, limit int, label string) ([]byte, error) {
	n := int64(limit)
	if n < 1<<63-1 {
		n++
	}
	b, err := io.ReadAll(io.LimitReader(reader, n))
	if err == nil && len(b) > limit {
		err = fmt.Errorf("file limit exceeded: %s", pythonRepr(label))
	}
	return b, err
}

func readBytes(path string, limit int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readLimited(f, limit, filepath.Base(path))
}

func readAmendmentFile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("amendment input path must be absolute")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("amendment input must be a regular file")
	}
	return readLimited(f, 4096, "amendment input")
}

func syncWrite(f *os.File, data []byte) error {
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}

func writeDurable(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return err
	}
	err = errors.Join(syncWrite(f, data), f.Close())
	if err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

type runDirectory struct {
	dir               *os.File
	journalIncomplete bool
}

func (d *runDirectory) file(name string, flags int) (*os.File, error) {
	return d.openFile(name, flags, 0600)
}

func (d *runDirectory) openFile(name string, flags int, mode uint32) (*os.File, error) {
	f, err := openAt(d.dir, name, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, mode)
	if err != nil {
		return nil, err
	}
	var info syscall.Stat_t
	if err = syscall.Fstat(int(f.Fd()), &info); err == nil && (info.Mode&syscall.S_IFMT != syscall.S_IFREG || int(info.Uid) != os.Geteuid() || info.Nlink != 1) {
		err = fmt.Errorf("invalid run file: %s", name)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (d *runDirectory) writeNew(name string, mode uint32, data []byte) error {
	f, err := d.openFile(name, createFile, mode)
	if err != nil {
		return err
	}
	return errors.Join(syncWrite(f, data), f.Close())
}

func (d *runDirectory) writeArtifact(name string, data []byte) error {
	if err := d.writeNew(name, 0666, data); err != nil {
		return err
	}
	return d.sync()
}

func (d *runDirectory) sync() error { return d.dir.Sync() }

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

func (d *runDirectory) mkdir(name string) error {
	p := C.CString(name)
	defer C.free(unsafe.Pointer(p))
	if n, err := C.mkdirat(C.int(d.dir.Fd()), p, 0755); n != 0 {
		return &os.PathError{Op: "mkdirat", Path: name, Err: err}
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

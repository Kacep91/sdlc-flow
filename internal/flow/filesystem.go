package flow

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
)

const dirFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC

func openDirectory(path string) (*os.File, error) {
	return walkDirectory(path, nil)
}

func walkDirectory(path string, check func(*os.File) error) (*os.File, error) {
	if !filepath.IsAbs(path) || !utf8.ValidString(path) || strings.ContainsRune(path, 0) {
		return nil, errors.New("invalid absolute directory path")
	}
	fd, err := syscall.Open("/", dirFlags, 0)
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(fd), "/")
	if check != nil {
		if err := check(dir); err != nil {
			dir.Close()
			return nil, err
		}
	}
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
		if check != nil {
			if err = check(dir); err != nil {
				dir.Close()
				return nil, err
			}
		}
	}
	return dir, nil
}

func openPrivate(path string) (*os.File, error) {
	dir, err := openStorageDirectory(path)
	if err != nil {
		return nil, err
	}
	if err = requirePrivate(dir); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func requirePrivate(dir *os.File) error {
	var info syscall.Stat_t
	if err := syscall.Fstat(int(dir.Fd()), &info); err != nil {
		return err
	}
	if int(info.Uid) != os.Geteuid() || info.Mode&07777 != 0700 {
		return errors.New("out must be owned and mode 0700")
	}
	return nil
}

func openStorageDirectory(path string) (*os.File, error) {
	if !linuxPatchOnly {
		return openDirectory(path)
	}
	return walkDirectory(path, func(dir *os.File) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(int(dir.Fd()), &st); err != nil {
			return err
		}
		// В /tmp и /var/tmp sticky bit не дает другим пользователям подменить наш каталог
		if st.Uid != 0 && int(st.Uid) != os.Geteuid() || st.Mode&0022 != 0 && st.Mode&01000 == 0 {
			return os.ErrPermission
		}
		return nil
	})
}

var errOutChanged = errors.New("output directory changed")

func verifyStorageDirectory(path string, pinned *os.File) error {
	dir, err := openStorageDirectory(path)
	if err != nil {
		return errOutChanged
	}
	defer dir.Close()
	current, err := dir.Stat()
	old, oldErr := pinned.Stat()
	if err != nil || oldErr != nil || !os.SameFile(current, old) {
		return errOutChanged
	}
	return nil
}

func createOut(path string) error {
	parent, err := openStorageDirectory(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer parent.Close()
	return createOutAt(parent, path)
}

func createOutAt(parent *os.File, path string) error {
	if err := mkdirAt(parent, filepath.Base(path), 0700); err != nil {
		return &os.PathError{Op: "mkdirat", Path: path, Err: err}
	}
	return parent.Sync()
}

func createRunOut(path string, parent *os.File) (*os.File, error) {
	if parent == nil {
		if err := createOut(path); err != nil {
			return nil, err
		}
		return openPrivate(path)
	}
	if err := verifyStorageDirectory(filepath.Dir(path), parent); err != nil {
		return nil, err
	}
	if err := createOutAt(parent, path); err != nil {
		return nil, err
	}
	dir, err := openAt(parent, filepath.Base(path), dirFlags, 0)
	if err != nil {
		return nil, err
	}
	if err = requirePrivate(dir); err == nil {
		err = verifyStorageDirectory(path, dir)
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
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

func (d *runDirectory) mkdir(name string) error {
	if err := mkdirAt(d.dir, name, 0755); err != nil {
		return &os.PathError{Op: "mkdirat", Path: name, Err: err}
	}
	return nil
}

package flow

import (
	"bytes"
	"crypto/rand"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
)

var errApplyPartial = errors.New("project rollback incomplete")

type projectFile struct {
	path, temp    string
	before, after projectVersion
	dir           *runDirectory
	installed     bool
}

type projectVersion struct {
	sourceFile
	info os.FileInfo
}

func sameAccess(a, b os.FileInfo) bool {
	x, y := a.Sys().(*syscall.Stat_t), b.Sys().(*syscall.Stat_t)
	return a.Mode() == b.Mode() && x.Uid == y.Uid && x.Gid == y.Gid
}

func changeTime(info os.FileInfo) syscall.Timespec {
	return info.Sys().(*syscall.Stat_t).Ctimespec
}

// Из прав в снимок Git попадает только бит исполнения. При открытии запоминаем
// ID и права файла. Переименование меняет ctime, но сохраняет mtime
func (v *projectVersion) verify(f *os.File, renamed bool) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !singleLink(info) || info.Mode()&0100 != v.mode&0100 || info.Size() != int64(len(v.data)) {
		return errSourceChanged
	}
	if old := v.info; old != nil && (!os.SameFile(info, old) || !sameAccess(info, old) ||
		!info.ModTime().Equal(old.ModTime()) || !renamed && changeTime(info) != changeTime(old)) {
		return errSourceChanged
	}
	data, err := readLimited(f, len(v.data), f.Name())
	if err != nil {
		return err
	}
	end, err := f.Stat()
	if err != nil || !bytes.Equal(data, v.data) || !singleLink(end) || changeTime(info) != changeTime(end) {
		return errSourceChanged
	}
	v.info = info
	return nil
}

func (p *projectFile) verify(tree *headTree, names *folderNames) error {
	v := &p.before
	if p.installed {
		v = &p.after
	}
	f, err := tree.openFolderFile(p.path, names, v.mode == 0)
	if err != nil || f == nil {
		return err
	}
	defer f.Close()
	if err := v.verify(f, false); err != nil {
		return err
	}
	mode := v.info.Mode()
	if !p.installed && p.changed() && (mode&0200 == 0 || mode != mode.Perm() || int(v.info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid()) {
		return os.ErrPermission
	}
	return nil
}

func (p *projectFile) changed() bool {
	return p.before.mode == 0 || !bytes.Equal(p.before.data, p.after.data)
}

func (p *projectFile) stage() error {
	mode := p.after.mode
	var src *os.File
	if p.before.info != nil {
		// Одних битов доступа мало, поэтому пробуем открыть файл на запись.
		// До записи данных переносим метаданные исходника, включая ACL и xattrs
		var err error
		src, err = p.dir.file(filepath.Base(p.path), os.O_RDWR)
		if err != nil {
			return err
		}
		defer src.Close()
		if err := p.before.verify(src, false); err != nil {
			return err
		}
		mode = 0600
	}
	temp := ".sdlc-" + rand.Text()
	f, err := p.dir.openFile(temp, createFile, uint32(mode))
	if err != nil {
		return err
	}
	p.temp = temp
	if src != nil {
		if err = copyFileMetadata(src, f); err == nil {
			p.after.info, err = f.Stat()
			if err == nil && !sameAccess(p.after.info, p.before.info) {
				err = os.ErrPermission
			}
		}
	}
	if err == nil {
		err = syncWrite(f, p.after.data)
	}
	var statErr error
	p.after.info, statErr = f.Stat()
	return errors.Join(err, statErr, f.Close())
}

func (p *projectFile) check(name string, v *projectVersion, renamed bool) error {
	f, err := p.dir.file(name, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	return v.verify(f, renamed)
}

func (p *projectFile) install() error {
	name := filepath.Base(p.path)
	if err := p.check(p.temp, &p.after, false); err != nil {
		return err
	}
	if err := p.dir.renameGuarded(p.temp, name, p.before.info != nil); err != nil {
		return err
	}
	p.installed = true
	if err := p.check(name, &p.after, true); err != nil {
		return err
	}
	if p.before.info != nil {
		// Между последней проверкой и обменом другой процесс мог изменить файл.
		// Возвращаем его версию, только если на месте все еще наш файл
		if err := p.check(p.temp, &p.before, true); err != nil {
			if p.check(name, &p.after, false) == nil && p.dir.renameGuarded(p.temp, name, true) == nil {
				p.installed = false
			}
			return err
		}
	}
	return p.dir.sync()
}

func (p *projectFile) finish(committed bool) error {
	swap := p.before.info != nil
	if p.temp == "" || committed && !swap {
		return nil
	}
	if p.installed && swap {
		if err := p.check(p.temp, &p.before, false); err != nil {
			return err
		}
	}
	if !p.installed {
		// Если запись оборвалась, временный файл может быть короче ожидаемого
		f, err := p.dir.file(p.temp, os.O_RDONLY)
		if err != nil {
			return err
		}
		info, err := f.Stat()
		f.Close()
		if err != nil || !os.SameFile(info, p.after.info) || !info.ModTime().Equal(p.after.info.ModTime()) {
			return errSourceChanged
		}
	} else if !committed {
		name := filepath.Base(p.path)
		if err := p.check(name, &p.after, false); err != nil {
			return err
		}
		if err := p.dir.renameGuarded(name, p.temp, swap); err != nil {
			return err
		}
		if err := p.check(p.temp, &p.after, true); err != nil {
			if !swap || p.check(name, &p.before, true) == nil {
				_ = p.dir.renameGuarded(p.temp, name, swap)
			}
			return err
		}
	}
	return errors.Join(p.dir.unlink(p.temp), p.dir.sync())
}

func checkApplyDir(parent *runDirectory, name string, pinned os.FileInfo) (*runDirectory, os.FileInfo, error) {
	f, err := openAt(parent.dir, name, dirFlags, 0)
	if err != nil {
		return nil, nil, err
	}
	d := &runDirectory{dir: f}
	info, err := f.Stat()
	if err != nil || pinned != nil && !os.SameFile(info, pinned) {
		f.Close()
		return nil, nil, errSourceChanged
	}
	if nested, err := d.exists(".git"); err != nil || nested {
		f.Close()
		return nil, nil, errSnapshotPaths
	}
	return d, info, nil
}

func (w *workflow) applyProject(files sourceFiles, commit func() error) (err error) {
	root, err := openDirectory(w.repo)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = flock(root, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	info, err := root.Stat()
	if err != nil || !os.SameFile(info, w.repoInfo) || w.config.frozen == nil {
		return errSourceChanged
	}
	if err = w.autoTree.verifySource(); err != nil {
		return err
	}
	frozen := w.config.frozen
	verifyHead := func() error {
		head, err := w.sourceHead(frozen.head == nil)
		if err != nil {
			return err
		}
		if head != frozen.head {
			return errSourceChanged
		}
		return nil
	}
	if err = verifyHead(); err != nil {
		return err
	}

	// Для снимка из коммита тоже проверяем путь без перехода по симлинкам.
	// До создания каталогов и временных файлов запоминаем ID родительских каталогов
	paths := slices.Sorted(maps.Keys(files))
	if err = validateScopePaths(false, paths, nil, nil); err != nil {
		return err
	}
	for name, before := range frozen.files {
		if files[name].mode != before.mode {
			return errSnapshotPaths
		}
	}
	pinned := map[string]os.FileInfo{".": info}
	index := &folderIndex{dirs: pinned}
	if w.autoTree != nil && w.autoTree.folder != nil {
		maps.Copy(pinned, w.autoTree.folder.dirs)
		index.files = w.autoTree.folder.files
		index.blocked = w.autoTree.folder.blocked
	}
	tree := &headTree{w: w, folder: index}
	var entries, edits []*projectFile
	var changed []string
	for _, name := range paths {
		p := &projectFile{path: name}
		p.before.sourceFile, p.after.sourceFile = frozen.files[name], files[name]
		p.before.info = index.files[name]
		if p.after.mode != 0644 && p.after.mode != 0755 {
			return errSnapshotPaths
		}
		entries = append(entries, p)
		if p.changed() {
			edits = append(edits, p)
			changed = append(changed, name)
		}
	}
	verify := func() error {
		names := folderNames{}
		defer names.close()
		for _, p := range entries {
			if err := p.verify(tree, &names); err != nil {
				return err
			}
		}
		return nil
	}
	if err = verify(); err != nil {
		return err
	}

	dirs := map[string]*runDirectory{".": {dir: root}}
	var created []string
	committed := false
	defer func() {
		var rollback error
		for _, p := range slices.Backward(edits) {
			rollback = errors.Join(rollback, p.finish(committed))
		}
		if !committed {
			for _, path := range slices.Backward(created) {
				parent, name := dirs[filepath.Dir(path)], filepath.Base(path)
				if pinned[path] == nil {
					rollback = errSourceChanged
					continue
				}
				d, _, e := checkApplyDir(parent, name, pinned[path])
				if e == nil {
					d.dir.Close()
					e = errors.Join(parent.rmdir(name), parent.sync())
				}
				rollback = errors.Join(rollback, e)
			}
			if rollback != nil {
				err = errors.Join(errApplyPartial, err, rollback)
			}
		}
		for _, d := range dirs {
			if d.dir != root {
				d.dir.Close()
			}
		}
	}()
	for _, path := range slices.Sorted(maps.Keys(directories(changed))) {
		parent, name := dirs[filepath.Dir(path)], filepath.Base(path)
		missing := pinned[path] == nil
		if missing {
			if err = parent.mkdir(name); err != nil {
				return err
			}
			created = append(created, path)
		}
		d, info, err := checkApplyDir(parent, name, pinned[path])
		if err != nil {
			return err
		}
		dirs[path], pinned[path] = d, info
		if missing {
			if err = parent.sync(); err != nil {
				return err
			}
		}
	}
	for _, p := range edits {
		p.dir = dirs[filepath.Dir(p.path)]
		if err = p.stage(); err != nil {
			return err
		}
	}
	if err = verify(); err != nil {
		return err
	}
	for _, p := range edits {
		if err = p.install(); err != nil {
			return err
		}
	}
	if err = verifyHead(); err != nil {
		return err
	}
	if err = verify(); err != nil {
		return err
	}
	if err = commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

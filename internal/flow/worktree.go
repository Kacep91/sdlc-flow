package flow

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"sdlc-flow/internal/projectpath"
)

// В индексе храним ID файлов и родительских каталогов. Содержимое читаем только
// для discovery и снимка. Каждый раз открываем файл заново без перехода по симлинкам
type folderIndex struct {
	top, gitDir    string
	files, dirs    map[string]os.FileInfo
	blocked, scope stringSet
}

func (w *workflow) openFolderTree() (*headTree, error) {
	if w.config.automatic == nil {
		p := defaultAutomatic()
		w.config.automatic = &p
	}
	p := w.config.automatic
	local := *w
	ctx, cancel := context.WithTimeout(w.ctx, time.Duration(p.timeoutMS)*time.Millisecond)
	defer cancel()
	local.ctx = ctx
	f := &folderIndex{files: map[string]os.FileInfo{}, dirs: map[string]os.FileInfo{}, blocked: stringSet{}}
	if len(p.roots) == 0 {
		f.scope = configuredDiscoveryScope(w.config).reads
	}
	t := &headTree{w: &local, head: "folder-" + rand.Text(), folder: f}
	root, err := openDirectory(w.repo)
	if err != nil {
		return nil, err
	}
	f.dirs["."], err = root.Stat()
	root.Close()
	if err != nil {
		return nil, err
	}
	if err = t.findFolderGit(); err != nil {
		return nil, err
	}
	if err = t.indexFolder(p.roots); err != nil {
		return nil, err
	}
	t.w = w
	return t, ctx.Err()
}

func (t *headTree) findFolderGit() error {
	w := t.w
	env := slices.DeleteFunc(gitEnv(w.repo), func(s string) bool { return strings.HasPrefix(s, "GIT_CEILING_DIRECTORIES=") })
	result, err := runProcess(w.ctx, gitArgs("rev-parse", "--show-toplevel", "--absolute-git-dir"), w.repo, w.config.timeout, 64<<10, nil, env, false)
	if err != nil {
		return err
	}
	// При поврежденном .git нельзя считать репозиторий обычной папкой
	for dir := w.repo; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(filepath.Join(dir, ".git"))
		if err == nil {
			top, gitDir, ok := strings.Cut(strings.TrimSuffix(string(result.stdout), "\n"), "\n")
			if result.code != 0 || !ok || top != dir || !filepath.IsAbs(gitDir) || (!info.IsDir() && !singleLink(info)) {
				return errors.New("invalid folder Git repository")
			}
			t.folder.top, t.folder.gitDir = top, gitDir
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	if result.code != 128 || !bytes.HasPrefix(result.stderr, []byte("fatal: not a git repository (or any of the parent directories)")) {
		return errors.New("cannot identify folder Git repository")
	}
	t.folder.top = w.repo
	return nil
}

func (t *headTree) folderGit(args []string, input []byte, limit int) (processResult, error) {
	w := t.w
	dir := t.folder.gitDir
	if dir == "" {
		parents := []string{filepath.Dir(w.out)}
		if w.out == "" {
			parents = []string{os.TempDir(), "/tmp", "/var/tmp"}
		}
		for _, raw := range parents {
			parent, err := filepath.EvalSymlinks(raw)
			if err != nil || !filepath.IsAbs(parent) || projectpath.UnderFold(parent, w.repo) {
				continue
			}
			if dir, err = os.MkdirTemp(parent, ".sdlc-git-"); err == nil {
				break
			}
		}
		if dir == "" {
			return processResult{}, errors.New("cannot create private Git directory outside source")
		}
		defer os.RemoveAll(dir)
		for _, sub := range []string{"objects", "refs"} {
			if err := os.Mkdir(filepath.Join(dir, sub), 0700); err != nil {
				return processResult{}, err
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
			return processResult{}, err
		}
	}
	// check-ignore не принимает --literal-pathspecs. В stdin передаем пути с префиксом "./",
	// а для ls-files явно помечаем пользовательские пути как литералы
	argv := []string{gitCommand, "-c", "core.fsmonitor=false", "--git-dir=" + dir, "--work-tree=" + t.folder.top}
	result, err := runProcess(w.ctx, append(argv, args...), w.repo, w.config.timeout, limit, input, gitEnv(w.repo), false)
	if err != nil && err.Error() == "process output limit exceeded" {
		return result, errSnapshotLimit
	}
	return result, err
}

func (t *headTree) folderPath(name string) bool {
	p := t.w.config.automatic
	if !automaticPath(name, p, t.w.config.docs) || !safeAutomaticText([]byte(name), p) {
		return false
	}
	relative := name
	if t.w.config.docs {
		relative = strings.TrimPrefix(name, ".memory-bank/")
	}
	for part := range strings.SplitSeq(projectpath.Fold(relative), "/") {
		if strings.HasPrefix(part, ".") || part == "cache" {
			return false
		}
	}
	return t.folder.scope[name] || withinAutomaticRoots(name, p)
}

// С узким pathspec команда ls-files может не показать gitlink или симлинк выше по дереву.
// Отдельно запрашиваем записи индекса для родительских путей без потомков
func (t *headTree) checkFolderAncestors(roots []string) error {
	if t.folder.gitDir == "" {
		return nil
	}
	prefix, err := filepath.Rel(t.folder.top, t.w.repo)
	if err != nil {
		return err
	}
	levels := map[int]stringSet{}
	for _, root := range roots {
		for dir := filepath.Join(prefix, filepath.Dir(root)); dir != "."; dir = filepath.Dir(dir) {
			depth := strings.Count(dir, "/") + 1
			if levels[depth] == nil {
				levels[depth] = stringSet{}
			}
			levels[depth][":(top,literal,icase)"+dir] = true
		}
	}
	for depth, paths := range levels {
		args := []string{"ls-files", "-z", "--cached", "--stage", "--full-name", "--", ":(top,exclude,glob)" + strings.Repeat("*/", depth) + "**"}
		result, err := t.folderGit(append(args, slices.Sorted(maps.Keys(paths))...), nil, 1<<20)
		if err != nil {
			return err
		}
		if result.code != 0 || len(result.stderr) != 0 {
			return errors.New("cannot check working folder ancestors")
		}
		for record := range bytes.SplitSeq(result.stdout, []byte{0}) {
			if len(record) == 0 {
				continue
			}
			meta, name, ok := strings.Cut(string(record), "\t")
			if !ok {
				return errSnapshotPaths
			}
			if !strings.HasPrefix(meta, "160000 ") && !strings.HasPrefix(meta, "120000 ") {
				continue
			}
			name = projectpath.Fold(name)
			if prefix != "." {
				if name, ok = strings.CutPrefix(name, projectpath.Fold(prefix)+"/"); !ok {
					return errSnapshotPaths
				}
			}
			t.folder.blocked[name] = true
		}
	}
	return nil
}

func (t *headTree) indexFolder(roots []string) error {
	p := t.w.config.automatic
	if slices.Contains(roots, ".") {
		roots = []string{"."}
	} else if len(roots) == 0 {
		if len(t.folder.scope) > p.index {
			return errSnapshotLimit
		}
		roots = slices.Sorted(maps.Keys(t.folder.scope))
		if len(roots) == 0 {
			return nil
		}
		for _, name := range roots {
			if !validPath(name) {
				return errSnapshotPaths
			}
		}
	}
	if err := t.checkFolderAncestors(roots); err != nil {
		return err
	}
	args := []string{"ls-files", "-z", "--cached", "--others", "--exclude-standard", "--stage", "-t",
		"--exclude=.*", "--exclude=vendor/", "--exclude=node_modules/", "--exclude=cache/"}
	if t.w.config.docs {
		args = append(args, "--exclude=!.memory-bank/")
	}
	args = append(args, "--")
	for _, root := range roots {
		args = append(args, ":(literal)"+root)
	}
	result, err := t.folderGit(args, nil, min(p.index*512, 16<<20))
	if err != nil {
		return err
	}
	if result.code != 0 || len(result.stderr) != 0 {
		return errors.New("cannot list working files")
	}
	var candidates, checkIgnore []string
	for record := range bytes.SplitSeq(result.stdout, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		name, untracked := strings.CutPrefix(string(record), "? ")
		if !untracked {
			meta, path, ok := strings.Cut(name, "\t")
			fields := strings.Fields(meta)
			if !ok || len(fields) != 4 {
				return errors.New("invalid working file index")
			}
			name = path
			if fields[1] != "100644" && fields[1] != "100755" || fields[3] != "0" {
				t.folder.blocked[projectpath.Fold(name)] = true
				continue
			}
		}
		if t.folderPath(name) {
			candidates = append(candidates, name)
			// Исключение для .memory-bank в ls-files может перекрыть .gitignore
			if !untracked || strings.HasPrefix(name, ".memory-bank/") {
				checkIgnore = append(checkIgnore, name)
			}
		}
	}
	ignored, err := t.folderIgnored(checkIgnore)
	if err != nil {
		return err
	}
	names := folderNames{}
	defer names.close()
	for _, name := range candidates {
		if ignored[name] {
			continue
		}
		if err := t.w.ctx.Err(); err != nil {
			return err
		}
		file, err := t.openFolderFile(name, &names, false)
		if err != nil {
			if errors.Is(err, errSnapshotLimit) {
				return err
			}
			continue
		}
		info, err := file.Stat()
		file.Close()
		// Для проверки ссылок нужны и имена крупных файлов. Лимит чтения сохраняется
		if err == nil && singleLink(info) && (t.w.config.docs || info.Size() <= int64(p.fileBytes)) {
			t.folder.files[name] = info
			if len(t.folder.files) > p.index {
				return errSnapshotLimit
			}
		}
	}
	return nil
}

// Даже если пути нет в индексе, имя на диске может быть занято.
// Перед созданием файла сверяем все имена в каталоге, включая те, что Git игнорирует
type folderNames struct {
	dirs   map[string]map[string]os.DirEntry
	count  int
	parent string
	dir    *os.File
}

func (n *folderNames) close() {
	if n.dir != nil {
		n.dir.Close()
	}
}

func (n *folderNames) entry(dir *os.File, parent, part string) (os.DirEntry, error) {
	if n.dirs == nil {
		n.dirs = map[string]map[string]os.DirEntry{}
	}
	entries := n.dirs[parent]
	if entries == nil {
		entries = map[string]os.DirEntry{}
		for {
			batch, err := dir.ReadDir(256)
			n.count += len(batch)
			if n.count > 200000 {
				return nil, errSnapshotLimit
			}
			for _, entry := range batch {
				key := projectpath.Fold(entry.Name())
				if _, exists := entries[key]; exists {
					entry = nil
				}
				entries[key] = entry
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
		}
		n.dirs[parent] = entries
	}
	entry, exists := entries[projectpath.Fold(part)]
	if exists && (entry == nil || entry.Name() != part) {
		return nil, errSnapshotPaths
	}
	return entry, nil
}

func (t *headTree) openFolderFile(name string, names *folderNames, missing bool) (*os.File, error) {
	// В индексе может остаться gitlink, даже если на диске нет его родительского каталога
	if len(t.folder.blocked) != 0 {
		for path := projectpath.Fold(name); path != "."; path = filepath.Dir(path) {
			if t.folder.blocked[path] {
				return nil, errSnapshotPaths
			}
		}
	}
	// При индексации соседних файлов используем один дескриптор каталога.
	// Для чтения содержимого каждый раз открываем путь заново от корня проекта
	var dir *os.File
	parent, rest := ".", name
	if names != nil && names.dir != nil && names.parent == filepath.Dir(name) {
		dir, parent, rest = names.dir, names.parent, filepath.Base(name)
	} else {
		var err error
		if dir, err = openDirectory(t.w.repo); err != nil {
			return nil, err
		}
	}
	defer func() {
		if names == nil || names.dir != dir {
			dir.Close()
		}
	}()
	for part := range strings.SplitSeq(rest, "/") {
		info, err := dir.Stat()
		if err != nil {
			return nil, err
		}
		if previous := t.folder.dirs[parent]; previous == nil {
			t.folder.dirs[parent] = info
		} else if !os.SameFile(info, previous) {
			return nil, errSnapshotPaths
		}
		if parent != "." {
			if nested, err := (&runDirectory{dir: dir}).exists(".git"); err != nil || nested {
				return nil, errSnapshotPaths
			}
		}
		path := filepath.Join(parent, part)
		if names != nil {
			entry, err := names.entry(dir, parent, part)
			if err != nil {
				return nil, err
			}
			if entry == nil {
				if exists, err := (&runDirectory{dir: dir}).exists(part); missing && err == nil && !exists && t.folder.dirs[path] == nil {
					return nil, nil
				}
				return nil, errSnapshotPaths
			}
			if path == name && (missing || !entry.Type().IsRegular()) {
				return nil, errSnapshotPaths
			}
		}
		if path == name {
			if names != nil && names.dir != dir {
				names.close()
				names.dir, names.parent = dir, parent
			}
			return openAt(dir, part, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		}
		next, err := openAt(dir, part, dirFlags, 0)
		if err != nil {
			return nil, err
		}
		dir.Close()
		dir, parent = next, path
	}
	return nil, errSnapshotPaths
}

func (f *folderIndex) lookup(name string) (treeEntry, error) {
	info := f.files[name]
	if info == nil {
		return treeEntry{}, nil
	}
	mode := "100644"
	if info.Mode()&0100 != 0 {
		mode = "100755"
	}
	return treeEntry{name: name, mode: mode}, nil
}

func (t *headTree) readFolderFile(name string, limit int) (sourceFile, error) {
	if err := t.w.ctx.Err(); err != nil {
		return sourceFile{}, err
	}
	expected := t.folder.files[name]
	if expected == nil {
		return sourceFile{}, errSnapshotPaths
	}
	if expected.Size() > int64(limit) || t.w.config.docs && expected.Size() > int64(t.w.config.automatic.fileBytes) {
		return sourceFile{}, errSnapshotLimit
	}
	file, err := t.openFolderFile(name, nil, false)
	if err != nil {
		return sourceFile{}, errSnapshotPaths
	}
	defer file.Close()
	unchanged := func() bool {
		info, err := file.Stat()
		return err == nil && singleLink(info) && os.SameFile(info, expected) && info.Mode() == expected.Mode() &&
			info.Size() == expected.Size() && info.ModTime().Equal(expected.ModTime())
	}
	if !unchanged() {
		return sourceFile{}, errSnapshotPaths
	}
	data, err := readLimited(file, int(expected.Size()), name)
	if err != nil || len(data) != int(expected.Size()) || !unchanged() {
		return sourceFile{}, errSnapshotPaths
	}
	mode := os.FileMode(0644)
	if expected.Mode()&0100 != 0 {
		mode = 0755
	}
	return sourceFile{mode: mode, data: data}, nil
}

func (t *headTree) folderIgnored(files []string) (stringSet, error) {
	if len(files) == 0 {
		return nil, nil
	}
	var paths bytes.Buffer
	for _, name := range files {
		paths.WriteString("./" + name + "\x00")
	}
	result, err := t.folderGit([]string{"check-ignore", "--no-index", "--stdin", "-z"}, paths.Bytes(), paths.Len()+4096)
	if err != nil || result.code != 0 && result.code != 1 || len(result.stderr) != 0 {
		return nil, errors.New("cannot check ignored folder paths")
	}
	ignored := stringSet{}
	for record := range bytes.SplitSeq(result.stdout, []byte{0}) {
		if len(record) != 0 {
			ignored[strings.TrimPrefix(string(record), "./")] = true
		}
	}
	return ignored, nil
}

func (t *headTree) checkFolderPaths() error {
	c := t.w.config
	names := folderNames{}
	defer names.close()
	paths := slices.Sorted(maps.Keys(pathSet(slices.Concat(c.inputPaths, c.writePaths["code"], c.writePaths["tests"]))))
	for _, name := range paths {
		if !t.folderPath(name) {
			return errSnapshotPaths
		}
		file, err := t.openFolderFile(name, &names, t.folder.files[name] == nil)
		if err != nil {
			return errSnapshotPaths
		}
		if file != nil {
			file.Close()
		}
	}
	if ignored, err := t.folderIgnored(paths); err != nil || len(ignored) != 0 {
		return errSnapshotPaths
	}
	return nil
}

var errSourceChanged = errors.New("source folder changed after discovery")

func (t *headTree) verifySource() error {
	if t == nil || t.folder == nil {
		return nil
	}
	if err := t.w.ctx.Err(); err != nil {
		return err
	}
	frozen := t.w.config.frozen
	if frozen == nil || frozen.head != t.head {
		return errors.New("missing folder snapshot")
	}
	files, err := t.snapshot()
	if ctxErr := t.w.ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil || !maps.EqualFunc(files, frozen.files, func(a, b sourceFile) bool {
		return a.mode == b.mode && bytes.Equal(a.data, b.data)
	}) {
		return errSourceChanged
	}
	return nil
}

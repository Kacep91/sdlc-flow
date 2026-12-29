package flow

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"sdlc-flow/internal/projectpath"
)

type sourceFile struct {
	mode os.FileMode
	data []byte
}
type sourceFiles = map[string]sourceFile

func sourcePackage(head any, files sourceFiles) (object, error) {
	entries := make([]object, 0, len(files))
	for _, path := range slices.Sorted(maps.Keys(files)) {
		file := files[path]
		if !utf8.Valid(file.data) {
			return nil, fmt.Errorf("invalid UTF-8 input: %q", path)
		}
		entries = append(entries, object{"path": path, "text": string(file.data)})
	}
	return object{"head": head, "files": entries}, nil
}

func materialize(root string, files sourceFiles) error {
	if err := os.Mkdir(root, 0777); err != nil {
		return err
	}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		file := files[path]
		dest := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(dest), 0777); err != nil {
			return err
		}
		f, err := os.OpenFile(dest, createFile, 0666)
		if err != nil {
			return err
		}
		_, err = f.Write(file.data)
		if err == nil {
			err = f.Chmod(file.mode)
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

func singleLink(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Nlink == 1
}

func verifyTree(root string, expected sourceFiles, limit int) error {
	dirs := directories(slices.Collect(maps.Keys(expected)))
	seenFiles, seenDirs := 0, 0
	err := filepath.WalkDir(root, func(name string, entry os.DirEntry, entryErr error) error {
		if entryErr != nil {
			return entryErr
		}
		if name == root {
			if !entry.IsDir() {
				return errors.New("snapshot root is not a directory")
			}
			return nil
		}
		path, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if !dirs[path] {
				return fmt.Errorf("unexpected snapshot directory: %s", pythonRepr(path))
			}
			seenDirs++
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		file, ok := expected[path]
		if !ok || !singleLink(info) {
			return fmt.Errorf("unexpected snapshot entry: %s", pythonRepr(path))
		}
		if info.Mode() != file.mode || info.Size() != int64(len(file.data)) {
			return fmt.Errorf("snapshot metadata changed: %s", pythonRepr(path))
		}
		data, err := readBytes(name, limit)
		if err != nil {
			return err
		}
		if !bytes.Equal(data, file.data) {
			return fmt.Errorf("snapshot bytes changed: %s", pythonRepr(path))
		}
		seenFiles++
		return nil
	})
	if err != nil {
		return err
	}
	if seenFiles != len(expected) || seenDirs != len(dirs) {
		return errors.New("snapshot entries are missing")
	}
	return nil
}

func (w *workflow) git(cwd string, allowed []int, args ...string) (int, []byte, error) {
	result, err := runProcess(w.ctx, gitArgs(args...), cwd, w.config.timeout, w.config.outputLimit, nil, gitEnv(cwd), false)
	if err != nil {
		return 0, nil, err
	}
	if !slices.Contains(allowed, result.code) {
		return result.code, nil, fmt.Errorf("git %s failed (exit %d)", args[0], result.code)
	}
	return result.code, result.stdout, nil
}

func (w *workflow) gitOutput(cwd string, args ...string) ([]byte, error) {
	_, data, err := w.git(cwd, []int{0}, args...)
	return data, err
}

var headID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

type treeEntry struct{ name, mode, oid string }

type frozenSnapshot struct {
	head  any
	files sourceFiles
}

func (w *workflow) snapshot(unborn bool) (any, sourceFiles, error) {
	head, err := w.sourceHead(unborn)
	if err != nil {
		return nil, nil, err
	}
	if frozen := w.config.frozen; frozen != nil {
		if head != frozen.head {
			return nil, nil, errors.New("HEAD changed after preflight")
		}
		return head, frozen.files, nil
	}
	if unborn {
		files, err := w.unbornSnapshot()
		return nil, files, err
	}
	if w.autoTree != nil && w.autoTree.folder != nil {
		files, err := w.autoTree.snapshot()
		return head, files, err
	}
	files, err := w.headSnapshot(head.(string))
	return head, files, err
}

func (w *workflow) sourceHead(unborn bool) (any, error) {
	if !unborn && w.autoTree != nil && w.autoTree.folder != nil {
		return w.autoTree.head, nil
	}
	top, err := w.gitOutput(w.repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	if string(top) != w.repo+"\n" {
		return nil, errors.New("--repo must be a Git worktree root")
	}
	code, revision, err := w.git(w.repo, []int{0, 128}, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	if unborn {
		meta, err := os.Lstat(filepath.Join(w.repo, ".git"))
		if code == 0 || err != nil || !meta.IsDir() {
			return nil, errors.New("fixture must be a new git init")
		}
		return nil, nil
	}
	if code != 0 {
		return nil, errors.New("no committed HEAD; use --unborn-fixture only for a new fixture")
	}
	head := strings.TrimSpace(string(revision))
	if !headID.MatchString(head) {
		return nil, errors.New("invalid HEAD object id")
	}
	return head, nil
}

func (w *workflow) unbornSnapshot() (sourceFiles, error) {
	if _, err := w.gitOutput(w.repo, "symbolic-ref", "--quiet", "HEAD"); err != nil {
		return nil, err
	}
	refs, err := w.gitOutput(w.repo, "for-each-ref")
	if err != nil {
		return nil, err
	}
	index, err := w.gitOutput(w.repo, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	if len(refs) > 0 || len(index) > 0 {
		return nil, errors.New("fixture has refs or index entries")
	}
	files := sourceFiles{}
	remaining := w.config.inputLimit
	for _, path := range w.config.inputPaths {
		source := filepath.Join(w.repo, path)
		for parent := filepath.Dir(source); ; parent = filepath.Dir(parent) {
			info, err := os.Lstat(parent)
			if err != nil {
				return nil, err
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("fixture parent is not a directory: %s", pythonRepr(parent))
			}
			if parent == w.repo {
				break
			}
		}
		info, err := os.Lstat(source)
		if err != nil {
			return nil, err
		}
		if !singleLink(info) {
			return nil, fmt.Errorf("fixture is not a regular file: %s", pythonRepr(path))
		}
		data, err := readBytes(source, remaining)
		if err != nil {
			return nil, err
		}
		mode := os.FileMode(0644)
		if info.Mode()&0100 != 0 {
			mode = 0755
		}
		files[path] = sourceFile{mode: mode, data: data}
		remaining -= len(data)
	}
	dirs := directories(w.config.inputPaths)
	err = filepath.WalkDir(w.repo, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == w.repo {
			return nil
		}
		path, err := filepath.Rel(w.repo, name)
		if err != nil {
			return err
		}
		if path == ".git" {
			return filepath.SkipDir
		}
		if dirs[path] && entry.IsDir() {
			return nil
		}
		if _, ok := files[path]; ok && entry.Type().IsRegular() {
			return nil
		}
		return fmt.Errorf("unlisted fixture entry: %s", pythonRepr(path))
	})
	return files, err
}

var errSnapshotPaths = errors.New("invalid baseline paths")
var errSnapshotLimit = errors.New("baseline input limit exceeded")

func (entry treeEntry) regular() bool { return entry.mode == "100644" || entry.mode == "100755" }

type headTree struct {
	w      *workflow
	head   string
	trees  map[string]map[string][]treeEntry
	blobs  map[string]sourceFile
	folder *folderIndex
}

func (w *workflow) openHeadTree(head string) *headTree {
	return &headTree{w: w, head: head, trees: map[string]map[string][]treeEntry{}, blobs: map[string]sourceFile{}}
}

func (t *headTree) lookup(path string) (treeEntry, error) {
	if t.folder != nil {
		return t.folder.lookup(path)
	}
	current := treeEntry{mode: "040000", oid: t.head}
	for _, part := range strings.Split(path, "/") {
		if current.mode != "040000" {
			return treeEntry{}, fmt.Errorf("%w: non-directory HEAD parent: %s", errSnapshotPaths, pythonRepr(path))
		}
		siblings, ok := t.trees[current.oid]
		if !ok {
			records, err := t.w.gitOutput(t.w.repo, "ls-tree", "-z", current.oid)
			if err != nil {
				return treeEntry{}, err
			}
			siblings = map[string][]treeEntry{}
			for record := range bytes.SplitSeq(records, []byte{0}) {
				if len(record) == 0 {
					continue
				}
				prefix, name, ok := bytes.Cut(record, []byte{'\t'})
				fields := strings.Fields(string(prefix))
				if !ok || len(fields) != 3 || !headID.MatchString(fields[2]) {
					return treeEntry{}, errors.New("invalid git tree entry")
				}
				key := projectpath.Fold(string(name))
				siblings[key] = append(siblings[key], treeEntry{name: string(name), mode: fields[0], oid: fields[2]})
			}
			t.trees[current.oid] = siblings
		}
		matches := siblings[projectpath.Fold(part)]
		if len(matches) == 0 {
			return treeEntry{}, nil
		}
		if len(matches) != 1 || matches[0].name != part {
			return treeEntry{}, fmt.Errorf("%w: path aliases a HEAD entry: %s", errSnapshotPaths, pythonRepr(path))
		}
		current = matches[0]
	}
	return current, nil
}

func (t *headTree) readBlob(entry treeEntry, limit int) (sourceFile, error) {
	if t.folder != nil {
		file, err := t.readFolderFile(entry.name, limit)
		if err == nil && !safeAutomaticText(file.data, t.w.config.automatic) {
			return sourceFile{}, errSnapshotPaths
		}
		return file, err
	}
	if file, exists := t.blobs[entry.oid]; exists {
		if len(file.data) > limit {
			return sourceFile{}, errSnapshotLimit
		}
		if entry.mode == "100755" {
			file.mode = 0755
		} else {
			file.mode = 0644
		}
		return file, nil
	}
	sizeText, err := t.w.gitOutput(t.w.repo, "cat-file", "-s", entry.oid)
	if err != nil {
		return sourceFile{}, err
	}
	size, err := strconv.Atoi(strings.TrimSpace(string(sizeText)))
	if err != nil || size < 0 || size > limit {
		return sourceFile{}, errSnapshotLimit
	}
	data, err := t.w.gitOutput(t.w.repo, "cat-file", "blob", entry.oid)
	if err != nil {
		return sourceFile{}, err
	}
	if len(data) != size {
		return sourceFile{}, errors.New("Git blob size changed")
	}
	file := sourceFile{mode: 0644, data: data}
	if entry.mode == "100755" {
		file.mode = 0755
	}
	t.blobs[entry.oid] = file
	return file, nil
}

func (w *workflow) headSnapshot(head string) (sourceFiles, error) {
	return w.openHeadTree(head).snapshot()
}

func (t *headTree) lookupInput(path string) (treeEntry, error) {
	entry, err := t.lookup(path)
	if err == nil && !entry.regular() {
		return treeEntry{}, fmt.Errorf("%w: HEAD input is not a regular blob: %s", errSnapshotPaths, pythonRepr(path))
	}
	return entry, err
}

func (t *headTree) prefetchBlobs(paths []string, remaining, perFile int) error {
	uses := map[string]int{}
	var batch []discoveryEntry
	var input strings.Builder
	for _, path := range paths {
		entry, err := t.lookupInput(path)
		if err != nil {
			return err
		}
		if file, ok := t.blobs[entry.oid]; ok {
			if len(file.data) > min(remaining, perFile) {
				return errSnapshotLimit
			}
			remaining -= len(file.data)
			continue
		}
		uses[entry.oid]++
		if uses[entry.oid] == 1 {
			batch = append(batch, discoveryEntry{oid: entry.oid})
			input.WriteString(entry.oid)
			input.WriteByte('\n')
		}
	}
	if len(batch) == 0 {
		return nil
	}
	// readSearchBatch добавит к total такой же запас на заголовок и разделитель каждого объекта
	if len(batch) > math.MaxInt/128 {
		return errSnapshotLimit
	}
	overhead := len(batch) * 128
	result, err := runProcess(t.w.ctx, gitArgs("cat-file", "--batch-check"), t.w.repo, t.w.config.timeout, overhead,
		[]byte(input.String()), gitEnv(t.w.repo), false)
	if err != nil {
		return err
	}
	if result.code != 0 {
		return fmt.Errorf("git cat-file failed (exit %d)", result.code)
	}
	data := string(result.stdout)
	total := 0
	for i, entry := range batch {
		line, rest, ok := strings.Cut(data, "\n")
		raw, match := strings.CutPrefix(line, entry.oid+" blob ")
		size, err := strconv.Atoi(raw)
		if !ok || !match || err != nil || size < 0 || raw != strconv.Itoa(size) {
			return errors.New("invalid Git blob header")
		}
		count := uses[entry.oid]
		if size > min(perFile, remaining/count, math.MaxInt-overhead-total) {
			return errSnapshotLimit
		}
		remaining -= size * count
		total += size
		batch[i].size = size
		data = rest
	}
	if data != "" {
		return errors.New("unexpected Git blob headers")
	}
	files, err := readSearchBatch(t, batch, total)
	if err != nil {
		return err
	}
	for i, entry := range batch {
		t.blobs[entry.oid] = sourceFile{data: slices.Clip(files[i])}
	}
	return nil
}

func (t *headTree) snapshot() (sourceFiles, error) {
	c := t.w.config
	if t.folder != nil {
		if err := t.checkFolderPaths(); err != nil {
			return nil, err
		}
	} else if len(c.inputPaths) > 1 {
		if err := t.prefetchBlobs(c.inputPaths, c.inputLimit, c.outputLimit); err != nil {
			return nil, err
		}
	}
	files := sourceFiles{}
	remaining := c.inputLimit
	for _, path := range c.inputPaths {
		entry, err := t.lookupInput(path)
		if err != nil {
			return nil, err
		}
		file, err := t.readBlob(entry, min(remaining, c.outputLimit))
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(file.data) {
			return nil, fmt.Errorf("%w: input is not UTF-8: %s", errSnapshotPaths, pythonRepr(path))
		}
		files[path] = file
		remaining -= len(file.data)
	}
	writes := pathSet(slices.Concat(c.writePaths["code"], c.writePaths["tests"]))
	for _, path := range slices.Sorted(maps.Keys(writes)) {
		if _, exists := files[path]; exists {
			continue
		}
		entry, err := t.lookup(path)
		if err != nil {
			return nil, err
		}
		if entry.mode != "" {
			return nil, fmt.Errorf("%w: existing write target is not in input_paths: %s", errSnapshotPaths, pythonRepr(path))
		}
	}
	return files, nil
}

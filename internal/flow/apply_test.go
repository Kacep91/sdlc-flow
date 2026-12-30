package flow

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func requireProjectApply(t *testing.T) {
	t.Helper()
	if linuxPatchOnly {
		t.Skip("applying patches is unsupported on Linux")
	}
}

func applyFixture(t *testing.T) (*workflow, sourceFiles) {
	t.Helper()
	w := folderWorkflow(t)
	folderInit(t, w.repo)
	folderWrite(t, w.repo, "a", "old")
	folderWrite(t, w.repo, "src/run", "first")
	if err := os.Chmod(filepath.Join(w.repo, "src/run"), 0751); err != nil {
		t.Fatal(err)
	}
	var err error
	w.repoInfo, err = os.Stat(w.repo)
	if err != nil {
		t.Fatal(err)
	}
	w.config.inputPaths = []string{"a", "src/run"}
	w.config.writePaths = map[string][]string{"code": {"a", "src/run", "more/sub/new"}}
	w.config.frozen = &frozenSnapshot{files: sourceFiles{
		"a": {0644, []byte("old")}, "src/run": {0755, []byte("first")},
	}}
	return w, sourceFiles{
		"a": {0644, []byte("updated")}, "src/run": {0755, []byte("second")}, "more/sub/new": {0644, []byte("new")},
	}
}

func checkApplied(t *testing.T, root, name, data string, mode os.FileMode) os.FileInfo {
	t.Helper()
	path := filepath.Join(root, name)
	info, err := os.Lstat(path)
	if err != nil || !singleLink(info) || info.Mode() != mode {
		t.Fatalf("%s metadata: %v %v", name, info, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != data {
		t.Fatalf("%s: got %q, want %q (%v)", name, got, data, err)
	}
	return info
}

func checkApplyEntries(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, want) {
		t.Fatalf("%s: got %q, want %q", dir, names, want)
	}
}

func TestApplyProject(t *testing.T) {
	requireProjectApply(t)
	w, files := applyFixture(t)
	folderWrite(t, w.repo, "context", "read")
	contextPath := filepath.Join(w.repo, "context")
	if err := os.Chmod(contextPath, 0400); err != nil {
		t.Fatal(err)
	}
	files["context"] = sourceFile{0644, []byte("read")}
	w.config.frozen.files["context"] = files["context"]
	unchanged := checkApplied(t, w.repo, "context", "read", 0400)
	folderWrite(t, w.repo, "other", "local")
	private := filepath.Join(w.repo, "a")
	if out, err := exec.Command("/usr/bin/xattr", "-w", "test.sdlc", "value", private).CombinedOutput(); err != nil {
		t.Fatalf("set xattr: %v %s", err, out)
	}
	if out, err := exec.Command("/bin/chmod", "+a", "everyone deny execute", private).CombinedOutput(); err != nil {
		t.Fatalf("set ACL: %v %s", err, out)
	}
	if out, err := exec.Command("/bin/chmod", "+a", "everyone allow read,file_inherit,only_inherit", filepath.Join(w.repo, "src")).CombinedOutput(); err != nil {
		t.Fatalf("set inheritable ACL: %v %s", err, out)
	}
	defer syscall.Umask(syscall.Umask(0077))
	calls := 0
	err := w.applyProject(files, func() error {
		calls++
		checkApplied(t, w.repo, "a", "updated", 0600)
		checkApplied(t, w.repo, "src/run", "second", 0751)
		checkApplied(t, w.repo, "more/sub/new", "new", 0600)
		return nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("apply: %v, commits: %d", err, calls)
	}
	if out, err := exec.Command("/usr/bin/xattr", "-p", "test.sdlc", private).CombinedOutput(); err != nil || string(out) != "value\n" {
		t.Fatalf("xattr: %v %q", err, out)
	}
	if out, err := exec.Command("/bin/ls", "-le", private).CombinedOutput(); err != nil || !strings.Contains(string(out), "everyone deny execute") {
		t.Fatalf("ACL: %v %q", err, out)
	}
	if out, err := exec.Command("/bin/ls", "-le", filepath.Join(w.repo, "src/run")).CombinedOutput(); err != nil || strings.Contains(string(out), "inherited") {
		t.Fatalf("unexpected inherited ACL: %v %q", err, out)
	}
	if !os.SameFile(unchanged, checkApplied(t, w.repo, "context", "read", 0400)) {
		t.Fatal("unchanged input replaced")
	}
	checkApplied(t, w.repo, "other", "local", 0600)
	checkApplyEntries(t, w.repo, ".git", "a", "context", "more", "other", "src")
	checkApplyEntries(t, filepath.Join(w.repo, "src"), "run")
	checkApplyEntries(t, filepath.Join(w.repo, "more/sub"), "new")
}

func TestApplyProjectRollback(t *testing.T) {
	requireProjectApply(t)
	w, files := applyFixture(t)
	a := checkApplied(t, w.repo, "a", "old", 0600)
	run := checkApplied(t, w.repo, "src/run", "first", 0751)
	defer syscall.Umask(syscall.Umask(0022))
	failed := errors.New("journal failed")
	err := w.applyProject(files, func() error {
		checkApplied(t, w.repo, "a", "updated", 0600)
		checkApplied(t, w.repo, "src/run", "second", 0751)
		checkApplied(t, w.repo, "more/sub/new", "new", 0644)
		return failed
	})
	if !errors.Is(err, failed) || errors.Is(err, errApplyPartial) {
		t.Fatalf("rollback: %v", err)
	}
	if !os.SameFile(a, checkApplied(t, w.repo, "a", "old", 0600)) || !os.SameFile(run, checkApplied(t, w.repo, "src/run", "first", 0751)) {
		t.Fatal("originals not restored")
	}
	checkApplyEntries(t, w.repo, ".git", "a", "src")
	checkApplyEntries(t, filepath.Join(w.repo, "src"), "run")
}

func TestApplyProjectPreservesConcurrentEdits(t *testing.T) {
	requireProjectApply(t)
	for _, name := range []string{"a", "more/sub/new"} {
		t.Run(name, func(t *testing.T) {
			w, files := applyFixture(t)
			err := w.applyProject(files, func() error {
				folderWrite(t, w.repo, name, "other writer")
				return errors.New("journal failed")
			})
			if !errors.Is(err, errApplyPartial) {
				t.Fatalf("partial rollback: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(w.repo, name))
			if err != nil || string(data) != "other writer" {
				t.Fatalf("foreign edit lost: %v %q", err, data)
			}
			checkApplied(t, w.repo, "src/run", "first", 0751)
		})
	}
}

func TestApplyProjectPreservesMetadataEdit(t *testing.T) {
	requireProjectApply(t)
	w, files := applyFixture(t)
	name := filepath.Join(w.repo, "a")
	err := w.applyProject(files, func() error {
		if out, err := exec.Command("/usr/bin/xattr", "-w", "test.sdlc", "concurrent", name).CombinedOutput(); err != nil {
			t.Fatalf("set xattr: %v %s", err, out)
		}
		return errors.New("journal failed")
	})
	if !errors.Is(err, errApplyPartial) {
		t.Fatalf("partial rollback: %v", err)
	}
	if out, err := exec.Command("/usr/bin/xattr", "-p", "test.sdlc", name).CombinedOutput(); err != nil || string(out) != "concurrent\n" {
		t.Fatalf("foreign xattr lost: %v %q", err, out)
	}
}

func TestApplyProjectDisplacedOriginal(t *testing.T) {
	requireProjectApply(t)
	w, files := applyFixture(t)
	root, err := openDirectory(w.repo)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	p := projectFile{path: "a", dir: &runDirectory{dir: root}}
	p.before.sourceFile, p.after.sourceFile = w.config.frozen.files["a"], files["a"]
	p.before.info = checkApplied(t, w.repo, "a", "old", 0600)
	if err := p.stage(); err != nil {
		t.Fatal(err)
	}
	folderWrite(t, w.repo, "a", "raced")
	if err := p.install(); !errors.Is(err, errSourceChanged) {
		t.Fatalf("missed conflict during swap: %v", err)
	}
	if err := p.finish(false); err != nil {
		t.Fatal(err)
	}
	checkApplied(t, w.repo, "a", "raced", 0600)
	checkApplyEntries(t, w.repo, ".git", "a", "src")
}

func TestApplyProjectConflicts(t *testing.T) {
	for _, test := range []string{
		"dirty", "context", "executable", "read only", "new exists", "hard link", "symlink", "parent symlink",
		"nested repository", "case alias", "unicode alias", "candidate alias", "git metadata", "parent traversal", "root replaced", "head changed",
	} {
		t.Run(test, func(t *testing.T) {
			w, files := applyFixture(t)
			run := filepath.Join(w.repo, "src/run")
			var err error
			switch test {
			case "dirty":
				folderWrite(t, w.repo, "src/run", "other")
			case "context":
				files["src/run"] = w.config.frozen.files["src/run"]
				folderWrite(t, w.repo, "src/run", "other")
			case "executable":
				err = os.Chmod(run, 0644)
			case "read only":
				err = os.Chmod(run, 0555)
			case "new exists":
				folderWrite(t, w.repo, "more/sub/new", "other")
			case "hard link":
				err = os.Link(run, filepath.Join(w.repo, "link"))
			case "symlink":
				if err = os.Rename(run, run+".old"); err == nil {
					err = os.Symlink(run+".old", run)
				}
			case "parent symlink":
				err = os.Symlink(filepath.Dir(w.repo), filepath.Join(w.repo, "more"))
			case "nested repository":
				folderWrite(t, w.repo, "src/.git", "gitdir: elsewhere")
			case "case alias":
				folderWrite(t, w.repo, "More/other", "other")
			case "unicode alias":
				folderWrite(t, w.repo, "café/other", "other")
				files["cafe\u0301/new"] = sourceFile{0644, []byte("new")}
			case "candidate alias":
				files["MORE/file"] = sourceFile{0644, []byte("new")}
			case "git metadata":
				files[".Git/test"] = sourceFile{0644, []byte("new")}
			case "parent traversal":
				files["../escape"] = sourceFile{0644, []byte("new")}
			case "root replaced":
				err = os.Rename(w.repo, w.repo+".old")
				if err == nil {
					folderWrite(t, w.repo, "a", "old")
					folderWrite(t, w.repo, "src/run", "first")
					err = os.Chmod(run, 0751)
					folderInit(t, w.repo)
				}
			case "head changed":
				w.config.frozen.head = "earlier"
			}
			if err != nil {
				t.Fatal(err)
			}
			before := checkApplied(t, w.repo, "a", "old", 0600)
			err = w.applyProject(files, func() error { t.Fatal("unexpected commit"); return nil })
			if err == nil || errors.Is(err, errApplyPartial) {
				t.Fatalf("want conflict, got %v", err)
			}
			if !os.SameFile(before, checkApplied(t, w.repo, "a", "old", 0600)) {
				t.Fatal("first file replaced despite conflict")
			}
		})
	}
}

func TestApplyProjectLocked(t *testing.T) {
	requireProjectApply(t)
	w, files := applyFixture(t)
	err := w.applyProject(files, func() error {
		other := *w
		err := other.applyProject(files, func() error { t.Fatal("second apply committed"); return nil })
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("second apply was not locked: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestApplyProjectWorktree(t *testing.T) {
	requireProjectApply(t)
	for _, replaced := range []bool{false, true} {
		w, files := applyFixture(t)
		tree := folderOpen(t, w)
		original, err := tree.snapshot()
		if err != nil {
			t.Fatal(err)
		}
		w.config.frozen = &frozenSnapshot{tree.head, original}
		if replaced {
			a := filepath.Join(w.repo, "a")
			if err := os.Rename(a, a+".old"); err != nil {
				t.Fatal(err)
			}
			folderWrite(t, w.repo, "a", "old")
		}
		err = w.applyProject(files, func() error { return nil })
		if replaced {
			if !errors.Is(err, errSourceChanged) {
				t.Fatalf("replaced input: %v", err)
			}
			checkApplied(t, w.repo, "a", "old", 0600)
		} else if err != nil {
			t.Fatalf("worktree apply: %v", err)
		} else {
			checkApplied(t, w.repo, "a", "updated", 0600)
		}
	}
}

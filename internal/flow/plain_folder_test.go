package flow

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestPlainIgnoreWildcards(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		fold, match   bool
	}{
		{"*.log", "secret.LOG", true, true},
		{"*.log", "secret.LOG", false, false},
		{"x?", "xя", false, false},
		{"x??", "xя", false, true},
		{"**/приватные/*.txt", "app/приватные/файл.txt", false, true},
		{"a[]a]", "a]", false, true},
		{"[[:digit:]]*.go", "4.go", false, true},
		{"foo[[:digit:]]", "foo3", false, true},
		{"x[![:digit:]]", "xY", false, true},
		{"x[![:digit:]]", "x1", false, false},
		{"[\\w].txt", "w.txt", false, true},
		{"[\\w].txt", "a.txt", false, false},
		{"[\\d]", "1", false, false},
		{"[a\\-z]", "-", false, true},
		{"[\\]]", "]", false, true},
		{"a[!b]c", "a/c", false, false},
	} {
		pattern, err := ignorePattern(".", tc.pattern, tc.fold)
		if err != nil || pattern.MatchString(ignoreBytes(tc.name)) != tc.match {
			t.Errorf("%s matched %s incorrectly: %v", tc.pattern, tc.name, err)
		}
	}
}

func TestPlainFolderRulesAndNewPaths(t *testing.T) {
	if linuxPatchOnly {
		t.Skip("plain folder case rules are unsupported on Linux")
	}
	w := folderWorkflow(t)
	folderWrite(t, w.repo, ".gitignore", "/local-only/\n**/scratch/*.go\n*.log\n!visible.log\nitem[0-9].go\n!data/\n")
	folderWrite(t, w.repo, "sub/.gitignore", "tmp?/\n!kept.log\n")
	for _, name := range []string{"local-only/main.go", "sub/local-only/main.go", "scratch/test.go", "sub/scratch/main.go",
		"item1.go", "itemA.go", "sub/tmp1/a.go", "tmp1/a.go", "ignored.log", "visible.log", "sub/kept.log",
		".env", "nested/.git/config", "nested/a.go", "bare/HEAD", "bare/objects/ff", "bare/refs/head", "src/a.go", "!first/ignored.log"} {
		folderWrite(t, w.repo, name, "data")
	}
	if err := os.Symlink(filepath.Join(w.repo, "src"), filepath.Join(w.repo, "link")); err != nil {
		t.Fatal(err)
	}
	tree := folderOpen(t, w)
	want := []string{"itemA.go", "src/a.go", "sub/kept.log", "sub/local-only/main.go", "tmp1/a.go", "visible.log"}
	if got := slices.Sorted(maps.Keys(tree.folder.files)); !slices.Equal(got, want) {
		t.Fatalf("indexed %v, want %v", got, want)
	}
	for _, name := range []string{"new/file.log", "!first/new.log", "sub/tmp8/new.go", "nested/new.go", "bare/new.go", "link/new.go"} {
		w.config.writePaths = map[string][]string{"code": {name}}
		if _, err := tree.snapshot(); !errors.Is(err, errSnapshotPaths) {
			t.Errorf("unsafe write %q: %v", name, err)
		}
	}
	w.config.writePaths = map[string][]string{"code": {"sub/new.go"}}
	if _, err := tree.snapshot(); err != nil {
		t.Fatal(err)
	}
	folderWrite(t, w.repo, "sub/.gitignore", "/new.go\n")
	if _, err := tree.snapshot(); !errors.Is(err, errSnapshotPaths) {
		t.Fatalf("changed .gitignore: %v", err)
	}
}

func TestPlainFolderReplayWithoutGit(t *testing.T) {
	w := folderWorkflow(t)
	const name = "мой файл.go"
	original := sourceFiles{
		name:        {data: []byte("first\r\nwithout newline"), mode: 0755},
		"empty.txt": {data: []byte("remove\n"), mode: 0644},
	}
	files := sourceFiles{
		name:                     {data: []byte("first\r\nизменение"), mode: 0755},
		"empty.txt":              {mode: 0644},
		"new folder/ещё файл.md": {data: []byte("text\n"), mode: 0644},
		"new.txt":                {mode: 0644},
	}
	attempt := filepath.Join(filepath.Dir(w.repo), "attempt")
	if err := os.Mkdir(attempt, 0700); err != nil {
		t.Fatal(err)
	}
	if err := materialize(filepath.Join(attempt, "tree"), files); err != nil {
		t.Fatal(err)
	}
	start := startProcess
	defer func() { startProcess = start }()
	startProcess = func(cmd *exec.Cmd) error {
		if cmd.Path != "/usr/bin/diff" && cmd.Path != "/usr/bin/patch" {
			t.Fatalf("unexpected command on plain folder: %s", cmd.Path)
		}
		return start(cmd)
	}
	folderOpen(t, w)
	patch, err := w.replay(attempt, original, files)
	if err != nil {
		t.Fatal(err)
	}
	// Внешняя проверка совместимости сохранённого патча с git apply -p1.
	replay := filepath.Join(attempt, "git-replay")
	if err = materialize(replay, original); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(gitCommand, "apply", "--no-index", "-p1", "-")
	cmd.Dir, cmd.Env, cmd.Stdin = replay, gitEnv(replay), bytes.NewReader(patch)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("external replay: %v %s\n%s", err, data, patch)
	}
	if err = verifyTree(replay, files, w.config.inputLimit); err != nil {
		t.Fatal(err)
	}
}

package flow

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"sdlc-flow/internal/projectpath"
)

func folderWorkflow(t *testing.T) *workflow {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := defaultAutomatic()
	p.roots = []string{"."}
	w := &workflow{ctx: t.Context(), repo: filepath.Join(root, "Проект с пробелами"), out: filepath.Join(root, "out"),
		config: &config{raw: object{}, automatic: &p, timeout: 5 * time.Second, fileLimit: 16, inputLimit: 1 << 20, outputLimit: 1 << 20, allowSingleWriter: true}}
	if err = os.Mkdir(w.repo, 0700); err != nil {
		t.Fatal(err)
	}
	return w
}

func folderWrite(t *testing.T, root, name, data string) {
	t.Helper()
	file := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func folderInit(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command(gitCommand, "init", "-q", "--template=")
	cmd.Dir, cmd.Env = dir, gitEnv(dir)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture init: %v %s", err, output)
	}
}

func folderOpen(t *testing.T, w *workflow) *headTree {
	t.Helper()
	tree, err := w.openFolderTree()
	if err != nil {
		t.Fatal(err)
	}
	w.autoTree = tree
	return tree
}

func TestFolderDryRunAndEmpty(t *testing.T) {
	w := folderWorkflow(t)
	w.out = ""
	alias := filepath.Join(filepath.Dir(w.repo), "alias")
	if err := os.Symlink(w.repo, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", alias)
	start := startProcess
	defer func() { startProcess = start }()
	var temporary []string
	startProcess = func(cmd *exec.Cmd) error {
		for _, arg := range cmd.Args {
			if dir, ok := strings.CutPrefix(arg, "--git-dir="); ok {
				real, err := filepath.EvalSymlinks(dir)
				if err != nil || projectpath.Under(real, w.repo) {
					t.Fatalf("unsafe temporary path %q: %v", dir, err)
				}
				temporary = append(temporary, dir)
			}
		}
		return start(cmd)
	}
	tree := folderOpen(t, w)
	if !strings.HasPrefix(tree.head, "folder-") || len(tree.folder.files) != 0 {
		t.Fatal("expected empty folder index")
	}
	receipt, files, err := prepareReceipt(tree, pathSelection{scenario: "default", code: []string{"docs/Пример задачи.md"}})
	if err != nil || receipt["issue"] != "" || len(files) != 0 {
		t.Fatalf("empty folder: %v %v", receipt, err)
	}
	if len(temporary) == 0 {
		t.Fatal("no private Git directory")
	}
	for _, dir := range temporary {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("temporary Git directory left behind")
		}
	}
	entries, err := os.ReadDir(w.repo)
	if err != nil || len(entries) != 0 {
		t.Fatal("source folder modified")
	}
}

// Собираем индекс v2 вручную, чтобы проверить отслеживаемые пути и gitlink
// без git add, коммитов и объектов Git
func fixtureIndex(t *testing.T, root string, modes map[string]uint32) {
	t.Helper()
	var index bytes.Buffer
	index.WriteString("DIRC\x00\x00\x00\x02")
	binary.Write(&index, binary.BigEndian, uint32(len(modes)))
	for _, name := range slices.Sorted(maps.Keys(modes)) {
		entry := make([]byte, (62+len(name)+8)&^7)
		binary.BigEndian.PutUint32(entry[24:], modes[name])
		entry[40] = 1
		binary.BigEndian.PutUint16(entry[60:], uint16(len(name)))
		copy(entry[62:], name)
		index.Write(entry)
	}
	sum := sha1.Sum(index.Bytes())
	index.Write(sum[:])
	folderWrite(t, root, ".git/index", index.String())
}

func TestFolderGitSubdirectory(t *testing.T) {
	w := folderWorkflow(t)
	root := w.repo
	folderInit(t, root)
	folderWrite(t, root, "outside.go", "outside")
	folderWrite(t, root, ".gitignore", "*.ignore\nignored/\n")
	const sub = "Рабочая папка"
	w.repo = filepath.Join(root, sub)
	for _, name := range []string{"код с пробелом.go", "new.go", "tracked.ignore", "plain.ignore", "ignored/a", "module/data"} {
		folderWrite(t, w.repo, name, "working: "+name)
	}
	fixtureIndex(t, root, map[string]uint32{sub + "/код с пробелом.go": 0100644, sub + "/tracked.ignore": 0100644, sub + "/module": 0160000})
	tree := folderOpen(t, w)
	pack, entries, err := w.firstDiscoveryPack()
	if err != nil || !slices.Equal(pack["path_hints"].([]string), []string{"new.go", "код с пробелом.go"}) {
		t.Fatalf("unexpected hints: %v %v", pack, err)
	}
	found, err := searchSources(tree, entries, w.available, w.config.automatic)
	if err != nil || len(found) != 2 || string(found["код с пробелом.go"]) != "working: код с пробелом.go" {
		t.Fatalf("unexpected search: %v %v", found, err)
	}
	for _, name := range []string{"tracked.ignore", "added.ignore", "ignored/new.go", "module/new.go"} {
		w.config.writePaths = map[string][]string{"code": {name}}
		if _, err = tree.snapshot(); !errors.Is(err, errSnapshotPaths) {
			t.Errorf("target %q: %v", name, err)
		}
	}
	folderWrite(t, root, ".git/index", "broken")
	if _, err := w.openFolderTree(); err == nil {
		t.Fatal("broken index accepted")
	}
}

func TestFolderDiscoveryLimits(t *testing.T) {
	for _, raw := range []string{"-1", "7", "1.5"} {
		if _, err := parseAutomatic(object{"roots": []any{"."}, "max_requests": json.Number(raw)}); err == nil {
			t.Errorf("accepted max_requests=%s", raw)
		}
	}
	w := folderWorkflow(t)
	w.task = "Измени `z.go`"
	for _, name := range []string{"a.go", "sub/z.go", "blocked/z.go"} {
		folderWrite(t, w.repo, name, "data")
	}
	for _, n := range []string{"0", "1", "6"} {
		p, err := parseAutomatic(object{"roots": []any{"."}, "exclude": []any{"blocked"}, "max_candidates": json.Number("1"), "max_requests": json.Number(n)})
		if err != nil {
			t.Fatal(err)
		}
		w.config.automatic = p
		folderOpen(t, w)
		pack, _, err := w.firstDiscoveryPack()
		if err != nil || pack["remaining_requests"] != int(n[0]-'0') || !slices.Equal(pack["path_hints"].([]string), []string{"sub/z.go"}) || w.available["blocked/z.go"] {
			t.Fatalf("unexpected first pack: %v %v", pack, err)
		}
	}
	w.config.automatic.index = 1
	if _, err := w.openFolderTree(); !errors.Is(err, errSnapshotLimit) {
		t.Fatal("index limit not enforced", err)
	}
}

func TestFolderRefusesUnsafePaths(t *testing.T) {
	w := folderWorkflow(t)
	folderWrite(t, w.repo, ".gitignore", "denied/\n*.ignored\n")
	for _, name := range []string{"a.go", ".env", ".omp/key", ".codex/config", ".claude/prompt", ".hidden/file", "cache/file", "vendor/a.go", "denied/x", "old.ignored", "config.pem", "linked", "other/project.go"} {
		folderWrite(t, w.repo, name, "data")
	}
	folderInit(t, filepath.Join(w.repo, "other"))
	if err := os.Link(filepath.Join(w.repo, "linked"), filepath.Join(w.repo, "again")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(w.repo), filepath.Join(w.repo, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.go", filepath.Join(w.repo, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(w.repo, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	tree := folderOpen(t, w)
	if !slices.Equal(slices.Sorted(maps.Keys(tree.folder.files)), []string{"a.go"}) {
		t.Fatalf("unsafe index: %v", slices.Sorted(maps.Keys(tree.folder.files)))
	}
	for _, name := range []string{"A.go", "alias", "linked", "pipe", "old.ignored", "new.ignored", "denied/new", ".codex/new", ".git/config", "escape/out", "other/new", "vendor/new", "../outside"} {
		w.config.writePaths = map[string][]string{"code": {name}}
		if _, err := tree.snapshot(); !errors.Is(err, errSnapshotPaths) {
			t.Errorf("unsafe write %q: %v", name, err)
		}
	}
}

func TestFolderFrozenSource(t *testing.T) {
	w := folderWorkflow(t)
	folderInit(t, w.repo)
	folderWrite(t, w.repo, "src/main.go", "source")
	folderWrite(t, w.repo, "extra.go", "read only")
	tree := folderOpen(t, w)
	if _, _, err := w.firstDiscoveryPack(); err != nil {
		t.Fatal(err)
	}
	s := pathSelection{scenario: "default", input: []string{"src/main.go"}, code: []string{"src/main.go"}, tests: []string{"src/new_test.go"}}
	receipt, files, err := prepareReceipt(tree, s)
	if err != nil || receipt["issue"] != "" {
		t.Fatalf("snapshot: %v %v", receipt, err)
	}
	w.config.frozen = &frozenSnapshot{tree.head, files}
	if err = tree.verifySource(); err != nil {
		t.Fatal(err)
	}
	remaining := w.config.inputLimit
	if extra, err := tree.readContext([]string{"extra.go"}, w.available, stringSet{}, &remaining); err != nil || len(extra) != 1 || len(files) != 1 {
		t.Fatalf("read-only context: %v %v", extra, err)
	}
	folderWrite(t, w.repo, "unrelated", "new")
	if err = tree.verifySource(); err != nil {
		t.Fatal("unrelated change refused", err)
	}
	folderWrite(t, w.repo, "src/new_test.go", "now exists")
	if tree.verifySource() == nil {
		t.Fatal("new target appeared")
	}
	if err = os.Remove(filepath.Join(w.repo, "src/new_test.go")); err != nil {
		t.Fatal(err)
	}
	folderWrite(t, w.repo, "src/main.go", "edited")
	if tree.verifySource() == nil {
		t.Fatal("changed source accepted")
	}
	start := startProcess
	defer func() { startProcess = start }()
	startProcess = func(*exec.Cmd) error { t.Fatal("frozen snapshot invoked Git"); return nil }
	head, frozen, err := w.snapshot(false)
	if err != nil || head != tree.head || string(frozen["src/main.go"].data) != "source" {
		t.Fatalf("frozen input: %v %v", head, err)
	}
	if (*headTree)(nil).verifySource() != nil || w.openHeadTree("legacy").verifySource() != nil {
		t.Fatal("non-folder verification must be a no-op")
	}
}

func TestFolderParentReplaced(t *testing.T) {
	w := folderWorkflow(t)
	folderWrite(t, w.repo, "src/file", "text")
	tree := folderOpen(t, w)
	src := filepath.Join(w.repo, "src")
	if err := os.Rename(src, src+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(src+".old/file", src+"/file"); err != nil {
		t.Fatal(err)
	}
	w.config.writePaths = map[string][]string{"code": {"src/new"}}
	if _, err := tree.snapshot(); !errors.Is(err, errSnapshotPaths) {
		t.Fatal("parent of new target replaced", err)
	}
	entry, _ := tree.lookup("src/file")
	if _, err := tree.readBlob(entry, 100); !errors.Is(err, errSnapshotPaths) {
		t.Fatal("parent of file replaced", err)
	}
}

func TestFolderReadPolicy(t *testing.T) {
	w := folderWorkflow(t)
	for name, data := range map[string]string{"ok": "text", "large": strings.Repeat("x", 65), "binary": "\x00", "unsafe": "-----BEGIN PRIVATE KEY-----"} {
		folderWrite(t, w.repo, name, data)
	}
	w.config.automatic.fileBytes = 64
	tree := folderOpen(t, w)
	_, entries, err := w.firstDiscoveryPack()
	if err != nil || w.available["large"] {
		t.Fatal("large file in scope", err)
	}
	found, err := searchSources(tree, entries, w.available, w.config.automatic)
	if err != nil || len(found) != 1 || string(found["ok"]) != "text" {
		t.Fatal("unsafe search result", err)
	}
	for _, name := range []string{"unsafe", "binary", "large"} {
		remaining := 100
		if _, err := tree.readContext([]string{name}, w.available, stringSet{}, &remaining); err == nil {
			t.Errorf("unsafe context %q", name)
		}
		w.config.inputPaths = []string{name}
		if _, err := tree.snapshot(); !errors.Is(err, errSnapshotPaths) {
			t.Errorf("unsafe snapshot %q: %v", name, err)
		}
	}
}

func TestFolderSingleWriter(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		w := folderWorkflow(t)
		c := w.config
		c.allowSingleWriter = enabled
		tree := folderOpen(t, w)
		for _, tc := range []struct {
			code, tests []string
			allowed     bool
		}{
			{nil, nil, false},
			{[]string{"README.md"}, nil, enabled},
			{nil, []string{"new_test.go"}, enabled},
			{[]string{"code.go"}, []string{"x_test.go"}, true},
			{[]string{"a.go"}, []string{"a.go"}, false},
		} {
			s := pathSelection{scenario: "default", code: tc.code, tests: tc.tests}
			if automaticSelectionAllowed(c, s) != tc.allowed {
				t.Errorf("unexpected scope %+v with allowSingleWriter=%v", tc, enabled)
			}
			receipt, _, err := prepareReceipt(tree, s)
			if err != nil || (receipt["issue"] == "") != tc.allowed {
				t.Errorf("receipt %+v with allowSingleWriter=%v: %v %v", tc, enabled, receipt, err)
			}
		}
		w.autoTree = nil
		receipt, _, err := prepareReceipt(tree, pathSelection{scenario: "default", code: []string{"README.md"}})
		if err != nil || receipt["issue"] != "paths" {
			t.Fatal("manual preparation allowed one writer")
		}
	}
	answer := object{"status": "ok", "findings": []any{"docs"}, "read": []any{}, "code": []any{"README.md"}, "tests": []any{}}
	if _, _, err := parseDiscovery(answer, false); err != nil {
		t.Fatal(err)
	}
	answer["code"] = []any{}
	if _, _, err := parseDiscovery(answer, true); err == nil {
		t.Fatal("empty write lists accepted")
	}
}

func TestFolderNarrowIndex(t *testing.T) {
	w := folderWorkflow(t)
	folderInit(t, w.repo)
	p := w.config.automatic
	p.index = 2
	p.roots = []string{"pkg/11", "pkg/*"}
	folderWrite(t, w.repo, "pkg/11/visible", "one")
	folderWrite(t, w.repo, "pkg/*/literal", "two")
	folderWrite(t, w.repo, "pkg/11/.gitignore", "*.ignore\n")
	folderWrite(t, w.repo, "pkg/11/tracked.ignore", "ignored")
	fixtureIndex(t, w.repo, map[string]uint32{"pkg/11/tracked.ignore": 0100644})
	for i := range 40 {
		folderWrite(t, w.repo, "pkg/110/long-unrelated-filename-"+strconv.Itoa(i), "outside")
	}
	tree := folderOpen(t, w)
	if !slices.Equal(slices.Sorted(maps.Keys(tree.folder.files)), []string{"pkg/*/literal", "pkg/11/visible"}) {
		t.Fatalf("unexpected files: %v", slices.Sorted(maps.Keys(tree.folder.files)))
	}
	p.roots = []string{"."}
	if _, err := w.openFolderTree(); !errors.Is(err, errSnapshotLimit) {
		t.Fatalf("raw output limit: %v", err)
	}
}

func TestFolderNarrowBlockedAncestor(t *testing.T) {
	w := folderWorkflow(t)
	folderInit(t, w.repo)
	fixtureIndex(t, w.repo, map[string]uint32{"pkg/module": 0160000, "pkg/link": 0120000})
	for _, parent := range []string{"module", "link", "nested", "safe"} {
		folderWrite(t, w.repo, "pkg/"+parent+"/src/file", "test")
	}
	folderInit(t, filepath.Join(w.repo, "pkg/nested"))
	if err := os.Symlink("safe", filepath.Join(w.repo, "pkg/alias")); err != nil {
		t.Fatal(err)
	}
	w.config.automatic.roots = []string{"pkg/module/src", "pkg/link/src", "pkg/nested/src", "pkg/alias/src", "pkg/safe/src"}
	tree := folderOpen(t, w)
	if !slices.Equal(slices.Sorted(maps.Keys(tree.folder.files)), []string{"pkg/safe/src/file"}) {
		t.Fatal("blocked ancestor visible", slices.Sorted(maps.Keys(tree.folder.files)))
	}
	for _, parent := range []string{"module", "link", "nested", "alias"} {
		w.config.writePaths = map[string][]string{"code": {"pkg/" + parent + "/src/new"}}
		if _, err := tree.snapshot(); !errors.Is(err, errSnapshotPaths) {
			t.Errorf("unsafe write under %s: %v", parent, err)
		}
	}
}

func TestFolderScenarioOutsideRoots(t *testing.T) {
	w := folderWorkflow(t)
	w.config.automatic.roots = []string{"src", "tests"}
	w.config.scenarios = []scenario{{id: "node", script: "test", marker: "node:test"}}
	folderWrite(t, w.repo, "package.json", `{"scripts":{"test":"node --test"}}`)
	folderWrite(t, w.repo, "AGENTS.md", "Run node:test")
	folderWrite(t, w.repo, "src/app.js", "code")
	tree := folderOpen(t, w)
	scenarioID, err := chooseScenario(tree, "")
	if err != nil || scenarioID != "node" {
		t.Fatalf("scenario: %q, %v", scenarioID, err)
	}
	pack, entries, err := w.firstDiscoveryPack()
	if err != nil || len(entries) != 1 || !slices.Equal(pack["path_hints"].([]string), []string{"src/app.js"}) {
		t.Fatalf("selector disclosed: %v, %v", pack, err)
	}
	for _, name := range []string{"AGENTS.md", "package.json"} {
		remaining := w.config.inputLimit
		if _, err := tree.readContext([]string{name}, w.available, stringSet{}, &remaining); err == nil {
			t.Fatalf("selector readable: %s", name)
		}
	}
	w.config.automatic.exclude = []string{"AGENTS.md"}
	if id, err := chooseScenario(tree, ""); id != "" || err != nil {
		t.Fatal("excluded selector matched", id, err)
	}
	w.config.automatic.exclude = nil
	folderWrite(t, w.repo, ".gitignore", "package.json\n")
	if id, err := chooseScenario(tree, ""); id != "" || err != nil {
		t.Fatal("ignored selector matched", id, err)
	}
}

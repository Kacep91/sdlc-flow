package flow

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sdlc-flow/configs"
)

func TestStartOptions(t *testing.T) {
	got, err := parseStart([]string{"--task=-", "мой проект", "--config", "my profile", "--out=out 1", "--committed", "--patch-only", "--dry-run", "--quiet", "--plain"})
	if err != nil || got != (startOptions{dir: "мой проект", task: "-", config: "my profile", out: "out 1", committed: true, patchOnly: true, dryRun: true, quiet: true, plain: true}) {
		t.Fatalf("%+v %v", got, err)
	}
	for _, args := range [][]string{
		{""}, {"--"}, {"--t", "-"}, {"--task"}, {"--task", "--plain"}, {"--config="}, {"--out", ""}, {"--plain=false"},
		{"--quiet", "--quiet"}, {"--config=a", "--config=b"}, {"dir", "private text"}, {"--private=value"},
		{"--patch"}, {"--patch-only=false"}, {"--patch-only", "--patch-only"},
	} {
		if _, err := parseStart(args); err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("expected a safe refusal for %q, got %v", args, err)
		}
	}
}

func TestStartDocsFlag(t *testing.T) {
	for _, args := range [][]string{{"--docs", "--docs"}, {"--docs=true"}, {"--doc"}} {
		if _, err := parseStart(args); err == nil {
			t.Error("приняты параметры", args)
		}
	}
	opts, err := parseStart([]string{"--docs", "--committed", "--patch-only", "--out=/new", "--retry-from=/old", "--restart"})
	if err != nil || opts.dir != "." || !opts.docs || !opts.deferQuestions || !opts.restart {
		t.Fatal(opts, err)
	}
	base := []string{"run", "--repo=r", "--task=t", "--config=c", "--out=o"}
	for _, flags := range [][]string{{"--docs"}, {"--prepared=p", "--docs"}, {"--auto", "--prepared=p", "--docs"},
		{"--auto", "--unborn-fixture", "--docs"}, {"--auto", "--docs", "--docs"}, {"--auto", "--docs=1"}, {"--auto", "--doc"}} {
		if _, err := parseCLI(slices.Concat(base, flags)); err == nil {
			t.Error("приняты параметры run", flags)
		}
	}
	for _, flags := range [][]string{{"--auto", "--docs"}, {"--docs", "--auto", "--worktree", "--bundle=b", "--interactive"}} {
		args, err := parseCLI(slices.Concat(base, flags))
		if err != nil || !args.docs || !args.auto || args.patchOnly {
			t.Fatal(args, err)
		}
	}
	if !privateCLIArgs([]string{"run", "--docs"}) || !strings.Contains(runUsage, "--docs") || !strings.Contains(help, "--docs") {
		t.Fatal("проверьте приватность и справку для --docs")
	}
	if out, diag := startOutput(t, 3, "", "run", "--docs=private"); out != "" || strings.Contains(diag, "private") {
		t.Fatal(out, diag)
	}
}

func TestStartDocsRetryRequiresSameMode(t *testing.T) {
	profile := []byte(configs.DefaultProfile)
	for _, docs := range []bool{false, true} {
		old, lease := deferredFixture(t)
		opts := startOptions{docs: docs, deferQuestions: true}
		old.deferred = opts.deferredRun([]byte(old.task), profile)
		if !docs && old.deferred.profileHash != deferredHash(profile) {
			t.Fatal("изменился хеш обычного профиля")
		}
		if _, err := old.finishRun("stopped", ""); err != nil {
			t.Fatal(err)
		}
		lease.Close()
		startOutput(t, 0, "1", "ci", "answer", "--out", old.out, "--id", old.question.id)
		for _, restart := range []bool{false, true} {
			for _, retryDocs := range []bool{!docs, docs} {
				retry := startOptions{docs: retryDocs, deferQuestions: true, retryFrom: old.out, restart: restart}
				next := deferredRetry(t, old)
				next.deferred = retry.deferredRun([]byte(old.task), profile)
				if err := next.retryDeferred(false); (err == nil) != (retryDocs == docs) {
					t.Fatal("неверная проверка режима при повторе", docs, retryDocs, restart, err)
				}
			}
		}
	}
}

func TestStartPatchOnly(t *testing.T) {
	base := []string{"run", "--repo=r", "--task=t", "--config=c", "--out=o"}
	for _, mode := range [][]string{nil, {"--auto"}, {"--auto", "--worktree"}, {"--prepared=p"}, {"--unborn-fixture"}} {
		for _, flags := range [][]string{nil, {"--patch-only"}} {
			args := slices.Concat(base, mode, flags)
			got, err := parseCLI(args)
			if err != nil || got.patchOnly != (len(flags) != 0) || got.worktree != slices.Contains(mode, "--worktree") {
				t.Errorf("%v: %+v %v", args, got, err)
			}
		}
	}
	for _, flags := range [][]string{{"--patch"}, {"--patch-only="}, {"--patch-only=true"}, {"--patch-only", "--worktree"}} {
		if _, err := parseCLI(slices.Concat(base, flags)); err == nil {
			t.Errorf("accepted %v", flags)
		}
	}
	if _, err := parseCLI([]string{"prepare", "--repo=r", "--task=t", "--config=c", "--prepared=p", "--patch-only"}); err == nil {
		t.Fatal("prepare accepted --patch-only")
	}
	help := [][]string{{"--help"}, {"start", "--help"}}
	if !linuxPatchOnly {
		help = append(help, []string{"run", "--help"})
	}
	for _, args := range help {
		out, diag := startOutput(t, 0, "", args...)
		if diag != "" || !strings.Contains(out, "--patch-only") ||
			(!linuxPatchOnly && !strings.Contains(out, "применяет изменения")) {
			t.Fatal(out, diag)
		}
	}
	if linuxPatchOnly {
		out, diag := startOutput(t, 0, "", "run", "--help")
		if diag != "" || !strings.Contains(out, "Linux") || strings.Contains(out, "применяет изменения") {
			t.Fatal(out, diag)
		}
	}
	for _, args := range [][]string{{"start", "--patch-only=1", "--quiet"}, {"run", "--patch-only=1", "--quiet"}, {"run", "--patch-only", "--quiet", "--help"}} {
		want := 3
		if slices.Contains(args, "--help") {
			want = 0
		}
		if out, diag := startOutput(t, want, "", args...); out+diag != "" {
			t.Fatal(out, diag)
		}
	}
}

func TestStartWorktreeFlag(t *testing.T) {
	base := []string{"run", "--repo=r", "--task=t", "--config=c", "--out=o"}
	for _, flags := range [][]string{{"--worktree"}, {"--committed"}, {"--auto", "--committed", "--worktree"}, {"--auto", "--work"}, {"--auto", "--worktree=1"}, {"--auto", "--prepared=p", "--worktree"}, {"--auto", "--unborn-fixture", "--worktree"}} {
		if _, err := parseCLI(slices.Concat(base, flags)); err == nil {
			t.Errorf("accepted %v", flags)
		}
	}
	args := append(base, "--auto", "--worktree")
	got, err := parseCLI(args)
	if err != nil || !got.worktree || !privateCLIArgs([]string{"run", "--worktree"}) {
		t.Fatal(got, err)
	}
	if got, err = parseCLI(append(base, "--auto", "--committed")); err != nil || got.worktree || !got.committed {
		t.Fatal(got, err)
	}
	if got, err = parseCLI(append(base, "--auto")); err != nil || got.worktree || got.committed {
		t.Fatal("automatic source must be detected", err)
	}
	usage, _, _ := strings.Cut(runUsage, "\n")
	if !strings.HasPrefix(usage, "usage: sdlc run ") || !strings.Contains(usage, "--worktree]") || !strings.Contains(help, "--worktree") {
		t.Fatal(usage)
	}
	for _, args := range [][]string{{"run", "--quiet"}, {"run", "--quiet=1"}, {"run", "--unknown", "--quiet"}, {"run", "--quiet", "--worktree", "--auto"}} {
		out, diagnostics := startOutput(t, 3, "", args...)
		if out+diagnostics != "" {
			t.Fatalf("quiet diagnostics %q %q", out, diagnostics)
		}
	}
}

func startOutput(t *testing.T, want int, input string, args ...string) (string, string) {
	t.Helper()
	return captureOutput(t, want, input, func() int { return cli(t.Context(), args) })
}

func captureOutput(t *testing.T, want int, input string, run func() int) (string, string) {
	t.Helper()
	tmp := t.TempDir()
	stream := func() *os.File {
		f, err := os.CreateTemp(tmp, "stream")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	in, out, diag := stream(), stream(), stream()
	if _, err := in.WriteString(input); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = in, out, diag
	defer func() { os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr }()
	code := run()
	stdout, err := os.ReadFile(out.Name())
	stderr, diagErr := os.ReadFile(diag.Name())
	if err != nil || diagErr != nil || code != want || strings.ContainsAny(string(stderr), "\r\x1b") {
		t.Fatalf("exit %d want %d, errors %v %v, diagnostics %q", code, want, err, diagErr, stderr)
	}
	return string(stdout), string(stderr)
}

func startFixture(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("SDLC_CONFIG", "")
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("PATH", root)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(root, "pi-dir"))
	original := startProcess
	t.Cleanup(func() { startProcess = original })
	startProcess = func(cmd *exec.Cmd) error {
		if cmd.Path != gitCommand {
			return errors.New("private provider error")
		}
		return original(cmd)
	}
	for _, dir := range []string{"run", "-проект"} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("private file"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestStartDryRun(t *testing.T) {
	if linuxPatchOnly {
		t.Skip("dry-run preview uses a plain folder fixture unavailable on Linux")
	}
	startFixture(t)
	for _, args := range [][]string{{"./run", "--dry-run", "--task=missing"}, {"start", "--plain", "--dry-run", "--patch-only", "--", "-проект"}} {
		out, diag := startOutput(t, 0, "private task", args...)
		if out != "" || strings.Contains(diag, "private") {
			t.Fatal(out, diag)
		}
		mode := "применить изменения"
		if slices.Contains(args, "--patch-only") {
			mode = "только патч"
		}
		for _, label := range []string{mode, "рабочая папка", "Доступно путей · 1", "Модели", "Тесты проекта не запускаются", "checks"} {
			if !strings.Contains(diag, label) {
				t.Errorf("missing %q in %s", label, diag)
			}
		}
	}
	if err := os.WriteFile("broken.json", []byte("private text"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, diag := startOutput(t, 3, "", "./run", "--config=broken.json", "--dry-run"); out != "" || !strings.Contains(diag, "JSON") || strings.Contains(diag, "private text") {
		t.Fatal(out, diag)
	}
	for _, args := range [][]string{
		{"missing"}, {"missing/.."}, {"run/README.md"}, {"start", "run", "--committed", "--dry-run"},
		{"./run", "--config=missing"}, {"./run", "--out=run/new"}, {"./run", "--task=missing"},
		{"./run", "--out=-проект"}, {"./run", "--out=missing/../out"},
	} {
		out, diag := startOutput(t, 3, "private task", args...)
		if out != "" || diag == "" || strings.Contains(diag, "private") {
			t.Fatal(out, diag)
		}
	}
	if _, err := os.Lstat("state"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected state directory")
	}
	if entries, err := os.ReadDir("run"); err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
}

func TestStartDocsDirectoryAndDryRun(t *testing.T) {
	if linuxPatchOnly {
		t.Skip("documentation mode is disabled on Linux")
	}
	startFixture(t)
	if err := os.Rename("run", "docs"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"docs", "--dry-run"}, {"docs", "--docs", "--dry-run"}, {"start", "--docs", "docs", "--dry-run"}} {
		out, diag := startOutput(t, 0, "private", args...)
		docs := slices.Contains(args, "--docs")
		if out != "" || strings.Contains(diag, "private") || !strings.Contains(diag, "применить изменения") ||
			strings.Contains(diag, " · документация") != docs || strings.Contains(diag, "Автор документации · ") != docs ||
			strings.Contains(diag, "  Код · ") == docs || strings.Contains(diag, "  Тесты · ") == docs ||
			strings.Contains(diag, "локальные ссылки в Markdown") != docs {
			t.Fatal(args, out, diag)
		}
	}
	if out, diag := startOutput(t, 0, "", "docs", "--docs", "--dry-run", "--quiet"); out+diag != "" {
		t.Fatal(out, diag)
	}
	if _, err := os.Lstat("state"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("при просмотре создана папка запуска")
	}
}

func TestStartDocsAllowsOneWriterWithoutChangingProfile(t *testing.T) {
	if linuxPatchOnly {
		t.Skip("documentation mode is disabled on Linux")
	}
	root := startFixture(t)
	raw, err := strictJSON([]byte(configs.DefaultProfile))
	if err != nil {
		t.Fatal(err)
	}
	profile := raw.(object)
	delete(profile, "automatic")
	profile["allow_single_writer"] = false
	profile["write_paths"] = object{"code": []string{"README.md"}, "tests": []string{}}
	data := jsonLine(profile)
	if err := os.WriteFile("profile.json", data, 0600); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "run")
	opts := startOptions{config: "profile.json", docs: true}
	_, got, c, err := opts.loadProfile(repo)
	if err != nil || !c.docs || !c.allowSingleWriter || c.raw["allow_single_writer"] != false || string(got) != string(data) {
		t.Fatal("режим документации изменил профиль или требует второго автора", err)
	}
	if _, _, _, err := loadStartProfile(repo, opts.config); err == nil {
		t.Fatal("обычный запуск принял профиль без второго автора")
	}
	startOutput(t, 0, "", "./run", "--docs", "--config=profile.json", "--dry-run")
	// Без automatic.roots запуск дойдет до вызова модели, только если режим учтен при проверке write_paths
	out, diag := startOutput(t, 3, "Обнови README.md", "./run", "--docs", "--config=profile.json")
	if out != "" || !strings.Contains(diag, "новые локальные ссылки") || !strings.Contains(diag, "pi") {
		t.Fatal(out, diag)
	}
	profile["docs"] = true
	if _, err := parseProfile(profile, true); err == nil {
		t.Fatal("режим документации удалось включить через профиль")
	}
}

func TestStartPrivateInputs(t *testing.T) {
	if linuxPatchOnly {
		t.Skip("start without --committed --patch-only is rejected on Linux")
	}
	root := startFixture(t)
	task := "личная задача\nвторая строка\n"
	if err := os.WriteFile("мой текст", []byte(task), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("профиль", []byte(configs.DefaultProfile), 0600); err != nil {
		t.Fatal(err)
	}
	out, diag := startOutput(t, 3, task, "./run", "--out", "my out", "--task", "-")
	if out != "" || strings.Contains(diag, "личная") || strings.Contains(diag, "private provider") || !strings.Contains(diag, "pi") ||
		strings.Count(diag, filepath.Join(root, "my out", journalName)) != 1 {
		t.Fatal(out, diag)
	}
	out, diag = startOutput(t, 3, "", "start", "run", "--task=мой текст", "--config=профиль", "--out=patch", "--patch-only", "--quiet")
	if out+diag != "" {
		t.Fatal(out, diag)
	}
	for path, apply := range map[string]bool{"my out": true, "patch": false} {
		journal, err := os.Open(filepath.Join(path, journalName))
		if err != nil {
			t.Fatal(err)
		}
		var first object
		err = json.NewDecoder(journal).Decode(&first)
		journal.Close()
		if err != nil || first["stage"] != "run" || first["event"] != "started" || first["apply_changes"] != apply {
			t.Fatal(first, err)
		}
	}
	parents, err := filepath.Glob("state/sdlc/runs/*")
	if err != nil || len(parents) != 2 {
		t.Fatal(parents, err)
	}
	for _, dir := range parents {
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0700 {
			t.Fatal(info, err)
		}
		for name, want := range map[string]string{"task.txt": task, "config.json": configs.DefaultProfile} {
			_, got, err := readPrivateInput(filepath.Join(root, dir, name), filepath.Join(root, "run"), profileLimit)
			if err != nil || string(got) != want {
				t.Fatalf("invalid private %s: %v", name, err)
			}
		}
	}
}

func TestStartReplacedDirectory(t *testing.T) {
	if linuxPatchOnly {
		t.Skip("run is unavailable on Linux")
	}
	startFixture(t)
	repo, info, err := startRepo("run")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(repo, repo+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	args := cliArgs{repoInfo: info, values: map[string]string{"repo": repo}}
	if _, err := runCLI(t.Context(), args); !errors.Is(err, errSourceChanged) {
		t.Fatalf("expected refusal before reading inputs, got %v", err)
	}
}

func TestStartUnsafeStorage(t *testing.T) {
	root := startFixture(t)
	repo := filepath.Join(root, "run")
	if err := os.Symlink(repo, "alias"); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{repo, filepath.Join(root, "alias")} {
		t.Setenv("HOME", dir)
		for _, xdg := range []string{"", filepath.Join(dir, "state")} {
			t.Setenv("XDG_STATE_HOME", xdg)
			if _, _, err := startStorage(repo, ""); err == nil {
				t.Fatal("unsafe home accepted")
			}
		}
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "safe"))
		if _, _, err := startStorage(repo, filepath.Join(dir, "out")); err == nil {
			t.Fatal("unsafe out accepted")
		}
	}
	if entries, err := os.ReadDir(repo); err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
}

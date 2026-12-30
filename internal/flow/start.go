package flow

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"sdlc-flow/internal/projectpath"
)

type startOptions struct {
	dir, task, config, out, retryFrom                string
	deferQuestions, restart, docs                    bool
	committed, patchOnly, dryRun, plain, quiet, help bool
}

func parseStart(args []string) (startOptions, error) {
	var opts startOptions
	paths := map[string]*string{"--task": &opts.task, "--config": &opts.config, "--out": &opts.out, "--retry-from": &opts.retryFrom}
	flags := map[string]*bool{"--committed": &opts.committed, "--patch-only": &opts.patchOnly, "--dry-run": &opts.dryRun,
		"--defer-questions": &opts.deferQuestions, "--restart": &opts.restart, "--docs": &opts.docs,
		"--plain": &opts.plain, "--quiet": &opts.quiet, "-h": &opts.help, "--help": &opts.help}
	seen := stringSet{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		literal := arg == "--"
		if literal {
			i++
			if i != len(args)-1 {
				return opts, errors.New("После -- укажите один путь к папке проекта")
			}
			arg = args[i]
		}
		if literal || !strings.HasPrefix(arg, "-") {
			if arg == "" || opts.dir != "" {
				return opts, errors.New("Укажите только одну папку проекта. Задачу передайте через stdin или --task FILE")
			}
			opts.dir = arg
			continue
		}
		flag, value, attached := strings.Cut(arg, "=")
		if seen[flag] {
			return opts, errors.New("Параметр указан дважды. Уберите повтор")
		}
		seen[flag] = true
		switch {
		case paths[flag] != nil:
			if !attached && i+1 < len(args) && (!strings.HasPrefix(args[i+1], "-") || args[i+1] == "-") {
				i++
				value = args[i]
			}
			if value == "" || (value == "-" && flag != "--task") {
				return opts, fmt.Errorf("После %s укажите путь", flag)
			}
			*paths[flag] = value
		case flags[flag] != nil:
			if attached {
				return opts, fmt.Errorf("Укажите %s без знака \"=\" и значения", flag)
			}
			*flags[flag] = true
		default:
			return opts, errors.New("Неизвестный параметр. Посмотрите полное имя в sdlc --help")
		}
	}
	if opts.dir == "" {
		opts.dir = "."
	}
	opts.deferQuestions = opts.deferQuestions || opts.retryFrom != ""
	if opts.restart && opts.retryFrom == "" && !opts.help {
		return opts, errors.New("Используйте --restart вместе с --retry-from OUT")
	}
	if opts.deferQuestions && !opts.help {
		if !opts.committed || !opts.patchOnly || !filepath.IsAbs(opts.out) {
			return opts, errors.New("Для --defer-questions и --retry-from нужны --committed, --patch-only и --out с абсолютным путем к новой папке")
		}
		if opts.retryFrom != "" && !filepath.IsAbs(opts.retryFrom) {
			return opts, errors.New("Для --retry-from укажите абсолютный путь к папке прошлого запуска")
		}
	}
	return opts, nil
}

// Оставляем "..", пока не проверили путь до него
func startAbsolute(path string) (string, error) {
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = cwd + "/" + path
	}
	return absolute(path)
}

func startRepo(dir string) (string, os.FileInfo, error) {
	path, err := startAbsolute(dir)
	if err != nil {
		return "", nil, err
	}
	repo, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", nil, err
	}
	fd, err := openDirectory(repo)
	if err != nil {
		return "", nil, err
	}
	info, err := fd.Stat()
	return repo, info, errors.Join(err, fd.Close())
}

func startPath(raw string) (string, error) {
	path, err := startAbsolute(raw)
	if err != nil || raw == "" || strings.IndexFunc(path, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return "", errors.New("invalid input path")
	}
	// В macOS /var и /tmp ведут в /private. openDirectory не переходит по симлинкам
	if runtime.GOOS == "darwin" && (strings.HasPrefix(path, "/var/") || strings.HasPrefix(path, "/tmp/")) {
		path = "/private" + path
	}
	clean := "/"
	for part := range strings.SplitSeq(path, "/") {
		if part == ".." {
			dir, err := openDirectory(clean)
			if err != nil {
				return "", err
			}
			dir.Close()
		}
		clean = filepath.Join(clean, part)
	}
	return clean, nil
}

// Для mkdirat нужен дескриптор уже проверенной папки.
// По ссылкам не переходим, права существующих папок не меняем
func stateDirectories(path string, create bool) error {
	dir, err := openStorageDirectory(path)
	if err == nil {
		return dir.Close()
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !create {
		return nil
	}
	if err = stateDirectories(filepath.Dir(path), true); err != nil {
		return err
	}
	if err = createOut(path); errors.Is(err, os.ErrExist) {
		return stateDirectories(path, false)
	}
	return err
}

const linuxStatePathHint = "Укажите в XDG_STATE_HOME абсолютный путь к своей папке вне проекта без символических ссылок. Подойдут права 0700. У каталогов по пути проверьте запрет записи для группы и остальных; общие папки со sticky bit, как /tmp, допустимы"

func startStorage(repo, out string) (string, string, error) {
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			if linuxPatchOnly {
				return "", "", errors.New("Не удалось определить домашнюю папку. " + linuxStatePathHint)
			}
			return "", "", errors.New("Не удалось определить домашнюю папку. Укажите в XDG_STATE_HOME абсолютный путь вне проекта")
		}
		state = home + "/.local/state"
	}
	runs, err := startPath(state + "/sdlc/runs")
	if !filepath.IsAbs(state) || err != nil || projectpath.UnderFold(runs, repo) || stateDirectories(runs, false) != nil {
		if linuxPatchOnly {
			return "", "", errors.New("Папка для запусков недоступна или небезопасна. " + linuxStatePathHint)
		}
		return "", "", errors.New("Папка для запусков недоступна или небезопасна. Укажите в XDG_STATE_HOME абсолютный путь вне проекта без символических ссылок")
	}
	if out == "" {
		return runs, "", nil
	}
	out, err = startPath(out)
	if err != nil || projectpath.UnderFold(out, repo) || projectpath.UnderFold(runs, out) {
		return "", "", errors.New("Для --out выберите новую папку вне проекта, отдельно от хранилища запусков")
	}
	parent, err := openStorageDirectory(filepath.Dir(out))
	if err != nil {
		return "", "", errors.New("Не удалось открыть родительскую папку для --out. Укажите путь внутри существующей папки без символических ссылок")
	}
	defer parent.Close()
	if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
		return "", "", errors.New("Папка для результата уже существует или недоступна. Укажите другой путь в --out")
	}
	return runs, out, nil
}

func storeStartInputs(runs string, task, profile []byte) (string, error) {
	if err := stateDirectories(runs, true); err != nil {
		return "", err
	}
	dir := filepath.Join(runs, rand.Text())
	if err := createOut(dir); err != nil {
		return "", err
	}
	fd, err := openPrivate(dir)
	if err != nil {
		return "", err
	}
	defer fd.Close()
	d := runDirectory{dir: fd}
	if err = d.writeNew("task.txt", 0600, task); err != nil {
		return "", err
	}
	if err = d.writeNew("config.json", 0600, profile); err != nil {
		return "", err
	}
	return dir, d.sync()
}

func readStartTask(ctx context.Context, ui *terminal, name string, limit int) ([]byte, error) {
	var data []byte
	var err error
	if name == "" || name == "-" {
		if ui.stdinTTY {
			fmt.Fprint(ui.out, "Задача (Enter для запуска) › ")
		}
		data, err = readStartInput(ctx, os.Stdin, limit, ui.stdinTTY)
	} else {
		path, pathErr := startPath(name)
		if pathErr != nil {
			return nil, errors.New("После --task укажите путь к обычному файлу")
		}
		dir, openErr := openDirectory(filepath.Dir(path))
		if openErr != nil {
			return nil, errors.New("Папка с файлом задачи недоступна. Проверьте путь в --task и убедитесь, что в нем нет символических ссылок")
		}
		defer dir.Close()
		file, openErr := openAt(dir, filepath.Base(path), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if openErr != nil {
			return nil, errors.New("Не удалось открыть файл задачи. Проверьте путь в --task и права на чтение")
		}
		defer file.Close()
		info, statErr := file.Stat()
		if statErr != nil || !singleLink(info) {
			return nil, errors.New("Для --task нужен обычный файл без ссылок. Можно передать задачу через stdin")
		}
		data, err = readLimited(file, limit, "task")
	}
	switch {
	case ctx.Err() != nil:
		return nil, errors.New("Ввод прерван. Запуск отменён")
	case len(data) > limit:
		return nil, fmt.Errorf("Размер задачи превышает лимит в %d байт. Сократите текст", limit)
	case err != nil:
		return nil, errors.New("Не удалось прочитать задачу. Передайте текст через stdin или --task FILE")
	case !utf8.Valid(data):
		return nil, errors.New("Неверная кодировка задачи. Передайте текст в UTF-8")
	case !hasText(string(data)):
		return nil, errors.New("Задача пуста. Введите текст или укажите --task FILE")
	}
	return data, nil
}

func (opts startOptions) deferredRun(task, profile []byte) *deferredRun {
	if !opts.deferQuestions {
		return nil
	}
	// Для обычных запусков сохраняем прежний хеш, чтобы можно было ответить на старые вопросы
	if opts.docs {
		profile = slices.Concat([]byte("sdlc-docs-v1\x00"), profile)
	}
	return &deferredRun{retryFrom: opts.retryFrom, restart: opts.restart, taskHash: deferredHash(task), profileHash: deferredHash(profile)}
}

func startCLI(ctx context.Context, args []string) int {
	opts, err := parseStart(args)
	if err != nil && slices.Contains(args, "--quiet") {
		return 3
	}
	ui := newTerminal(opts)
	if err != nil {
		return ui.fail(err.Error())
	}
	if opts.help {
		fmt.Println(startHelp())
		return 0
	}
	if linuxPatchOnly && (!opts.committed || !opts.patchOnly || opts.docs) {
		return ui.fail(linuxStartOnly)
	}
	repo, repoInfo, err := startRepo(opts.dir)
	if err != nil {
		return ui.fail("Папка проекта недоступна. Проверьте путь и права на чтение")
	}
	path, data, c, err := opts.loadProfile(repo)
	if err != nil {
		return ui.fail(profileMessage(err))
	}
	var parent *os.File
	if linuxPatchOnly && opts.out != "" {
		out, err := startPath(opts.out)
		if err != nil {
			return ui.fail("Укажите в --out новую папку вне проекта")
		}
		parent, err = openStorageDirectory(filepath.Dir(out))
		if err != nil {
			return ui.fail("Укажите в --out новую папку без символических ссылок, в которую другие пользователи не могут писать")
		}
		defer parent.Close()
	}
	runs, out, err := startStorage(repo, opts.out)
	if err != nil {
		return ui.fail(err.Error())
	}
	if opts.retryFrom != "" {
		opts.retryFrom, err = startPath(opts.retryFrom)
		if err != nil || projectpath.UnderFold(opts.retryFrom, repo) || projectpath.UnderFold(out, opts.retryFrom) {
			return ui.fail("Укажите в --retry-from папку вне проекта. Для --out выберите отдельную папку")
		}
	}
	ui.header(opts, path == "")
	if opts.dryRun || linuxPatchOnly {
		// Проверяем сценарий до записи входов. В runCLI заново проверяем выбранный коммит и профиль
		w := &workflow{ctx: ctx, repo: repo, config: c}
		if err = w.openAutomaticSource(!opts.committed); err != nil {
			return ui.fail(startFailure(err))
		}
		if w.scenario == "" {
			return ui.fail(scenarioFailure)
		}
		if opts.dryRun {
			if _, _, err = w.firstDiscoveryPack(); err != nil {
				return ui.fail(startFailure(err))
			}
			ui.preview(c, len(w.available))
			return 0
		}
	}
	if opts.deferQuestions && ui.stdinTTY && (opts.task == "" || opts.task == "-") {
		return ui.fail("Передайте задачу через --task FILE или перенаправьте stdin")
	}
	task, err := readStartTask(ctx, ui, opts.task, c.inputLimit)
	if err != nil {
		return ui.fail(err.Error())
	}
	dir, err := storeStartInputs(runs, task, data)
	if err != nil {
		if linuxPatchOnly {
			return ui.fail("Не удалось сохранить задачу и профиль. Проверьте свободное место. " + linuxStatePathHint)
		}
		return ui.fail("Не удалось сохранить задачу и профиль. Проверьте свободное место и права на запись в $XDG_STATE_HOME или ~/.local/state")
	}
	if out == "" {
		out = filepath.Join(dir, "out")
		if linuxPatchOnly {
			parent, err = openPrivate(dir)
			if err != nil {
				return ui.fail(startFailure(err))
			}
			defer parent.Close()
		}
	}
	run := cliArgs{command: "run", auto: true, worktree: !opts.committed, committed: opts.committed, interactive: ui.interactive,
		repoInfo: repoInfo, outParent: parent, patchOnly: opts.patchOnly, quiet: opts.quiet, docs: opts.docs, deferred: opts.deferredRun(task, data),
		terminal: ui, runBase: time.Now(), values: map[string]string{
			"repo": repo, "out": out, "task": filepath.Join(dir, "task.txt"), "config": filepath.Join(dir, "config.json"),
		}}
	status, err := runCLI(ctx, run)
	return ui.finish(status, err, out, run.runBase)
}

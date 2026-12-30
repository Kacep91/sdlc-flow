package flow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"sdlc-flow/internal/projectpath"
)

const runUsage = `usage: sdlc run --repo REPO --task TASK --config CONFIG --out OUT [--unborn-fixture] [--quiet] [--prepared PATH | --auto [--committed | --worktree] [--docs]] [--bundle PATH] [--interactive] [--patch-only]
После проверок и обязательных ревью SDLC сохраняет OUT/result.patch и применяет изменения к проекту.
  --patch-only  Сохранить только патч, не менять проект
  --auto        В репозитории читать HEAD, в обычной папке читать текущие файлы
  --committed   Читать только HEAD, остановиться без репозитория (только с --auto)
  --worktree    Читать файлы из рабочей папки вместо HEAD (только с --auto)
  --docs        Создать или обновить документацию в .md и .mdx (только с --auto)
                SDLC пишет страницы за 1–3 волны. Если нужна навигация,
                собирает ее в конце
  --quiet       Оставить диагностику в закрытом журнале`
const amendUsage = "usage: sdlc amend --out OUT --id ID (--text TEXT | --file PATH | --bundle PATH)\n  --file PATH  Прочитать уточнение из файла по абсолютному пути"
const prepareUsage = "usage: sdlc prepare --repo REPO --task TASK --config CONFIG --prepared PATH [--auto | --selection PATH] [--bundle PATH]"
const answerUsage = "usage: sdlc answer --out OUT --id ID --file PATH"
const askUsage = "usage: sdlc ask --out OUT --id ID --bundle PATH --config CONFIG"
const receiptUsage = "usage: sdlc receipt --out OUT --id ID"
const help = `SDLC  ·  Изменения в проекте

  sdlc DIR [параметры]
  sdlc start [DIR] [параметры]     По умолчанию текущая папка

В терминале введите задачу и нажмите Enter. Если stdin перенаправлен,
SDLC читает задачу до EOF.
После проверок и обязательных ревью SDLC сохраняет result.patch и применяет изменения к проекту.
При успехе в stdout будет только путь к патчу.

  --task FILE|-   Прочитать задачу из файла или stdin
  --config FILE   Взять профиль из файла
  --out DIR       Сохранить результат в новой папке вне проекта
  --docs          Создать или обновить документацию в .md и .mdx
                  SDLC пишет страницы за 1–3 волны. Если нужна навигация,
                  собирает ее в конце
  --committed     Взять файлы из коммита HEAD без локальных правок
  --patch-only    Сохранить только патч, не менять проект
  --dry-run       Показать режим, источник файлов, проверки и модели без запуска
  --plain         Простой вывод без цвета
  --quiet         Скрыть вывод в stderr и отключить вопросы

Вопросы в CI
  --defer-questions  Сохранить вопрос в OUT/needs-input.json и выйти с кодом 2
  --retry-from OUT   Учесть ответ в новом запуске. Включает --defer-questions
  --restart          Пройти все этапы заново с ответом. Только с --retry-from
  Для этих режимов нужны --committed --patch-only и --out с абсолютным
  путем к новой папке вне проекта. Ответьте и повторите запуск за 24 часа.
  Не меняйте HEAD, задачу, профиль и режим --docs.
  Можно учесть до трех ответов.
  sdlc ci --help     Как отправить вопрос и сохранить ответ

Примеры
  sdlc "./мой проект"
  sdlc start --dry-run
  sdlc start ./run --task задача.txt --committed --patch-only
  sdlc start -- -проект

Профили      init, config
Интеграции   run, prepare, amend, ask, answer, receipt
             sdlc run --auto [--committed | --worktree] [--docs] ...  ·  sdlc КОМАНДА --help`

const linuxPatchOnly = runtime.GOOS == "linux"
const linuxStartOnly = "На Linux запустите sdlc start с --committed --patch-only, без --docs и вложений"

const linuxHelp = `SDLC  ·  Патч из Git на Linux

  sdlc start [DIR] --committed --patch-only [параметры]
  sdlc DIR --committed --patch-only [параметры]

Укажите корень Git-репозитория или запустите команду из него.
SDLC берет файлы из HEAD, не читает локальные правки и не меняет проект.
В выбранном сценарии разрешена только встроенная проверка sdlc structure.
Тесты и другие команды проекта не запускаются. Режим документации и вложения недоступны.
После проверки и обязательных ревью SDLC сохраняет result.patch и печатает путь к нему.

  --task FILE|-   Прочитать задачу из файла или stdin. Без флага - из stdin
  --config FILE   Взять профиль из файла вне проекта
  --out DIR       Сохранить результат в новой папке вне проекта, без символических ссылок
  --dry-run       Показать источник файлов, проверки и модели без запуска
  --plain         Простой вывод без цвета
  --quiet         Скрыть вывод в stderr и отключить интерактивные вопросы

Вопросы в CI
  --defer-questions  Сохранить вопрос в OUT/needs-input.json и выйти с кодом 2
  --retry-from OUT   Учесть сохраненный ответ. Включает --defer-questions
  --restart          Пройти все этапы заново с ответом. Только с --retry-from
  Для отложенных вопросов передайте задачу из файла или перенаправьте stdin.
  Укажите абсолютные пути в --out и --retry-from. Для повтора нужен новый --out.
  Ответьте через sdlc ci answer и повторите запуск за 24 часа без смены HEAD,
  задачи и профиля. Можно учесть до трех ответов.

Примеры
  sdlc start ./project --committed --patch-only --dry-run
  sdlc start ./project --committed --patch-only --task task.txt --out /tmp/flow-out --defer-questions

  sdlc config --help   Как посмотреть профиль
  sdlc ci --help       Как сохранить и проверить ответ локально`

const linuxCIHelp = `Отложенные вопросы в CI на Linux

  sdlc ci answer --out OUT [--id ID]
  sdlc ci collect --out OUT

Укажите абсолютный путь к папке запуска с правами 0700. При перенаправлении
укажите --id из OUT/needs-input.json и передайте ответ в stdin до EOF:
  sdlc ci answer --out /tmp/flow-out --id ID < answer.txt

collect только проверяет локальный ответ: 0 - ответ сохранен, 2 - ответа нет,
3 - ошибка. Папка с .ci-notice.json не подходит. Внешние каналы недоступны.

После ответа повторите sdlc start --committed --patch-only с теми же HEAD,
задачей и профилем. Передайте прежнюю папку в --retry-from и новую в --out.`

func startHelp() string {
	if linuxPatchOnly {
		return linuxHelp
	}
	return help
}

var errLinuxCheck = errors.New("На Linux в выбранном сценарии поддерживается только встроенная проверка sdlc structure")

func checkLinuxProfile(c *config) error {
	if len(c.checks) == 0 || slices.ContainsFunc(c.checks, func(entry check) bool {
		return !entry.structural() || entry.oldCode || entry.probe != nil
	}) {
		return errLinuxCheck
	}
	return nil
}

type cliArgs struct {
	command                                string
	values                                 map[string]string
	unborn, help, quiet, interactive, auto bool
	runBase                                time.Time
	worktree, committed, patchOnly, docs   bool
	repoInfo                               os.FileInfo
	outParent                              *os.File
	terminal                               *terminal
	deferred                               *deferredRun
}

func isOptionToken(arg string, names []string) bool {
	if len(arg) < 2 || arg[0] != '-' {
		return false
	}
	if strings.HasPrefix(arg, "-h") {
		return true
	}
	if long, ok := strings.CutPrefix(arg, "--"); ok {
		prefix, _, _ := strings.Cut(long, "=")
		if slices.ContainsFunc(names, func(name string) bool { return strings.HasPrefix(name, prefix) }) {
			return true
		}
	}
	r, _ := utf8.DecodeRuneInString(strings.TrimPrefix(arg[1:], "."))
	return !unicode.IsDigit(r) && !strings.ContainsRune(arg, ' ')
}

var privateRunOptions = []string{"prepared", "interactive", "bundle", "auto", "worktree", "committed", "patch-only", "docs"}

func parseCLI(args []string) (cliArgs, error) {
	parsed := cliArgs{values: map[string]string{}}
	if len(args) == 0 {
		return parsed, errors.New("a command is required")
	}
	if args[0] == "-h" || args[0] == "--help" {
		parsed.help = true
		return parsed, nil
	}
	parsed.command = args[0]
	var required []string
	switch parsed.command {
	case "run":
		required = []string{"repo", "task", "config", "out"}
	case "amend":
		required = []string{"out", "id"}
	case "prepare":
		required = []string{"repo", "task", "config", "prepared"}
	case "answer":
		required = []string{"out", "id", "file"}
	case "ask":
		required = []string{"out", "id", "bundle", "config"}
	case "receipt":
		required = []string{"out", "id"}
	default:
		return parsed, fmt.Errorf("invalid command: %s", pythonRepr(parsed.command))
	}
	names := append([]string{"help"}, required...)
	var legacyTextOptions []string
	switch parsed.command {
	case "run":
		names = append(names, "unborn-fixture", "quiet")
	case "amend":
		legacyTextOptions = append(names, "text")
		names = append(slices.Clone(legacyTextOptions), "file", "bundle")
	case "prepare":
		names = append(names, "selection", "auto", "bundle")
	}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "-h" {
			parsed.help = true
			return parsed, nil
		}
		if !strings.HasPrefix(arg, "--") || arg == "--" {
			return parsed, fmt.Errorf("unrecognized argument: %s", arg)
		}
		prefix, value, attached := strings.Cut(arg[2:], "=")
		var name string
		if parsed.command == "run" && slices.Contains(privateRunOptions, prefix) {
			name = prefix
		}
		for _, n := range names {
			if name == prefix && name != "" {
				break
			}
			if prefix == n {
				name = n
				break
			}
			if prefix != "" && strings.HasPrefix(n, prefix) {
				if name != "" {
					return parsed, fmt.Errorf("ambiguous option: --%s", prefix)
				}
				name = n
			}
		}
		switch name {
		case "":
			return parsed, fmt.Errorf("unrecognized argument: %s", arg)
		case "help", "unborn-fixture", "quiet", "interactive", "auto", "worktree", "committed", "patch-only", "docs":
			if attached {
				return parsed, fmt.Errorf("option --%s does not take a value", name)
			}
			if name == "help" {
				parsed.help = true
				return parsed, nil
			}
			switch name {
			case "quiet":
				parsed.quiet = true
			case "interactive":
				parsed.interactive = true
			case "auto":
				parsed.auto = true
			case "worktree":
				parsed.worktree = true
			case "committed":
				parsed.committed = true
			case "docs":
				if parsed.docs {
					return parsed, errors.New("--docs may be used only once")
				}
				parsed.docs = true
			case "patch-only":
				parsed.patchOnly = true
			case "unborn-fixture":
				parsed.unborn = true
			}
		default:
			if !attached {
				valueOptions := names
				if name == "text" {
					valueOptions = legacyTextOptions
				}
				if i+1 == len(args) || isOptionToken(args[i+1], valueOptions) {
					return parsed, fmt.Errorf("option --%s requires a value", name)
				}
				i++
				value = args[i]
			}
			parsed.values[name] = value
		}
	}
	for _, name := range required {
		if _, ok := parsed.values[name]; !ok {
			return parsed, fmt.Errorf("required option: --%s", name)
		}
	}
	if parsed.command == "run" {
		_, prepared := parsed.values["prepared"]
		_, bundled := parsed.values["bundle"]
		if parsed.docs && !parsed.auto {
			return parsed, errors.New("--docs requires --auto")
		}
		if (parsed.worktree || parsed.committed) && !parsed.auto {
			return parsed, errors.New("--worktree and --committed require --auto")
		}
		if parsed.worktree && parsed.committed {
			return parsed, errors.New("--worktree and --committed are mutually exclusive")
		}
		if parsed.auto && (prepared || parsed.unborn) {
			return parsed, errors.New("--auto cannot be used with --prepared or --unborn-fixture")
		}
		if (prepared && parsed.unborn) || ((parsed.interactive || bundled) && !prepared && !parsed.auto) {
			return parsed, errors.New("prepared run requires --prepared with a committed HEAD")
		}
	}
	if parsed.command == "amend" {
		_, hasText := parsed.values["text"]
		_, hasFile := parsed.values["file"]
		_, bundled := parsed.values["bundle"]
		if hasText && hasFile || bundled && (hasText || hasFile) {
			return parsed, errors.New("--text, --file and --bundle are mutually exclusive")
		}
		if !hasText && !hasFile && !bundled {
			return parsed, errors.New("required option: --text, --file or --bundle")
		}
	}
	if _, manual := parsed.values["selection"]; parsed.auto && manual {
		return parsed, errors.New("--auto and --selection are mutually exclusive")
	}
	return parsed, nil
}

func absolute(path string) (string, error) {
	if !filepath.IsAbs(path) || !utf8.ValidString(path) || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("expected absolute path: %s", pythonRepr(path))
	}
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
	parts = slices.DeleteFunc(parts, func(part string) bool { return part == "." })
	return "/" + strings.Join(parts, "/"), nil
}

func amendCLI(ctx context.Context, args cliArgs) int {
	result := object{"status": "unknown"}
	id, text := args.values["id"], args.values["text"]
	if path, useFile := args.values["file"]; useFile {
		data, err := readAmendmentFile(path)
		if err != nil {
			return writeAmendReceipt(result)
		}
		text = string(data)
	}
	if _, err := amendmentBytes(id, text); err == nil {
		result["id"] = id
		if out, err := absolute(args.values["out"]); err == nil {
			if fd, err := openPrivate(out); err == nil {
				defer fd.Close()
				directory := runDirectory{dir: fd}
				status, _ := directory.submitAmendment(ctx, id, func(context.Context) (*inputBundle, error) { return &inputBundle{Text: text, Files: []object{}}, nil })
				result["status"] = status
			}
		}
	}
	return writeAmendReceipt(result)
}

func writeAmendReceipt(result object) int {
	if _, err := os.Stdout.Write(jsonLine(result)); err != nil {
		return 3
	}
	switch result["status"] {
	case "queued", "duplicate":
		return 0
	case "unknown":
		return 3
	default:
		return 2
	}
}

func canonicalRepo(raw string) (string, error) {
	repo, err := absolute(raw)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(repo)
}

func validateTask(task []byte) error {
	if !utf8.Valid(task) {
		return errors.New("task must be UTF-8")
	}
	if !hasText(string(task)) {
		return errors.New("task is empty")
	}
	return nil
}

func (w *workflow) openAutomaticSource(worktree bool) error {
	var err error
	if worktree {
		w.autoTree, err = w.openFolderTree()
	} else {
		var head any
		head, err = w.sourceHead(false)
		if err == nil {
			w.autoTree = w.openHeadTree(head.(string))
		}
	}
	if err != nil {
		return err
	}
	w.scenario, err = chooseScenario(w.autoTree, "")
	if err == nil && w.scenario != "" {
		_, err = w.automaticReceipt(w.autoTree, w.scenario)
		if err == nil && linuxPatchOnly {
			err = checkLinuxProfile(w.config)
		}
	}
	return err
}

func runCLI(ctx context.Context, args cliArgs) (string, error) {
	_, prepared := args.values["prepared"]
	_, bundled := args.values["bundle"]
	if linuxPatchOnly && (args.outParent == nil || !args.auto || !args.committed || !args.patchOnly || args.worktree || args.docs || args.unborn || prepared || bundled) {
		return "", errors.New(linuxStartOnly)
	}
	repo, err := canonicalRepo(args.values["repo"])
	if err != nil {
		return "", err
	}
	repoInfo, err := os.Lstat(repo)
	if err != nil {
		return "", err
	}
	if args.repoInfo != nil && !os.SameFile(args.repoInfo, repoInfo) {
		return "", errSourceChanged
	}
	if !repoInfo.IsDir() {
		return "", errors.New("--repo must be a directory")
	}
	out, err := absolute(args.values["out"])
	if err != nil {
		return "", err
	}
	if linuxPatchOnly {
		if err = verifyStorageDirectory(filepath.Dir(out), args.outParent); err != nil {
			return "", err
		}
		parent := runDirectory{dir: args.outParent}
		if exists, err := parent.exists(filepath.Base(out)); err != nil || exists {
			return "", errors.New("out already exists or is inaccessible; runs are never reused")
		}
	} else {
		if _, err = os.Lstat(out); err == nil {
			return "", errors.New("out already exists; runs are never reused")
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		out, err = realpathAllowMissing(out)
		if err != nil {
			return "", err
		}
	}
	if projectpath.UnderFold(out, repo) {
		return "", errors.New("out must be outside the source repository")
	}
	var configuration *config
	var configPath, taskPath string
	var task []byte
	if prepared || args.auto {
		configPath, configuration, err = preparationConfig(args.values["config"], repo)
		if err == nil {
			taskPath, task, err = readPrivateInput(args.values["task"], repo, configuration.inputLimit)
			if args.auto && errors.Is(err, errPrivateInputLimit) {
				return "", autoRefusal(out, args.outParent, "limit", nil)
			}
		}
	} else {
		configPath, err = absolute(args.values["config"])
		if err == nil {
			configuration, err = loadConfig(configPath)
		}
		if err == nil {
			taskPath, err = absolute(args.values["task"])
		}
		if err == nil {
			task, err = readBytes(taskPath, configuration.inputLimit)
		}
	}
	if err != nil {
		return "", err
	}
	if err = validateTask(task); err != nil {
		return "", err
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	questionTimeout := configuration.questionTimeout
	if (prepared || args.auto) && !args.interactive {
		questionTimeout = 0
	} else if args.interactive && questionTimeout == 0 {
		questionTimeout = 300 * time.Second
	}
	w := &workflow{ctx: ctx, repo: repo, repoInfo: repoInfo, patchOnly: args.patchOnly, out: out, deferred: args.deferred,
		task: string(task), piDir: filepath.Join(out, "pi"), executable: self, config: configuration,
		activeAuthors: map[string]step{}, revision: 1, repairsLeft: configuration.repairRetries, questionTimeout: questionTimeout}
	if args.auto {
		if args.docs {
			configuration.enableDocs()
		}
		w.profilePath = configPath
		_, w.bundle, err = preparationBundle(ctx, args, repo, configuration)
		if err != nil {
			return "", autoRefusal(out, args.outParent, "bundle", bundleIssue(err))
		}
		if !args.worktree && !args.committed {
			root, err := folderGitRoot(repo)
			if err != nil {
				return "", err
			}
			args.worktree = root == ""
		}
		if err = w.openAutomaticSource(args.worktree); err != nil {
			return "", err
		}
		if w.scenario == "" {
			return "", autoRefusal(out, args.outParent, "scenario", nil)
		}
		if w.deferred != nil && w.deferred.retryFrom != "" {
			if err = w.retryDeferred(false); err != nil {
				return "", err
			}
		}
		if args.terminal != nil {
			args.terminal.describeChecks(configuration)
		}
	} else if prepared {
		w.profilePath = configPath
		if err = w.loadPreparation(args); err != nil {
			return "", err
		}
	} else {
		head, files, err := w.snapshot(args.unborn)
		if err != nil {
			return "", err
		}
		configuration.frozen = &frozenSnapshot{head: head, files: files}
	}
	if issue, err := w.preflightChecks(filepath.Dir(out)); err != nil {
		return "", err
	} else if issue != "" {
		if args.auto {
			return "", autoRefusal(out, args.outParent, issue, nil)
		}
		return "", fmt.Errorf("check preflight refused: %s", issue)
	}
	var discovery *discoveryStart
	if w.autoTree != nil {
		discovery, err = w.prepareDiscovery()
		if args.auto && errors.Is(err, errSnapshotLimit) {
			return "", autoRefusal(out, args.outParent, "limit", nil)
		}
		if err != nil {
			return "", err
		}
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	fd, err := createRunOut(out, args.outParent)
	if err != nil {
		return "", err
	}
	defer fd.Close()
	directory := &runJournal{runDirectory: &runDirectory{dir: fd}}
	if args.terminal != nil {
		finish := args.terminal.watch(directory, configuration, args.runBase)
		defer finish()
	}
	lease, err := directory.lease()
	if err != nil {
		return "", err
	}
	defer lease.Close()
	directory.timing = directory.openTiming(args.runBase)
	defer directory.timing.close()
	w.directory = directory
	if w.autoTree != nil {
		if err = w.storeActiveContext(nil); err != nil {
			return "", err
		}
	}
	err = directory.gate(func() error {
		if err := directory.setPhase("open"); err != nil {
			return err
		}
		details := object{"revision": 1, "attempt_id": "run", "apply_changes": !args.patchOnly}
		if w.deferred != nil && w.deferred.retryHash != "" {
			details["retry_sha256"] = w.deferred.retryHash
		}
		if !args.runBase.IsZero() {
			details["run_base_unix_ms"] = int(args.runBase.UnixMilli())
		}
		return directory.journal("run", "started", details)
	})
	if err != nil {
		return "", err
	}
	runErr := w.run(args.unborn, discovery)
	status, summary := "ok", ""
	var stopped *stoppedError
	switch {
	case errors.As(runErr, &stopped):
		status, summary = "stopped", stopped.Error()
	case errors.Is(runErr, context.Canceled):
		status, summary = "unknown", "interrupted"
	case runErr != nil:
		status, summary = "unknown", runErr.Error()
	}
	terminal, terminalErr := w.finishRun(status, summary)
	if args.terminal != nil {
		// Если stderr не успевает, терминал может пропустить событие сохранения патча
		args.terminal.published = w.publication != nil
	}
	if terminalErr != nil {
		return terminal, terminalErr
	}
	if terminal == "unknown" && w.ctx.Err() != nil {
		return terminal, w.ctx.Err()
	}
	return terminal, runErr
}

func privateCLIArgs(args []string) bool {
	if len(args) == 0 {
		return false
	}
	var name string
	switch args[0] {
	case "run":
		name = "quiet"
	case "amend":
		name = "file"
	case "prepare", "answer", "ask", "receipt":
		return true
	default:
		return false
	}
	for _, arg := range args[1:] {
		option, ok := strings.CutPrefix(arg, "--")
		if ok {
			prefix, _, _ := strings.Cut(option, "=")
			if args[0] == "run" && slices.Contains(privateRunOptions, prefix) {
				return true
			}
			if args[0] == "amend" && prefix != "" && strings.HasPrefix("bundle", prefix) {
				return true
			}
			if prefix != "" && strings.HasPrefix(name, prefix) {
				return true
			}
		}
	}
	return false
}

func cli(ctx context.Context, args []string) int {
	runBase := time.Now()
	if len(args) == 0 {
		if _, tty := terminalSize(os.Stdin); !tty {
			fmt.Fprintln(os.Stderr, startHelp())
			return 3
		}
		return startCLI(ctx, nil)
	}
	commandHelp := len(args) == 2 && (args[1] == "--help" || args[1] == "-h")
	switch args[0] {
	case "init", "config":
		if linuxPatchOnly && commandHelp {
			if args[0] == "init" {
				fmt.Println("Команда init недоступна на Linux. Встроенный профиль можно посмотреть через sdlc config.")
			} else {
				fmt.Println("sdlc config                Вывести встроенный профиль в JSON\nsdlc config --resolve DIR  Показать профиль для корня Git-репозитория по абсолютному пути")
			}
			return 0
		}
		return profileCLI(args)
	case "start":
		return startCLI(ctx, args[1:])
	case "ci":
		if linuxPatchOnly && commandHelp {
			fmt.Println(linuxCIHelp)
			return 0
		}
		if len(args) > 1 && slices.Contains([]string{"notify", "collect", "answer", "-h", "--help"}, args[1]) {
			return ciCLI(ctx, args[1:])
		}
		return startCLI(ctx, args)
	case "run", "amend", "prepare", "ask", "answer", "receipt", "-h", "--help":
	default:
		return startCLI(ctx, args)
	}
	parsed, err := parseCLI(args)
	usage := startHelp()
	if linuxPatchOnly && parsed.command != "" {
		usage = fmt.Sprintf("Команда %s недоступна на Linux. Поддерживаемые команды: sdlc --help", parsed.command)
	} else {
		switch parsed.command {
		case "run":
			usage = runUsage
		case "amend":
			usage = amendUsage
		case "prepare":
			usage = prepareUsage
		case "answer":
			usage = answerUsage
		case "ask":
			usage = askUsage
		case "receipt":
			usage = receiptUsage
		}
	}
	if parsed.command == "run" && (parsed.quiet || slices.ContainsFunc(args, func(arg string) bool {
		return arg == "--quiet" || strings.HasPrefix(arg, "--quiet=")
	})) {
		if err != nil {
			return 3
		}
		if parsed.help {
			return 0
		}
	}
	if err != nil {
		if privateCLIArgs(args) {
			fmt.Fprintln(os.Stderr, "sdlc: invalid arguments")
		} else {
			fmt.Fprintln(os.Stderr, usage)
			fmt.Fprintln(os.Stderr, "sdlc: error:", err)
		}
		return 3
	}
	if parsed.help {
		fmt.Println(usage)
		return 0
	}
	if linuxPatchOnly {
		if !parsed.quiet {
			fmt.Fprintln(os.Stderr, linuxStartOnly)
		}
		return 3
	}
	switch parsed.command {
	case "amend":
		if _, bundled := parsed.values["bundle"]; bundled {
			return bundleAmendCLI(ctx, parsed)
		}
		return amendCLI(ctx, parsed)
	case "ask":
		return askCLI(ctx, parsed)
	case "receipt":
		return receiptCLI(ctx, parsed)
	case "answer":
		return answerCLI(ctx, parsed)
	case "prepare":
		if err := prepareCLI(ctx, parsed); err != nil {
			fmt.Fprintln(os.Stderr, "sdlc: preparation failed")
			return 3
		}
		return 0
	}
	parsed.runBase = runBase
	status, err := runCLI(ctx, parsed)
	switch {
	case status == "ok":
		return 0
	case status == "stopped":
		if !parsed.quiet && parsed.values["bundle"] == "" {
			fmt.Fprintln(os.Stderr, "Stopped:", err)
		}
		return 2
	case privateCLIArgs(args):
		return 3
	case errors.Is(err, errApplyPartial):
		fmt.Fprintln(os.Stderr, stageFailure("apply_partial", ""))
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(os.Stderr, "Interrupted; any started stage is not retried.")
	case err != nil:
		fmt.Fprintln(os.Stderr, "Failed:", err)
	}
	return 3
}

// Run возвращает код выхода команды, чтобы его получил терминал или CI
func Run(args []string) int {
	if len(args) < 2 || args[0] != "ci" || (args[1] != "notify" && args[1] != "collect") {
		for _, name := range []string{"SDLC_GITHUB_TOKEN", "SDLC_TELEGRAM_BOT_TOKEN", "SDLC_WEBHOOK_URL", "SDLC_WEBHOOK_TOKEN"} {
			os.Unsetenv(name)
		}
	}
	if len(args) == 1 && args[0] == replayHelper {
		if err := replayApply(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 3
		}
		return 0
	}
	// Сигнал после записи результата на диск не должен менять код выхода
	ctx, _ := watchSignals()
	return cli(ctx, args)
}

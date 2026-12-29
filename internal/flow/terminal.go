package flow

/*
#include <sys/ioctl.h>
#include <poll.h>

static int terminal_width(int fd) {
	struct winsize size;
	return ioctl(fd, TIOCGWINSZ, &size) == 0 ? size.ws_col : -1;
}
*/
import "C"

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

func terminalSize(file *os.File) (int, bool) {
	width := int(C.terminal_width(C.int(file.Fd())))
	return width, width >= 0
}

func inputReady(file *os.File, ms int) (bool, error) {
	pfd := C.struct_pollfd{fd: C.int(file.Fd()), events: C.POLLIN}
	n, err := C.poll(&pfd, 1, C.int(ms))
	if n < 0 && !errors.Is(err, syscall.EINTR) {
		return false, err
	}
	return n > 0, nil
}

// В каноническом режиме терминал отдает по одной строке, из канала данные могут прийти частями.
// Проверяем отмену, т.к. при прерывании команды канал может остаться открытым
func readStartInput(ctx context.Context, file *os.File, limit int, line bool) ([]byte, error) {
	var data []byte
	var buf [8192]byte
	for len(data) <= limit && ctx.Err() == nil {
		ready, err := inputReady(file, 100)
		if err != nil {
			return nil, err
		}
		if !ready {
			continue
		}
		n, err := file.Read(buf[:])
		chunk := buf[:n]
		if line {
			if before, _, found := bytes.Cut(chunk, []byte{'\n'}); found {
				return append(data, bytes.TrimSuffix(before, []byte{'\r'})...), nil
			}
		}
		data = append(data, chunk...)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return data, ctx.Err()
}

type terminal struct {
	out                          io.Writer
	stdinTTY, interactive, color bool
	width                        int
	structureOnly, patchOnly     bool
	published, docs              bool
	reason                       string
}

func newTerminal(opts startOptions) *terminal {
	width, errTTY := terminalSize(os.Stderr)
	_, inTTY := terminalSize(os.Stdin)
	_, outTTY := terminalSize(os.Stdout)
	t := &terminal{out: os.Stderr, width: width, stdinTTY: inTTY, patchOnly: opts.patchOnly}
	if opts.quiet {
		t.out = io.Discard
		return t
	}
	if inTTY && errTTY && !opts.deferQuestions {
		in, errIn := os.Stdin.Stat()
		out, errOut := os.Stderr.Stat()
		t.interactive = errIn == nil && errOut == nil && os.SameFile(in, out)
	}
	_, noColor := os.LookupEnv("NO_COLOR")
	t.color = t.interactive && outTTY && !opts.plain && !noColor && os.Getenv("TERM") != "dumb"
	return t
}

func (t *terminal) paint(code, text string) string {
	if !t.color {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (t *terminal) header(opts startOptions, embedded bool) {
	title, source, profile := "SDLC", "рабочая папка", "профиль из файла"
	dir := strconv.Quote(opts.dir)
	if opts.docs {
		title += " · документация"
	}
	if opts.dryRun {
		title += " · без запуска"
	}
	if opts.committed {
		source = "коммит HEAD"
	}
	if embedded {
		profile = "встроенный профиль"
	}
	sep := "  ·  "
	if t.width > 0 && utf8.RuneCountInString(title+sep+dir+sep+source+sep+profile) >= t.width {
		sep = "\n"
	}
	fmt.Fprintln(t.out, t.paint("1;36", title)+sep+dir+sep+source+sep+profile)
	if t.patchOnly {
		fmt.Fprintln(t.out, "Режим · только патч, без изменения проекта")
	} else {
		fmt.Fprintln(t.out, "Режим · сохранить патч и применить изменения")
	}
}

func (t *terminal) describeChecks(c *config) {
	t.docs = c.docs
	t.structureOnly = !slices.ContainsFunc(c.checks, func(entry check) bool { return !entry.structural() })
	if c.docs {
		fmt.Fprintln(t.out, "SDLC ищет пустые документы и проверяет новые локальные ссылки в Markdown")
		if t.structureOnly {
			fmt.Fprintln(t.out, "Профиль · проверка структуры. Тесты проекта не запускаются")
			return
		}
	}
	if t.structureOnly {
		space := " "
		if t.width > 0 && t.width < 48 {
			space = "\n"
		}
		fmt.Fprintln(t.out, t.paint("33", "Только структура."+space+"Тесты проекта не запускаются"))
		fmt.Fprintln(t.out, "Укажите команду тестов"+space+"в checks (--config FILE)")
	} else {
		fmt.Fprintf(t.out, "Проверки из профиля · %d, включая внешние команды\n", len(c.checks))
	}
}

func (t *terminal) preview(c *config, paths int) {
	fmt.Fprintf(t.out, "Доступно путей · %d\n", paths)
	if paths == 0 {
		fmt.Fprintln(t.out, "Подходящих файлов нет. Проверьте папку проекта и automatic.roots в профиле")
	}
	t.describeChecks(c)
	fmt.Fprintln(t.out, t.paint("1", "Модели по ролям"))
	for _, role := range c.roleNames() {
		if c.docs && role == "tests" {
			continue
		}
		model := str(c.roles[role]["model"])
		if !reportPiModel(model) {
			model = "имя скрыто"
		}
		fmt.Fprintf(t.out, "  %s · %s · %s\n", c.stageTitle(role), model, str(c.roles[role]["thinking"]))
	}
	fmt.Fprintln(t.out, "В этом режиме SDLC не вызывает модели, не запускает проверки и не меняет проект")
}

var stageTitles = map[string]string{
	"explore": "Поиск файлов", "plan": "План", "plan_review": "Ревью плана",
	"code": "Код", "tests": "Тесты", "check": "Проверки", "replay": "Проверка патча",
	"mini_review": "Первое ревью", "review": "Итоговое ревью", "extra_review": "Дополнительное ревью (L)",
	"publish": "Сохранение патча", "apply": "Применение изменений", "amend_analysis": "Разбор уточнения",
}

func (c *config) stageTitle(stage string) string {
	if c.tiered() && stage == "plan_review" {
		return "Ревью плана (M/L)"
	}
	if c.docs && stage == "code" {
		return "Автор документации"
	}
	return stageTitles[stage]
}

type stageEvent struct {
	stage, reason, docTitle, tier      string
	start, repair, retry, continuation bool
	paired, resumed                    bool
	candidate                          int
	pause                              chan struct{}
}

func documentationStageTitle(row object) string {
	if row["stage"] != "code" || row["docs_phase"] == nil {
		return ""
	}
	// В текущем запуске номера приходят как int, после чтения JSON как json.Number
	number := func(key string) int {
		if n, ok := row[key].(int); ok {
			return n
		}
		if n, ok := integer(row[key]); ok {
			return n
		}
		return 0
	}
	waves, writer, writers := number("docs_waves"), number("docs_writer"), number("docs_writers")
	if waves < 1 || waves > 3 || writer < 1 || writer > writers {
		return ""
	}
	switch row["docs_phase"] {
	case "write":
		if wave := number("docs_wave"); wave >= 1 && wave <= waves {
			return fmt.Sprintf("Документация · волна %d/%d · автор %d/%d", wave, waves, writer, writers)
		}
	case "navigation":
		if _, hasWave := row["docs_wave"]; !hasWave && writers == 1 {
			return "Документация · сборка навигации"
		}
	}
	return ""
}

// Чтобы не вывести приватные данные, не сохраняем в событии строку журнала,
// промпт, ID попытки и произвольный текст роли
func publicStage(row object) stageEvent {
	stage := str(row["stage"])
	if strings.HasPrefix(stage, "check:") {
		stage = "check"
	}
	if stage != "run" && stageTitles[stage] == "" {
		return stageEvent{}
	}
	attempt, _ := row["candidate_attempt"].(int)
	reason := stageFailure(str(row["reason_code"]), str(row["protocol_kind"]))
	if stage == "check" && row["check_kind"] == "docs" && reason != "" {
		reason = "Проверка документации не прошла. Убедитесь, что документы не пусты и новые локальные ссылки в Markdown верны"
	}
	if stage == "run" && row["deferred_sha256"] != nil {
		reason = "Вопрос сохранен в needs-input.json. Ответьте и повторите запуск с --retry-from в течение 24 часов"
	}
	tier := str(row["tier"])
	if tier != "S" && tier != "M" && tier != "L" {
		tier = ""
	}
	return stageEvent{stage: stage, tier: tier, start: row["event"] == "started", candidate: attempt,
		repair: row["repair"] == true, retry: row["start_retry"] == true, continuation: row["continuation_of"] != nil,
		resumed: row["resumed"] == true, reason: reason, docTitle: documentationStageTitle(row)}
}

func elapsed(base time.Time) string {
	seconds := int(time.Since(base).Seconds())
	return fmt.Sprintf("%02d:%02d", seconds/60, seconds%60)
}

func (t *terminal) watch(d *runJournal, c *config, base time.Time) func() {
	if t.out == io.Discard {
		return func() {}
	}
	events := make(chan stageEvent, 64)
	d.progress = func(e stageEvent) {
		// Поиск файлов заполняет writePaths уже после старта watch.
		// В событии фиксируем только то, пойдут ли код и тесты параллельно
		e.paired = e.stage == "code" && !c.docs && (!c.allowSingleWriter || len(c.writePaths["tests"]) > 0)
		select {
		case events <- e:
		default:
		}
	}
	if t.interactive {
		d.prompt = func(q *pendingQuestion, retry bool) {
			// Вне блокировки ждем вывода предыдущих событий, чтобы они не смешались с приватным вопросом
			paused := make(chan struct{})
			events <- stageEvent{pause: paused}
			<-paused
			t.prompt(q, retry)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		active := stringSet{}
		var plans int
		var previous string
		var tick <-chan time.Time
		if t.color {
			timer := time.NewTicker(time.Second)
			defer timer.Stop()
			tick = timer.C
		}
		live := false
		finishLine := func() {
			if live {
				fmt.Fprintln(t.out)
				live = false
			}
		}
		defer finishLine()
		draw := func() {
			stamp := elapsed(base)
			width := t.width
			if t.color {
				width, _ = terminalSize(os.Stderr)
			}
			length := len(stamp) + utf8.RuneCountInString(previous)
			format, padding := "  %s  %s", 4
			if width > 0 && length+padding >= width {
				format, padding = "%s %s", 1
			}
			fits := length+padding < width
			if live && !fits {
				finishLine()
				return
			}
			if live {
				fmt.Fprint(t.out, "\r\x1b[2K")
			}
			fmt.Fprintf(t.out, format, t.paint("36", stamp), previous)
			live = tick != nil && fits
			if !live {
				fmt.Fprintln(t.out)
			}
		}
		for {
			var e stageEvent
			var ok bool
			select {
			case <-tick:
				if live {
					draw()
				}
				continue
			case e, ok = <-events:
				if !ok {
					return
				}
			}
			if e.pause != nil {
				finishLine()
				close(e.pause)
				continue
			}
			if e.reason != "" {
				t.reason = e.reason
			}
			if e.stage == "" || e.stage == "run" {
				continue
			}
			title := c.stageTitle(e.stage)
			docStep := c.docs && e.docTitle != ""
			if docStep {
				title = e.docTitle
			}
			if e.start {
				t.reason = ""
				active[e.stage] = true
				switch {
				case e.continuation:
					title += " · продолжение"
				case e.repair:
					title += " · исправление"
				case e.paired:
					continue
				case active["code"] && active["tests"]:
					title = "Код + тесты · параллельно"
				case e.stage == "publish" && t.patchOnly:
					title += " · без применения"
				case e.stage == "check":
					title += fmt.Sprintf(" · попытка %d", max(1, e.candidate))
				case e.stage == "plan":
					if e.tier != "" {
						title += " · " + e.tier
					}
					plans++
					if plans > 1 {
						title += fmt.Sprintf(" · попытка %d", plans)
					}
				}
			} else {
				delete(active, e.stage)
				if e.resumed {
					title += " · из прошлого запуска"
				} else if e.retry {
					title += " · повторный запуск"
				} else {
					continue
				}
			}
			if title != previous || docStep {
				finishLine()
				previous = title
				draw()
			}
		}
	}()
	return func() {
		close(events)
		<-done
	}
}

func (t *terminal) prompt(q *pendingQuestion, retry bool) {
	if retry {
		fmt.Fprintf(t.out, "Введите номер от 1 до %d или ответьте текстом\n", len(q.question.choices))
	} else {
		fmt.Fprintf(t.out, "\n%s  %s\n", t.paint("1;33", "Уточнение"), strconv.Quote(q.question.text))
		for i, choice := range q.question.choices {
			fmt.Fprintf(t.out, "  %d. %s\n", i+1, strconv.Quote(str(choice["label"])))
		}
	}
	fmt.Fprintf(t.out, "Ответ до %s", q.deadline.Format("15:04:05"))
	if len(q.question.choices) > 0 {
		fmt.Fprint(t.out, " (номер или текст)")
	}
	fmt.Fprint(t.out, " › ")
}

func (w *workflow) pollTerminalAnswer(q *pendingQuestion) error {
	ready, err := inputReady(os.Stdin, 0)
	if !ready || err != nil {
		return err
	}
	ctx, cancel := context.WithDeadline(w.ctx, q.deadline)
	defer cancel()
	line, err := readStartInput(ctx, os.Stdin, answerFileLimit, true)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	if err != nil {
		return err
	}
	text := strings.TrimSpace(string(line))
	answer := object{"text": text}
	if n, err := strconv.Atoi(text); len(q.question.choices) > 0 && (err == nil || errors.Is(err, strconv.ErrRange)) {
		if err != nil || n <= 0 || n > len(q.question.choices) {
			w.directory.prompt(q, true)
			return nil
		}
		answer = object{"choiceId": q.question.choices[n-1]["id"]}
	}
	if !utf8.Valid(line) || len(jsonBytes(answer)) > answerFileLimit || !q.question.accepts(answer) {
		return w.stopFor("question_wait_disabled", "no valid terminal answer")
	}
	_, err = w.directory.receiveAnswer(ctx, q.id, answer)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

func (t *terminal) fail(message string) int {
	fmt.Fprintln(t.out, t.paint("31", "Ошибка."), message)
	return 3
}

func (t *terminal) finish(status string, err error, out string, base time.Time) int {
	if status == "ok" {
		fmt.Fprintf(t.out, "%s · %s\n", t.paint("1;32", "Готово"), elapsed(base))
		if t.docs {
			fmt.Fprintln(t.out, "Документация прошла встроенную проверку и проверки из профиля")
		} else if t.structureOnly {
			fmt.Fprintln(t.out, "Проверена только структура")
		} else {
			fmt.Fprintln(t.out, "Проверки из профиля пройдены")
		}
		if t.patchOnly {
			fmt.Fprintln(t.out, "Патч сохранён. Проект не изменён")
		} else {
			fmt.Fprintln(t.out, "Изменения применены к проекту. Патч сохранён")
		}
		if _, tty := terminalSize(os.Stdout); t.interactive && tty {
			fmt.Fprintln(t.out, t.paint("1", "Файл патча ↓"))
		}
		if _, writeErr := fmt.Fprintln(os.Stdout, filepath.Join(out, "result.patch")); writeErr != nil {
			return t.fail("Патч сохранён, но вывести путь не удалось. Проверьте stdout")
		}
		return 0
	}
	reason := t.reason
	var problem deferredError
	if errors.As(err, &problem) {
		reason = problem.Error()
	} else if t.published && !t.patchOnly {
		switch {
		case status == "stopped":
			reason = stageFailure("apply_conflict", "")
		case errors.Is(err, errApplyPartial):
			reason = stageFailure("apply_partial", "")
		default:
			reason = "Результат применения неизвестен. Проверьте файлы проекта перед повторным запуском"
		}
	} else if reason == "" || errors.Is(err, context.Canceled) {
		reason = startFailure(err)
	}
	title, code := "Ошибка", 3
	if status == "stopped" {
		title, code = "Остановлено", 2
	}
	fmt.Fprintf(t.out, "%s · %s\n%s\n", t.paint("1;31", title), elapsed(base), reason)
	if t.published {
		fmt.Fprintln(t.out, "Патч сохранён ·", strconv.Quote(filepath.Join(out, "result.patch")))
	}
	journal := filepath.Join(out, journalName)
	if info, statErr := os.Lstat(journal); statErr == nil && singleLink(info) {
		fmt.Fprintln(t.out, "Журнал", strconv.Quote(journal))
	}
	return code
}

const scenarioFailure = "Подходящих сценариев нет или их несколько. Проверьте условия в разделе scenarios профиля"

func startFailure(err error) string {
	var failure piFailure
	switch {
	case errors.Is(err, context.Canceled):
		return "Запуск прерван. Если нужно, запустите задачу заново"
	case errors.Is(err, context.DeadlineExceeded):
		return "Время ожидания истекло. Проверьте timeout в профиле, а для поиска файлов еще и automatic.timeout_ms"
	case errors.As(err, &failure):
		if message := stageFailure(failure.code, failure.kind); message != "" {
			return message
		}
	case errors.Is(err, errSnapshotLimit):
		return "Превышен лимит на количество файлов или объем данных. Сузьте область поиска в automatic.roots"
	case errors.Is(err, errSnapshotPaths):
		return "Исходные файлы изменились или недоступны. Проверьте пути и повторите запуск"
	case errors.Is(err, os.ErrPermission):
		return "Нет доступа к файлам. Проверьте права на папку проекта и папку с результатом"
	case err != nil:
		switch err.Error() {
		case "automatic preparation refused: scenario":
			return scenarioFailure
		case "automatic preparation refused: limit":
			return "Превышен лимит входных данных. Сократите задачу или сузьте область поиска в automatic.roots"
		case "automatic preparation refused: check", "automatic preparation refused: incompatible":
			return "Проверка на пробных данных не прошла. Сверьте команду и параметры пробы в разделе checks профиля"
		case "automatic scope requires roots or configured paths":
			return "Не задана область поиска. Укажите automatic.roots в профиле"
		case "no committed HEAD; use --unborn-fixture only for a new fixture", "--repo must be a Git worktree root", "git rev-parse failed (exit 128)":
			return "Для --committed укажите корень Git-репозитория, где уже есть коммит. Если хотите читать рабочую папку, уберите --committed"
		case "HEAD changed after preflight", "source folder changed after discovery":
			return stageFailure("source_changed", "")
		case "invalid folder Git repository", "cannot identify folder Git repository", "cannot list working files", "cannot check ignored folder paths":
			return "Не удалось прочитать рабочую папку. Проверьте права на файлы и состояние Git"
		case "automatic writer content refused", "explorer read refused", "explorer content refused":
			return "Не все файлы подходят под ограничения профиля. Уточните пути в задаче и проверьте лимиты"
		}
		if strings.HasPrefix(err.Error(), "input limit exceeded:") {
			return "Превышен лимит входных данных. Сузьте задачу или увеличьте limits.input_bytes"
		}
	}
	return "Не удалось завершить запуск. Проверьте доступ к папке проекта и лимиты на файлы в профиле"
}

func stageFailure(code, kind string) string {
	switch code {
	case "empty_patch":
		return "Патч пуст. Уточните, что должно измениться, и проверьте исходные файлы"
	case "source_changed":
		return "Во время работы исходники изменились. Сохраните правки и повторите запуск"
	case "apply_conflict":
		return "Конфликт при применении патча. SDLC не начал запись или отменил свои изменения. Проверьте исходники и пути новых файлов"
	case "apply_partial":
		return "Не удалось полностью отменить изменения. Проверьте файлы проекта перед повторным запуском"
	case "discovery_scope":
		return "Не удалось выбрать разрешённые файлы. Уточните пути в задаче и проверьте automatic.roots"
	case "docs_plan":
		return "Неверный план документации. Проверьте число волн и убедитесь, что каждый путь указан ровно один раз"
	case "docs_incomplete":
		return "Авторы вернули не все страницы документации"
	case "docs_draft":
		return "Черновик документации не прошел проверку текста"
	case "plan_retry_limit", "plan_review_reject":
		return "План не прошёл ревью. Уточните требования к результату"
	case "repair_limit":
		return "Попытки исправления закончились. Посмотрите результаты проверок в папке запуска"
	case "repair_unchanged":
		return "Автор вернул файлы без изменений. Проверьте причину отказа в журнале запуска"
	case "repair_unresolved", "mini_reject":
		return "Не удалось выбрать допустимое исправление. Уточните, какие файлы можно менять"
	case "repair_reviewer_missing":
		return "Назначьте openai-codex/gpt-6.3-astra с уровнем medium на роль review. В старом профиле подойдёт mini_review или review. Запустите задачу заново"
	case "repair_private_context":
		return "Автоматическое исправление остановлено. Добавьте в задачу ответы на открытые вопросы и новые требования, затем запустите ее заново"
	case "review_reject":
		return "Итоговое ревью отклонило изменения. Уточните критерии приёмки"
	case "check_red", "check_failure", "check_exit":
		return "Проверка не прошла. Сверьте команды и коды выхода в checks"
	case "question_expired":
		return "Время на ответ истекло. Добавьте решение в задачу и повторите запуск"
	case "question_repeated":
		return "Модель повторила вопрос, на который уже есть ответ. Укажите решение прямо в задаче"
	case "question_wait_disabled":
		return "Нужно уточнение. Дополните задачу или повторите запуск в терминале без --quiet"
	case piProcess:
		return "Не удалось получить ответ от Pi. Убедитесь, что pi есть в PATH. Проверьте авторизацию и timeout"
	case "claude_subscription_required":
		return "Для ревью нужен вход в Claude Code по подписке Claude"
	case "claude_process":
		return "Не удалось получить ответ от Claude Code. Проверьте доступность claude и модели из профиля"
	case "claude_event_protocol", "claude_image_attestation", "claude_usage_credits_enabled":
		return "Claude Code не подтвердил условия запуска. Проверьте модель, версию CLI и условия подписки"
	case routesUnavailable, quotaExhausted:
		return "Модели из профиля недоступны. Проверьте авторизацию и лимиты подписки"
	case piEventProtocol, piAssistantResponse, piRoleSchema:
		if kind == "thinking" {
			return "Pi не подтвердил заданный уровень thinking. Проверьте возможности модели и профиль"
		}
		if kind == "length" {
			return "Ответ модели оборвался из-за ограничения длины. Сузьте задачу или разделите ее на части"
		}
		return "Модель ответила в неверном формате. Уточните задачу и повторите запуск"
	}
	return ""
}

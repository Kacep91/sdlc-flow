package flow

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func terminalJournal(t *testing.T) *runJournal {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fd, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fd.Close() })
	return &runJournal{runDirectory: &runDirectory{dir: fd}}
}

func TestTerminalDurableProgress(t *testing.T) {
	d := terminalJournal(t)
	var out bytes.Buffer
	ui := terminal{out: &out}
	c := &config{allowSingleWriter: true}
	stop := ui.watch(d, c, time.Now())
	if err := d.durableRow(journalRow("plan", "started", nil), func() error { return errors.New("rollback") }); err == nil {
		t.Fatal("commit should fail")
	}
	send := func(stage, event string, details object) {
		t.Helper()
		if err := d.journal(stage, event, merge(details, object{"summary": "private text", "attempt_id": "private id"})); err != nil {
			t.Fatal(err)
		}
	}
	send("code", "started", nil)
	send("code", "finished", nil)
	c.writePaths = map[string][]string{"tests": {"check.go"}}
	send("code", "started", nil)
	send("tests", "started", nil)
	send("tests", "finished", nil)
	send("code", "finished", nil)
	send("check:1", "started", object{"candidate_attempt": 2})
	send("run", "finished", object{"reason_code": "empty_patch"})
	stop()
	if ui.finish("stopped", errors.New("private role error"), d.dir.Name(), time.Now()) != 2 {
		t.Fatal("wrong stop code")
	}
	text := out.String()
	if strings.Contains(text, "План") || strings.Contains(text, "private text") || strings.Contains(text, "private role") ||
		strings.Count(text, "Код") != 2 || !strings.Contains(text, "Код + тесты · параллельно") ||
		!strings.Contains(text, "попытка 2") || !strings.Contains(text, "Патч пуст") || strings.ContainsAny(text, "\r\x1b") {
		t.Fatal(text)
	}
}

func TestTerminalDocsChecksAndAuthor(t *testing.T) {
	failed := publicStage(object{"stage": "check:2", "event": "finished", "check_kind": "docs", "reason_code": "check_red"})
	if !strings.Contains(failed.reason, "документации") || strings.Contains(failed.reason, "checks") {
		t.Fatal(failed.reason)
	}
	for _, external := range []bool{false, true} {
		d := terminalJournal(t)
		c := &config{checks: []check{{argv: []string{"sdlc", "structure"}}}}
		c.enableDocs()
		if external {
			c.checks = append(c.checks, check{argv: []string{"private"}})
		}
		out, diag := captureOutput(t, 0, "", func() int {
			opts := startOptions{docs: true, patchOnly: true}
			ui := newTerminal(opts)
			ui.header(opts, true)
			ui.describeChecks(c)
			stop := ui.watch(d, c, time.Now())
			d.progress(stageEvent{stage: "code", start: true})
			stop()
			return ui.finish("ok", nil, d.dir.Name(), time.Now())
		})
		if out != filepath.Join(d.dir.Name(), "result.patch")+"\n" || strings.Contains(diag, "private") ||
			!strings.Contains(diag, "Автор документации") || !strings.Contains(diag, "пустые документы") ||
			!strings.Contains(diag, "новые локальные ссылки в Markdown") || !strings.Contains(diag, "прошла встроенную проверку") ||
			strings.Contains(diag, "только структура") || strings.Contains(diag, "внешние команды") != external ||
			strings.Contains(diag, "Тесты проекта не запускаются") == external {
			t.Fatal(out, diag)
		}
	}
}

func TestTerminalDocumentationWaves(t *testing.T) {
	d := terminalJournal(t)
	var out bytes.Buffer
	ui := terminal{out: &out}
	c := &config{}
	c.enableDocs()
	stop := ui.watch(d, c, time.Now())
	page := object{"docs_phase": "write", "docs_waves": 3, "docs_wave": 2, "docs_writer": 6, "docs_writers": 8}
	nav := object{"docs_phase": "navigation", "docs_waves": 3, "docs_writer": 1, "docs_writers": 1}
	continued := merge(page, object{"continuation_of": "private-id"})
	err := d.durableRows(nil,
		journalRow("code", "started", merge(page, object{"path": "private.md", "summary": "private task"})),
		journalRow("code", "finished", merge(page, object{"start_retry": true})),
		journalRow("code", "started", continued),
		journalRow("code", "finished", continued),
		journalRow("code", "started", continued),
		journalRow("code", "finished", merge(continued, object{"resumed": true})),
		journalRow("code", "started", nav),
		journalRow("code", "finished", nav),
	)
	stop()
	if err != nil {
		t.Fatal(err)
	}
	text := out.String()
	const title = "волна 2/3 · автор 6/8"
	if strings.Count(text, title+" · продолжение") != 2 || !strings.Contains(text, title+" · повторный запуск") ||
		!strings.Contains(text, title+" · из прошлого запуска") || strings.Count(text, "сборка навигации") != 1 ||
		strings.Contains(text, "private") || strings.Contains(text, "тесты") {
		t.Fatal(text)
	}
}

func TestTerminalDocumentationStageFields(t *testing.T) {
	row := object{"stage": "code", "event": "started", "docs_phase": "write",
		"docs_wave": 1, "docs_waves": 1, "docs_writer": 1, "docs_writers": 1}
	decoded, err := strictJSON(jsonBytes(row))
	if err != nil {
		t.Fatal(err)
	}
	if e := publicStage(decoded.(object)); e.stage != "code" || !strings.Contains(e.docTitle, "волна 1/1 · автор 1/1") {
		t.Fatal(e)
	}
	for _, invalid := range []object{
		{"stage": "plan"}, {"docs_phase": "private"}, {"docs_wave": 0}, {"docs_wave": 2},
		{"docs_waves": 4}, {"docs_writer": "private"}, {"docs_writers": 0}, {"docs_writer": 2},
		{"docs_phase": "navigation"},
	} {
		if got := publicStage(merge(row, invalid)).docTitle; got != "" {
			t.Fatal("в заголовок попали неверные данные", got)
		}
	}
}

func TestTerminalDocumentationStops(t *testing.T) {
	for code, want := range map[string]string{
		"docs_plan":       "каждый путь указан ровно один раз",
		"docs_incomplete": "не все страницы",
		"docs_draft":      "проверку текста",
	} {
		event := publicStage(journalRow("run", "finished", object{"status": "stopped", "reason_code": code, "summary": "private.md"}))
		var out bytes.Buffer
		ui := terminal{out: &out, reason: event.reason}
		if ui.finish("stopped", stopped("private"), t.TempDir(), time.Now()) != 2 ||
			!strings.Contains(out.String(), want) || strings.Contains(out.String(), "private") {
			t.Fatal(code, out.String())
		}
	}
}

func TestTerminalApplyModes(t *testing.T) {
	for _, opts := range []startOptions{{}, {patchOnly: true}, {quiet: true}, {quiet: true, patchOnly: true}} {
		d := terminalJournal(t)
		out, diag := captureOutput(t, 0, "private task\n", func() int {
			ui := newTerminal(opts)
			ui.stdinTTY = true
			ui.header(opts, true)
			if _, err := readStartTask(t.Context(), ui, "-", 100); err != nil {
				t.Fatal(err)
			}
			stop := ui.watch(d, &config{}, time.Now())
			for _, stage := range []string{"publish", "apply"} {
				if stage == "apply" && opts.patchOnly {
					continue
				}
				if err := d.journal(stage, "started", nil); err != nil {
					t.Fatal(err)
				}
			}
			stop()
			return ui.finish("ok", nil, d.dir.Name(), time.Now())
		})
		if out != filepath.Join(d.dir.Name(), "result.patch")+"\n" || strings.Contains(diag, "private") || opts.quiet && diag != "" {
			t.Fatal(out, diag)
		}
		if opts.quiet {
			continue
		}
		mode, stage, result := "применить изменения", "Применение изменений", "Изменения применены"
		if opts.patchOnly {
			mode, stage, result = "только патч", "Сохранение патча · без применения", "Проект не изменён"
		}
		before, _, prompt := strings.Cut(diag, "Задача (")
		if !prompt || !strings.Contains(before, mode) || !strings.Contains(diag, stage) || !strings.Contains(diag, result) {
			t.Fatal(diag)
		}
	}
}

func TestTerminalApplyFailures(t *testing.T) {
	for _, tc := range []struct {
		status string
		err    error
		code   int
		want   string
	}{
		{"stopped", stopped("private error"), 2, "Конфликт"},
		{"unknown", errors.Join(errApplyPartial, errors.New("private error")), 3, "полностью отменить"},
		{"unknown", context.Canceled, 3, "Проверьте файлы проекта"},
	} {
		dir := t.TempDir()
		out, diag := captureOutput(t, tc.code, "", func() int {
			ui := terminal{out: os.Stderr, published: true}
			return ui.finish(tc.status, tc.err, dir, time.Now())
		})
		if out != "" || !strings.Contains(diag, tc.want) || !strings.Contains(diag, filepath.Join(dir, "result.patch")) ||
			strings.Contains(diag, "private error") || strings.Contains(strings.ToLower(diag), "патч не применён") {
			t.Fatal(out, diag)
		}
	}
}

func TestTerminalSlowOutput(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	d := terminalJournal(t)
	ui := terminal{out: w}
	stop := ui.watch(d, &config{}, time.Now())
	defer stop()
	defer r.Close()
	done := make(chan struct{})
	go func() {
		for range 200 {
			d.progress(stageEvent{stage: "plan", start: true})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("journal observer blocked on output")
	}
}

func TestTerminalSafeMessages(t *testing.T) {
	stopped := publicStage(object{"stage": "run", "event": "finished", "status": "stopped", "reason_code": "source_changed"})
	if !strings.Contains(stopped.reason, "изменились") {
		t.Fatal(stopped)
	}
	var out bytes.Buffer
	ui := terminal{out: &out, width: 20}
	ui.header(startOptions{dir: "dir\x1b[2J\r\n\u202e"}, true)
	ui.prompt(&pendingQuestion{question: roleQuestion{text: "Что?\x1b[2J", choices: []object{{"label": "Да\r\n"}}}}, false)
	if strings.ContainsAny(out.String(), "\x1b\r\u202e") || !strings.Contains(out.String(), "\nрабочая папка\n") {
		t.Fatal(out.String())
	}
	for err, want := range map[error]string{
		protocolFailure("length", 2):                        "длины",
		piFailure{code: piProcess}:                          "PATH",
		errors.New("source folder changed after discovery"): "изменились",
		errors.New("private provider error"):                "лимиты",
	} {
		if got := startFailure(err); !strings.Contains(got, want) || strings.Contains(got, "private") {
			t.Fatal(got)
		}
	}
}

func TestTerminalAnswerBinding(t *testing.T) {
	d := terminalJournal(t)
	lease, err := d.lease()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err = d.setPhase("open"); err != nil {
		t.Fatal(err)
	}
	w := workflow{ctx: t.Context(), directory: d, questionTimeout: 5 * time.Second, revision: 1}
	q, err := w.openQuestion(step{stage: "plan", ref: object{"revision": 1, "attempt_id": "r1:2"}},
		roleResult{parsed: roleQuestion{text: "Как?", choices: []object{{"id": "a", "label": "Так"}}}})
	if err != nil {
		t.Fatal(err)
	}
	deadline := q.deadline
	retries := 0
	d.prompt = func(_ *pendingQuestion, retry bool) {
		if retry {
			retries++
		}
	}
	r, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer writer.Close()
	old := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = old }()
	if _, err := writer.WriteString("3\n"); err != nil {
		t.Fatal(err)
	}
	if err = w.pollTerminalAnswer(q); err != nil || retries != 1 || q.deadline != deadline {
		t.Fatal("invalid choice accepted or deadline reset", err)
	}
	if _, err := writer.WriteString("1\n"); err != nil {
		t.Fatal(err)
	}
	answer, err := w.awaitQuestion(q, "plan")
	if err != nil || answer["response"].(object)["choiceId"] != "a" || w.answers != 1 {
		t.Fatal(answer, err)
	}
}

func TestTerminalRead(t *testing.T) {
	for _, line := range []bool{false, true} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := readStartInput(ctx, r, 100, line); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		w.WriteString("первая\nвторая")
		w.Close()
		data, err := readStartInput(t.Context(), r, 100, line)
		if err != nil || line && string(data) != "первая" || !line && string(data) != "первая\nвторая" {
			t.Fatal(string(data), err)
		}
	}
}

package flow

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDeferredStartRequiresCommittedPatchAndNewOutput(t *testing.T) {
	flags := []string{"--committed", "--patch-only", "--out=/new"}
	if _, err := parseStart(append(flags, "--defer-questions", "--restart")); err == nil {
		t.Fatal("принят --restart без --retry-from")
	}
	if opts, err := parseStart(append(flags, "--retry-from=/old", "--restart")); err != nil || !opts.restart || !opts.deferQuestions {
		t.Fatal(opts, err)
	}
	for _, mode := range [][]string{{"--defer-questions"}, {"--retry-from", "/old"}, {"--defer-questions", "--retry-from=/old"}} {
		opts, err := parseStart(slices.Concat(flags, mode))
		if err != nil || !opts.deferQuestions {
			t.Fatal(opts, err)
		}
		for i := range flags {
			if _, err := parseStart(slices.Concat(flags[:i], flags[i+1:], mode)); err == nil {
				t.Errorf("запуск без %s разрешен", flags[i])
			}
		}
	}
	for _, arg := range []string{"--retry-from=old", "--retry-from", "--defer-questions=true"} {
		if _, err := parseStart(append(flags, arg)); err == nil {
			t.Errorf("принят параметр %s", arg)
		}
	}
	if _, err := parseStart([]string{"--committed", "--patch-only", "--out=new", "--defer-questions"}); err == nil {
		t.Fatal("принят относительный путь в --out")
	}
}

func TestDeferredDryRunLeavesInputsAndOutputAlone(t *testing.T) {
	if linuxPatchOnly {
		t.Skip("dry-run fixture uses a plain folder unavailable on Linux")
	}
	root := startFixture(t)
	if err := os.Mkdir("ci", 0700); err != nil {
		t.Fatal(err)
	}
	startOutput(t, 0, "", "ci", "--dry-run")
	startProcess = func(cmd *exec.Cmd) error {
		var reply string
		switch {
		case slices.Contains(cmd.Args, "--show-toplevel"):
			reply = cmd.Dir + "\n"
		case slices.Contains(cmd.Args, "HEAD^{commit}"):
			reply = strings.Repeat("a", 40) + "\n"
		case slices.Contains(cmd.Args, "ls-tree"):
		default:
			t.Fatal("лишний вызов", cmd.Path)
		}
		cmd.Path = "/usr/bin/printf"
		cmd.Args = []string{cmd.Path, "%s", reply}
		return cmd.Start()
	}
	startOutput(t, 0, "", "./run", "--dry-run", "--committed", "--patch-only", "--task=missing", "--restart",
		"--out", filepath.Join(root, "new"), "--retry-from", filepath.Join(root, "old"))
	for _, name := range []string{"state", "old", "new"} {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(name, err)
		}
	}
}

func deferredFixture(t *testing.T) (*workflow, *os.File) {
	t.Helper()
	d := terminalJournal(t)
	out, err := filepath.EvalSymlinks(d.dir.Name())
	if err != nil || os.Chmod(out, 0700) != nil {
		t.Fatal("не удалось подготовить папку запуска", err)
	}
	lease, err := d.lease()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lease.Close() })
	if err := d.setPhase("open"); err != nil {
		t.Fatal(err)
	}
	w := &workflow{ctx: t.Context(), directory: d, out: out, revision: 1, patchOnly: true, piUsage: &piUsage{},
		task: "текст задачи\n", deferred: &deferredRun{profileHash: deferredHash([]byte("профиль\n"))}}
	w.deferred.taskHash = deferredHash([]byte(w.task))
	w.autoTree = w.openHeadTree(strings.Repeat("a", 40))
	s := step{stage: "plan", ref: w.ref(nil)}
	question := roleQuestion{text: "Как разделять слова?", choices: []object{{"id": "dash", "label": "Дефисом"}}}
	_, _, err = w.answerRoleQuestion(s, roleResult{status: "question", parsed: question}, nil)
	var stopped *stoppedError
	if !errors.As(err, &stopped) || w.reasonCode != "question_wait_disabled" {
		t.Fatal(err, w.reasonCode)
	}
	return w, lease
}

func TestDeferredSkipsLiveQuestionsAndOtherStops(t *testing.T) {
	for _, reason := range []string{"default", "live", "missing", "unknown", "cancel", "review_reject", "question_repeated", "amend_analysis", "pending", "revision", "limit"} {
		t.Run(reason, func(t *testing.T) {
			w, _ := deferredFixture(t)
			status := "stopped"
			switch reason {
			case "default":
				w.deferred = nil
			case "live":
				w.question.opened = time.Now()
			case "missing":
				w.question = nil
			case "unknown":
				status = "unknown"
			case "cancel":
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				w.ctx = ctx
			case "amend_analysis":
				w.question.stage, w.question.amendmentID = reason, "note"
			case "pending":
				if err := w.directory.saveInbox([]amendmentEntry{{id: "note", state: "pending", revision: 1, deadline: 1}}); err != nil {
					t.Fatal(err)
				}
			case "revision":
				w.revision = 2
			case "limit":
				w.decisions = make([]object, deferredLimit)
			default:
				w.reasonCode = reason
			}
			got, err := w.finishRun(status, "")
			if reason == "cancel" {
				status = "unknown"
			}
			if err != nil || got != status {
				t.Fatal(got, err)
			}
			if exists, err := w.directory.exists(deferredName); err != nil || exists {
				t.Fatal("лишний файл с вопросом", err)
			}
		})
	}
}

func TestDeferredQuestionNeedsClosedRunAndMatchingJournal(t *testing.T) {
	w, lease := deferredFixture(t)
	d := w.directory
	before := time.Now().Add(deferredTTL)
	if status, err := w.finishRun("stopped", ""); err != nil || status != "stopped" {
		t.Fatal(status, err)
	}
	if w.question.deadline.Before(before) || w.question.deadline.After(time.Now().Add(deferredTTL)) {
		t.Fatal("срок ответа отличается от 24 часов")
	}
	if exists, err := d.exists(questionName); exists || err != nil {
		t.Fatal("открылся вопрос в терминале", err)
	}
	path := filepath.Join(w.out, deferredName)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte("текст задачи")) || bytes.Contains(data, []byte("профиль")) || bytes.Contains(data, []byte(w.out)) {
		t.Fatal("в файл попали данные запуска", err)
	}
	check := func(want bool) {
		t.Helper()
		err := d.gate(func() error { _, err := d.deferred(); return err })
		if (err == nil) != want {
			t.Fatal("доступность вопроса", want, err)
		}
	}
	check(false)
	lease.Close()
	check(true)
	if err := os.WriteFile(path, bytes.ReplaceAll(data, []byte("Дефисом"), []byte("Пробелом")), 0600); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.journal("run", "finished", object{"status": "unknown"}); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestDeferredAnswerRejectedIfInvalidOrAlreadySaved(t *testing.T) {
	w, lease := deferredFixture(t)
	if _, err := w.finishRun("stopped", ""); err != nil {
		t.Fatal(err)
	}
	lease.Close()
	d := w.directory
	err := d.gate(func() error {
		q, err := d.deferred()
		if err != nil {
			return err
		}
		for _, bad := range []object{nil, {}, {"text": " \n"}, {"text": "\xff"}, {"text": strings.Repeat("x", answerFileLimit)},
			{"choiceId": "space"}, {"choiceId": "dash", "text": "ответ"}} {
			if err := d.saveDeferredAnswer(q, bad); err == nil {
				t.Fatal("некорректный ответ сохранен")
			}
		}
		if answer, err := d.deferredAnswer(q); err != nil || answer != nil {
			t.Fatal(answer, err)
		}
		if err := d.saveDeferredAnswer(q, object{"choiceId": "dash"}); err != nil {
			return err
		}
		if err := d.saveDeferredAnswer(q, object{"text": "другой ответ"}); err == nil {
			t.Fatal("ответ перезаписан")
		}
		answer, err := d.deferredAnswer(q)
		if err != nil || len(answer) != 1 || answer["choiceId"] != "dash" {
			t.Fatal(answer, err)
		}
		q.deadline = 1
		if _, err := d.deferredAnswer(q); err != expiredDeferred {
			t.Fatal("истекший ответ принят", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDeferredRetryKeepsDecisionsAndOnlyOneRunnerCanUseTheAnswer(t *testing.T) {
	w, lease := deferredFixture(t)
	first := roleQuestion{text: "Нужны ли тесты?", choices: []object{}}
	w.decisions = []object{merge(first.values(), object{"stage": "explore", "revision": 1, "id": "first", "response": object{"text": "Да, нужны"}})}
	d := w.directory
	if err := d.replace(askDecisionsName, object{"decisions": w.decisions}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.finishRun("stopped", ""); err != nil {
		t.Fatal(err)
	}
	lease.Close()
	data, err := os.ReadFile(filepath.Join(w.out, deferredName))
	if err != nil || bytes.Contains(data, []byte(first.text)) || bytes.Contains(data, []byte("Да, нужны")) {
		t.Fatal("вопрос содержит прошлое решение", err)
	}
	retry := func() *workflow {
		return deferredRetry(t, w)
	}
	if err := retry().retryDeferred(false); err == nil {
		t.Fatal("разрешен запуск без ответа")
	}
	if err := d.gate(func() error {
		q, err := d.deferred()
		if err != nil {
			return err
		}
		return d.saveDeferredAnswer(q, object{"choiceId": "dash"})
	}); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{deferredName, deferredAnswerName, askDecisionsName} {
		path := filepath.Join(w.out, file)
		info, err := os.Stat(path)
		if err != nil || info.Mode() != 0600 || os.Chmod(path, 0644) != nil {
			t.Fatal(file, info, err)
		}
		if err := retry().retryDeferred(false); err == nil {
			t.Fatal("принят файл с правами 0644", file)
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, field := range []string{"head", "task", "profile"} {
		next := retry()
		switch field {
		case "head":
			next.autoTree.head = strings.Repeat("b", 40)
		case "task":
			next.deferred.taskHash = deferredHash([]byte(strings.TrimSpace(w.task)))
		case "profile":
			next.deferred.profileHash = deferredHash([]byte("профиль"))
		}
		if err := next.retryDeferred(false); err == nil {
			t.Fatal("запуск разрешен после изменения", field)
		}
	}
	a, b := retry(), retry()
	for _, next := range []*workflow{a, b} {
		if err := next.retryDeferred(false); err != nil {
			t.Fatal(err)
		}
		if len(next.decisions) != 2 || !next.repeatedQuestion("explore", first) || !next.repeatedQuestion("plan", w.question.question) {
			t.Fatal("потерялось решение или не распознан повтор вопроса")
		}
		prepareDeferredRetry(t, next)
	}
	result := make(chan error, 2)
	go func() { result <- a.retryDeferred(true) }()
	go func() { result <- b.retryDeferred(true) }()
	one, two := <-result, <-result
	if !(one == nil && two == busyDeferred || one == busyDeferred && two == nil) {
		t.Fatal(one, two)
	}
	if err := retry().retryDeferred(false); err != busyDeferred {
		t.Fatal("ответ доступен во время повтора", err)
	}
	if a.deferred.claim == nil {
		a = b
	}
	a.reasonCode = "review_reject"
	if status, err := a.finishRun("stopped", ""); err != nil || status != "stopped" {
		t.Fatal(status, err)
	}
	if err := retry().retryDeferred(false); err != usedDeferred {
		t.Fatal("ответ доступен после запуска", err)
	}
}

func TestDeferredWriteFailureRollsBackStop(t *testing.T) {
	w, _ := deferredFixture(t)
	d := w.directory
	if err := d.writeNew(deferredName+".pending", 0600, nil); err != nil {
		t.Fatal(err)
	}
	if status, err := w.finishRun("stopped", ""); err == nil || status != "" {
		t.Fatal(status, err)
	}
	if exists, err := d.exists(deferredName); err != nil || exists {
		t.Fatal("появился вопрос после ошибки записи", err)
	}
	if found, err := d.hasJournalRow(func(line []byte) bool { return bytes.Contains(line, []byte(`"stage":"run"`)) }); err != nil || found {
		t.Fatal("в журнале осталась запись об остановке", err)
	}
}

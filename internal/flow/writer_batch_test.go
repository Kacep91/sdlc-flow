package flow

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func writerStream(answer object) string {
	message := object{"role": "assistant", "provider": "fixture", "model": "writer", "stopReason": "stop",
		"content": []object{{"type": "text", "text": string(jsonBytes(answer))}}}
	var stream []byte
	for _, event := range []object{{"type": "session"}, {"type": "agent_start"}, {"type": "message_end", "message": message},
		{"type": "agent_end", "willRetry": false}, {"type": "agent_settled", "aborted": false}} {
		stream = append(stream, jsonLine(event)...)
	}
	return string(stream)
}

func writerWorkflow(t *testing.T, paths []string) *workflow {
	t.Helper()
	d := terminalJournal(t)
	lease, err := d.lease()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lease.Close() })
	if err := d.journal("run", "started", object{"revision": 1, "attempt_id": "run"}); err != nil {
		t.Fatal(err)
	}
	p := defaultAutomatic()
	p.roots = []string{"."}
	model := modelRoute{"fixture", "writer", "low"}
	w := &workflow{ctx: t.Context(), directory: d, out: d.dir.Name(), piDir: d.dir.Name(), revision: 1, deferred: &deferredRun{},
		activeAuthors: map[string]step{}, current: sourceFiles{}, piUsage: &piUsage{}, checkpoint: &roleCheckpoint{entries: object{}},
		config: &config{automatic: &p, fileLimit: 64, inputLimit: 1 << 20, outputLimit: 1 << 20, timeout: 5 * time.Second,
			roles:      map[string]object{"explore": sol62.selection(), "plan": astra63.selection(), "plan_review": opus.selection(), "code": model.selection()},
			writePaths: map[string][]string{"code": paths}, docParallel: 5}}
	w.config.enableDocs()
	w.autoTree = w.openHeadTree(strings.Repeat("a", 40))
	w.autoTree.trees[w.autoTree.head] = map[string][]treeEntry{"readme.md": {{name: "README.md", mode: "100644"}}}
	return w
}

func TestWriterCheckpointLimits(t *testing.T) {
	for _, tc := range []struct {
		docs  bool
		limit int
	}{{false, 64}, {true, 128}} {
		policy := defaultAutomatic()
		w := &workflow{config: &config{docs: tc.docs, automatic: &policy}, revision: 1, checkpoint: &roleCheckpoint{entries: object{}}}
		record := func() {
			inv := invocation{writePaths: []string{fmt.Sprintf("%d.md", w.attempt)}}.withRoute(sol62)
			w.recordRole(step{stage: "code", ref: w.ref(nil)}, inv, object{"status": "ok",
				"files": []any{object{"path": inv.writePaths[0], "text": "Текст"}}}, false)
		}
		for range tc.limit {
			record()
		}
		if len(w.checkpoint.entries) != tc.limit {
			t.Fatal("Потеряны записи в пределах лимита", tc.limit)
		}
		record()
		if w.checkpoint.entries != nil {
			t.Fatal("Превышен лимит записей", tc.limit)
		}
		w.checkpoint = &roleCheckpoint{entries: object{}, size: (16 << 20) - 1}
		record()
		if w.checkpoint.entries != nil {
			t.Fatal("Размер сохраненных ответов превысил 16 МиБ")
		}
	}
}

func TestWriterAssignment(t *testing.T) {
	w := writerWorkflow(t, []string{"a.md", "b.md"})
	original := startProcess
	defer func() { startProcess = original }()
	startProcess = func(*exec.Cmd) error {
		return errors.New("Запуск автора запрещен в этом тесте")
	}
	job := roleJob{role: "code", paths: []string{"a.md"}}
	for _, path := range []string{"a.md", "outside.md"} {
		jobs := []roleJob{job, {role: "code", paths: []string{path}}}
		if err := w.runWriters(jobs, sourceFiles{}); err == nil || w.attempt != 0 {
			t.Fatal("Запустились авторы с повторным или недоступным путем", path)
		}
	}
	s := step{stage: "code", ref: w.ref(nil)}
	inv := invocation{writePaths: job.paths}.withRoute(sol62)
	q := roleQuestion{text: "Указывать версию?", choices: []object{}}
	w.recordRole(s, inv, object{"status": "question", "question": q.text}, false)
	entry := w.checkpoint.lookup(s)
	entry["write_paths"] = []string{"b.md"}
	if _, err := w.resumeRole(s, inv, entry); err != invalidCheckpoint {
		t.Fatal("Восстановился вопрос с подмененным путем")
	}
	w.checkpoint.decisions = []object{merge(q.values(), object{"stage": "code", "id": "second"})}
	w.checkpoint.questionAttempt = "r1:2"
	if _, _, err := w.resumeQuestion(s, roleResult{parsed: q}, nil); err != invalidCheckpoint || len(w.decisions) != 0 {
		t.Fatal("Первый автор получил ответ на такой же вопрос второго автора")
	}
}

func TestWriterStructureRedScope(t *testing.T) {
	w := &workflow{config: &config{writePaths: map[string][]string{
		"code": {"app.go", "other.go"}, "tests": {"app_test.go", "other_test.go"},
	}}}
	report := object{"exit_code": 1, "stderr": "structure: \"app.go\": invalid Go syntax at line 1"}
	owner := func(testsOnly bool) (string, []string, error) {
		return w.redRepairOwner("red", []object{report}, testsOnly)
	}
	if author, _, err := owner(false); err != nil || author != "" {
		t.Fatal("Вывод команды не должен определять автора", err)
	}
	for _, path := range []string{"read-only.go", "app.go"} {
		report["failed_path"] = path
		if _, _, err := owner(path == "app.go"); err == nil || w.reasonCode != "repair_unresolved" {
			t.Fatal("Доработка вышла за пределы разрешенных файлов", path, err)
		}
	}
	report["failed_path"] = "app_test.go"
	if author, paths, err := owner(true); err != nil || author != "tests" || !slices.Equal(paths, []string{"app_test.go"}) {
		t.Fatal("Для исправления нужен только тест с ошибкой", err)
	}
	w.checkpoint = &roleCheckpoint{pendingRepair: object{"stage": "tests", "status": "red", "check_id": "check:1",
		"exit_code": json.Number("1"), "write_paths": []any{"app_test.go"}}}
	report["failed_path"] = "other_test.go"
	if _, _, err := owner(false); err != changedRed {
		t.Fatal("После ответа изменился файл с ошибкой", err)
	}
}

func TestWriterDocsRedScope(t *testing.T) {
	pages := []string{"a.md", "b.md"}
	w := &workflow{config: &config{docs: true, writePaths: map[string][]string{"code": pages}}}
	report := object{"exit_code": 1, "stderr": "Ошибка в b.md"}
	owner := func() (string, []string, error) { return w.redRepairOwner("red", []object{report}, false) }
	if _, paths, err := owner(); err != nil || !slices.Equal(paths, pages) {
		t.Fatal("Проверка без указания страницы изменила область доработки", err)
	}
	report["failed_path"] = "other.md"
	if _, _, err := owner(); err == nil || w.reasonCode != "repair_unresolved" {
		t.Fatal("Автору разрешена запись за пределами задания")
	}
	report["failed_path"] = "a.md"
	for _, pending := range []object{nil, {"stage": "code", "status": "red", "check_id": "check:1",
		"exit_code": json.Number("1"), "write_paths": []any{"a.md"}}} {
		w.checkpoint = &roleCheckpoint{pendingRepair: pending}
		if author, paths, err := owner(); err != nil || author != "code" || !slices.Equal(paths, []string{"a.md"}) {
			t.Fatal("Для доработки нужна только страница с ошибкой", err)
		}
	}
	report["failed_path"] = "b.md"
	if _, _, err := owner(); err != changedRed {
		t.Fatal("После ответа сменилась страница с ошибкой", err)
	}
	delete(report, "failed_path")
	if _, _, err := owner(); err != changedRed {
		t.Fatal("После ответа область доработки расширилась", err)
	}
}

func TestWriterBatchDeferredQuestions(t *testing.T) {
	paths := []string{"a.md", "b.md", "c.md", "d.md", "e.md"}
	// До последней партии готовы 58 страниц. Вместе с планом и вопросами будет больше 64 записей
	ready := make([]string, 63-len(paths))
	for i := range ready {
		ready[i] = fmt.Sprintf("page-%02d.md", i)
	}
	all := slices.Concat(ready, paths)
	jobs := make([]roleJob, len(paths))
	for i, path := range paths {
		jobs[i] = roleJob{role: "code", paths: []string{path},
			pack: object{"documentation": object{"phase": "write", "wave": 2, "writer": i + 1, "writers": len(paths)}},
			ref:  object{"docs_phase": "write", "docs_waves": 2, "docs_wave": 2, "docs_writer": i + 1, "docs_writers": len(paths)}}
	}
	original := startProcess
	defer func() { startProcess = original }()
	question := writerStream(object{"status": "question", "question": "Указывать версию?"})
	var previous *runDirectory
	var saved deferredQuestion
	var decisions []object
	var prefix int
	for answered := 0; answered <= deferredLimit; answered++ {
		w := writerWorkflow(t, all)
		if previous == nil {
			record := func(stage string, answer object, targets ...string) {
				raw, err := strictJSON(jsonBytes(answer))
				if err != nil {
					t.Fatal(err)
				}
				inv := invocation{writePaths: targets}.withRoute(routeOf(w.config.roles[stage]))
				w.recordRole(step{stage: stage, ref: w.ref(nil)}, inv, raw, false)
			}
			record("explore", object{"status": "ok", "findings": []string{"Страницы"}, "code": all,
				"tests": []string{}, "read": []string{"README.md"}})
			record("plan", object{"status": "ok", "steps": []string{"Описать команды"}, "interfaces": []string{"CLI"},
				"acceptance": []string{"Примеры работают"}, "waves": [][]string{ready, paths}})
			record("plan_review", object{"status": "approve", "reason": "План охватывает все команды"})
			for _, name := range ready {
				record("code", object{"status": "ok", "files": []object{{"path": name, "text": "Текст"}}}, name)
			}
			prefix = w.attempt
		} else {
			w.attempt, w.decisions = prefix, decisions
			if err := w.loadCheckpoint(previous, saved); err != nil {
				t.Fatal(err)
			}
		}
		answer := ""
		if answered > 0 {
			answer = writerStream(object{"status": "ok", "files": []object{{"path": paths[answered-1], "text": "Текст"}}})
		}
		startProcess = func(cmd *exec.Cmd) error {
			cmd.Path, cmd.Err = "/bin/sh", nil
			cmd.Args = []string{cmd.Path, "-c", `request=$(/bin/cat)
case "$request" in
  *'"question_response"'*) printf '%s' "$request" > request.json && printf '%s' "$2" ;;
  *) printf '%s' "$1" ;;
esac`, "fixture", question, answer}
			return cmd.Start()
		}
		files := sourceFiles{}
		var stop *stoppedError
		err := w.runWriters(jobs, files)
		if !errors.As(err, &stop) || w.reasonCode != "question_wait_disabled" || w.question.attemptID != fmt.Sprintf("r1:%d", prefix+answered+1) {
			t.Fatal("Нарушен порядок вопросов", answered, err)
		}
		if len(w.activeAuthors) != 0 || len(w.current) != 0 || len(files) != answered || len(w.decisions) != answered {
			t.Fatal("Потеряны результаты партии или остались незакрытые попытки", answered)
		}
		if answered > 0 {
			req, err := w.directory.read("request.json", 1<<20)
			if err != nil || req == nil || w.piUsage.total.calls != 1 {
				t.Fatal("Ожидался один вызов автора после ответа", err)
			}
			pack := req["package"].(object)
			writer, _ := integer(pack["documentation"].(object)["writer"])
			targets, _ := stringList(pack["write_paths"])
			if writer != answered || pack["question_response"].(object)["id"] != saved.ID || !slices.Equal(targets, jobs[answered-1].paths) {
				t.Fatal("Автор получил чужой ответ или путь", answered)
			}
		}
		wantQueued := 0
		if answered < deferredLimit {
			wantQueued = len(paths) - answered - 1
			previous = w.directory.runDirectory
			saved = deferredQuestion{ID: w.question.id}
			err := previous.gate(func() error {
				var err error
				saved.checkpointHash, err = w.saveCheckpoint(previous)
				return err
			})
			if err != nil || saved.checkpointHash == "" {
				t.Fatal("Вопросы не сохранились", err)
			}
			decisions = append(decisions, merge(w.question.question.values(), object{"stage": "code", "revision": 1,
				"id": saved.ID, "response": object{"text": fmt.Sprint(answered)}}))
		}
		checkWriterJournal(t, w, len(paths)+answered, wantQueued)
	}
}

func checkWriterJournal(t *testing.T, w *workflow, attempts, wantQueued int) {
	t.Helper()
	started, finished := map[string]int{}, stringSet{}
	var queued []int
	_, err := w.directory.hasJournalRow(func(line []byte) bool {
		raw, err := strictJSON(line)
		if err != nil {
			t.Fatal(err)
		}
		row := raw.(object)
		if row["stage"] != "code" {
			return false
		}
		id := str(row["attempt_id"])
		writer, _ := integer(row["docs_writer"])
		if writer == 0 || row["docs_phase"] != "write" || row["paths"] != nil || row["question"] != nil {
			t.Fatal("Неверные публичные поля автора", id)
		}
		if row["event"] == "started" {
			started[id] = writer
		} else {
			if started[id] != writer || finished[id] || row["status"] == "cancelled" {
				t.Fatal("Ошибка закрытия попытки", id)
			}
			finished[id] = true
			if row["queued"] == true {
				queued = append(queued, writer)
			}
		}
		if first := str(row["continuation_of"]); first != "" && started[first] != writer {
			t.Fatal("Продолжение передано другому автору", id)
		}
		return false
	})
	if err != nil || len(started) != attempts || len(finished) != attempts || len(queued) != wantQueued || !slices.IsSorted(queued) {
		t.Fatal("Журнал потерял попытки или порядок вопросов", attempts, queued, err)
	}
}

package flow

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func checkpointFixture(t *testing.T) (*workflow, deferredQuestion) {
	t.Helper()
	policy := defaultAutomatic()
	policy.roots = []string{"."}
	cfg := &config{automatic: &policy, fileLimit: 10, outputLimit: 1 << 20, repairRetries: 1,
		subscriptionRoutes: true, routeMatrix: subscriptionMatrix, roles: map[string]object{}}
	for _, stage := range roles {
		cfg.roles[stage] = cfg.routesFor(stage)[0].selection()
	}
	d := terminalJournal(t)
	lease, err := d.lease()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lease.Close() })
	w := &workflow{ctx: t.Context(), config: cfg, directory: d, revision: 1, deferred: &deferredRun{},
		checkpoint: &roleCheckpoint{entries: object{}}, routeState: &routeState{}, piUsage: &piUsage{}}
	w.autoTree = w.openHeadTree(strings.Repeat("a", 40))
	record := func(s step, route modelRoute, response object) {
		if !slices.Contains(cfg.routesFor(s.stage), route) || !cfg.routeAllowed(s.stage, route) {
			t.Error("Маршрут не подходит роли", s.stage)
			return
		}
		w.routeState.remember(s.stage, route.physical())
		inv := invocation{payload: []byte(s.stage)}.withRoute(route)
		if s.stage == "code" {
			inv.writePaths = []string{"app.go"}
		}
		if s.stage == "tests" {
			inv.writePaths = []string{"app_test.go"}
		}
		w.recordRole(s, inv, response, false)
	}
	record(step{stage: "explore", ref: w.ref(nil)}, ccDeepSeekLow, object{"status": "ok", "findings": []any{"Обработчик"},
		"read": []any{}, "code": []any{"app.go"}, "tests": []any{"app_test.go"}})
	record(step{stage: "plan", ref: w.ref(nil)}, astra63, object{"status": "ok", "steps": []any{"Добавить проверку"},
		"interfaces": []any{"Mode"}, "acceptance": []any{"Пустой режим запрещен"}})
	record(step{stage: "plan_review", ref: w.ref(nil)}, opus, object{"status": "approve", "reason": "План подходит"})
	code := step{stage: "code", ref: w.ref(nil)}
	tests := step{stage: "tests", ref: w.ref(nil)}
	var group sync.WaitGroup
	group.Go(func() {
		record(code, ccDeepSeek, object{"status": "ok", "files": []any{object{"path": "app.go", "text": "package app"}}})
	})
	question := "Пустая строка допустима?\x1b[31m"
	group.Go(func() {
		record(tests, ccGLM, object{"status": "question", "question": question})
	})
	group.Wait()
	w.question = &pendingQuestion{stage: "tests", id: "empty", attemptID: str(tests.ref["attempt_id"])}
	q := deferredQuestion{ID: w.question.id, Stage: w.question.stage, Question: roleQuestion{text: question, choices: []object{}}}
	if err := d.gate(func() error {
		if err := d.replace(routeCooldownName, object{goProvider: 12345}); err != nil {
			return err
		}
		q.checkpointHash, err = w.saveCheckpoint(d.runDirectory)
		return err
	}); err != nil || q.checkpointHash == "" {
		t.Fatal("Вопрос с управляющим символом не сохранился", err)
	}
	w.checkpoint, w.routeState, w.question = nil, nil, nil
	w.decisions = []object{merge(q.Question.values(), object{"id": q.ID, "stage": q.Stage, "response": object{"text": "Нет"}, "revision": 1})}
	return w, q
}

func TestResumeRestoresActualModelsAndKeepsQuota(t *testing.T) {
	w, q := checkpointFixture(t)
	if err := w.loadCheckpoint(w.directory.runDirectory, q); err != nil {
		t.Fatal(err)
	}
	if ms, ok := integer(w.checkpoint.cooldown[goProvider]); len(w.decisions) != 0 || !ok || ms != 12345 {
		t.Fatal("Ограничение подписки потерялось или решение применилось до вопроса")
	}
	author := step{stage: "code", ref: object{"attempt_id": "r1:4"}}
	inv := invocation{payload: []byte("code"), writePaths: []string{"app.go"}}.withRoute(sol62)
	result, err := w.invokeRole(w.ctx, author, inv)
	if err != nil || result.process["resumed"] != true || result.route != ccDeepSeek || w.piUsage.total.calls != 0 {
		t.Fatal("Не восстановилась модель автора", err)
	}
	w.applyChanges(sourceFiles{}, "code", result)
	if w.authorModels["code"][0]["provider"] != ccProvider ||
		!w.routeState.used["code"][ccDeepSeek.physical()] || !w.routeState.used["tests"][ccGLM.physical()] {
		t.Fatal("Не восстановились модель автора и занятые роли")
	}
	inv.payload = []byte("другой запрос")
	if _, err := w.invokeRole(w.ctx, author, inv); err != invalidCheckpoint {
		t.Fatal("Ответ подошел к другому запросу", err)
	}
}

func TestResumeRedAdvisorKeepsPatchAccessForSharedModel(t *testing.T) {
	cfg := &config{subscriptionRoutes: true, routeMatrix: subscriptionMatrixV2}
	state := &routeState{}
	if !state.restore(cfg, object{"tests": []any{ccDeepSeekLow.physical()}}) ||
		!state.used["tests"][ccDeepSeekLow.physical()] {
		t.Fatal("Потерялась модель автора тестов")
	}
	if cfg.routeAllowed("red_advisor", sol62) {
		t.Fatal("Советнику разрешили модель вне ревью")
	}
	if !cfg.routeAllowed("red_advisor", goDeepSeekHigh) {
		t.Fatal("Советнику запретили модель ревьюера из-за модели автора тестов")
	}
	if !state.restore(cfg, object{"tests": []any{ccDeepSeekLow.physical()},
		"red_advisor": []any{goDeepSeekHigh.physical()}}) {
		t.Fatal("Совпадение с моделью тестов заблокировало восстановление советника")
	}
	if (&routeState{}).restore(cfg, object{"red_advisor": []any{sol62.physical()}}) {
		t.Fatal("Восстановление пропустило советника с моделью вне маршрутов ревью")
	}
}

func TestRestoreAllowsSharedModelsAndKeepsLaneRoutes(t *testing.T) {
	cfg := &config{subscriptionRoutes: true, routeMatrix: subscriptionMatrixV2}
	var state routeState
	used := object{
		"plan":        []any{astra63.physical()},
		"review":      []any{astra63.physical()},
		"code":        []any{ccGLM.physical()},
		"tests":       []any{ccDeepSeekLow.physical()},
		"red_advisor": []any{goDeepSeekHigh.physical()},
	}
	if !state.restore(cfg, used) {
		t.Fatal("Совпадение моделей между ролями заблокировало восстановление")
	}
	for lane, expected := range map[string]string{
		"plan": astra63.physical(), "review": astra63.physical(), "code": ccGLM.physical(),
		"tests": ccDeepSeekLow.physical(), "red_advisor": goDeepSeekHigh.physical(),
	} {
		if !state.used[lane][expected] {
			t.Fatal("Не восстановился занятый маршрут", lane)
		}
	}
	for name, invalid := range map[string]object{
		"модель чужой роли":  {"tests": []any{ccGLM.physical()}},
		"дубль модели":       {"tests": []any{ccDeepSeekLow.physical(), ccDeepSeekLow.physical()}},
		"пустой список":      {"tests": []any{}},
		"советник вне ревью": {"red_advisor": []any{sol62.physical()}},
	} {
		if (&routeState{}).restore(cfg, invalid) {
			t.Fatal("Восстановление приняло недопустимый маршрут", name)
		}
	}
}

func TestCheckpointRejectsDamagedFileBeforeUsingAnswer(t *testing.T) {
	w, q := checkpointFixture(t)
	d := w.directory.runDirectory
	path := filepath.Join(d.dir.Name(), checkpointName)
	data, err := os.ReadFile(path)
	if err != nil || deferredHash(data) != q.checkpointHash || bytes.Contains(data, []byte("stdout")) {
		t.Fatal("Не совпадает хеш файла или в нем остался вывод процесса", err)
	}
	reject := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := w.loadCheckpoint(d, q); err != invalidCheckpoint || w.checkpoint != nil || w.routeState != nil {
			t.Fatal("Удалось восстановить поврежденную копию", err)
		}
	}
	reject(t, os.Chmod(path, 0644))
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	reject(t, os.WriteFile(path, append(slices.Clone(data), ' '), 0600))
	reject(t, os.Truncate(path, checkpointLimit+1))
	old, err := strictJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	old.(object)["version"] = 1
	delete(old.(object), "pending_repair")
	previous := jsonLine(old)
	if err := os.WriteFile(path, previous, 0600); err != nil {
		t.Fatal(err)
	}
	q.checkpointHash = deferredHash(previous)
	if err := w.loadCheckpoint(d, q); err != changedEngine {
		t.Fatal("Старая версия должна требовать полного запуска", err)
	}
	cases := map[string]func(object){
		"модель вне маршрута":          func(entry object) { entry["selection"] = astra63.selection() },
		"неверный уровень рассуждений": func(entry object) { entry["selection"] = ccDeepSeekLow.selection() },
		"файл другого автора":          func(entry object) { entry["response"].(object)["files"].([]any)[0].(object)["path"] = "app_test.go" },
		"секрет в файле": func(entry object) {
			entry["response"].(object)["files"].([]any)[0].(object)["text"] = "password=" + strings.Repeat("x", 20)
		},
		"ответ с лишним полем": func(entry object) { entry["response"].(object)["stdout"] = "log" },
		"неизвестный статус":   func(entry object) { entry["response"].(object)["status"] = "unknown" },
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			raw, err := strictJSON(data)
			if err != nil {
				t.Fatal(err)
			}
			damage(raw.(object)["entries"].(object)["r1:4"].(object))
			broken := jsonLine(raw)
			q.checkpointHash = deferredHash(broken)
			reject(t, os.WriteFile(path, broken, 0600))
		})
	}
}

func TestCheckpointSkipsUnsafeOrOversizedResponses(t *testing.T) {
	w, q := checkpointFixture(t)
	w.config.automatic.secret = []*regexp.Regexp{regexp.MustCompile("внутренний номер")}
	for _, text := range []string{"внутренний номер", "длинный ответ"} {
		w.checkpoint = &roleCheckpoint{entries: object{}}
		if text == "длинный ответ" {
			w.checkpoint.size = checkpointLimit - 1
		}
		w.recordRole(step{stage: "plan", ref: w.ref(nil)}, invocation{}, object{"status": "question", "question": text}, false)
		if w.checkpoint.entries != nil {
			t.Fatal("Осталась неполная копия запуска")
		}
	}
	w.config.routeMatrix = subscriptionMatrixV2
	if err := w.loadCheckpoint(w.directory.runDirectory, q); err != changedEngine {
		t.Fatal("Смена маршрутов не потребовала полного запуска", err)
	}
}

func TestResumeRedAdvisorRejectsPrivateContext(t *testing.T) {
	for _, name := range []string{"интерактивный ответ", "открытый вопрос", "изменение требований"} {
		t.Run(name, func(t *testing.T) {
			w := &workflow{config: &config{roles: map[string]object{"review": astra63.selection()}}, decisions: []object{{"id": "empty"}},
				deferred: &deferredRun{retryFrom: "old"}}
			switch name {
			case "интерактивный ответ":
				w.deferred = nil
			case "открытый вопрос":
				w.question = &pendingQuestion{}
			case "изменение требований":
				w.analyzed = []analyzedAmendment{{effect: "contract"}}
			}
			var stop *stoppedError
			if _, _, err := w.adviseRedRepair(nil, nil, nil, ""); !errors.As(err, &stop) || w.reasonCode != "repair_private_context" {
				t.Fatal("Советник получил доступ к закрытым данным", err)
			}
		})
	}
}

func TestResumeMissingReviewerTakesPriorityOverPrivateContext(t *testing.T) {
	for _, q := range []*pendingQuestion{nil, {}} {
		w := &workflow{config: &config{roles: map[string]object{"review": sol62.selection()}}, question: q}
		_, _, err := w.adviseRedRepair(nil, nil, nil, "")
		var stop *stoppedError
		if !errors.As(err, &stop) || w.reasonCode != "repair_reviewer_missing" ||
			!strings.Contains(err.Error(), "openai-codex/gpt-6.3-astra") || !strings.Contains(err.Error(), "mini_review или review") {
			t.Fatal("Нет подсказки, какую модель назначить на ревью", err)
		}
	}
}

func TestResumePendingMiniRepairChargesOnceAfterTwoAnswers(t *testing.T) {
	d := terminalJournal(t)
	lease, err := d.lease()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := d.journal("run", "started", object{"revision": 1, "attempt_id": "run"}); err != nil {
		t.Fatal(err)
	}
	policy := defaultAutomatic()
	model := modelRoute{"fixture", "writer", "low"}
	original := sourceFiles{}
	previous := sourceFiles{"app.go": {data: []byte("package app")}}
	paths := []any{"app_test.go"}
	c := &roleCheckpoint{entries: object{}, repairs: []object{{
		"stage": "code", "write_paths": []any{"app.go"}, "selection": sol62.selection(),
		"candidate_sha256": deferredHash(jsonBytes(implementation(original, original))),
		"response":         object{"status": "ok", "files": []any{object{"path": "app.go", "text": "package app"}}},
	}}, priorRejection: object{"reason": "Нет проверки пустой строки", "repair_paths": paths},
		pendingRepair: object{"stage": "tests", "status": "mini_reject", "write_paths": paths,
			"candidate_sha256": deferredHash(jsonBytes(implementation(original, previous)))},
		decisions: []object{
			{"stage": "tests", "id": "empty", "question": "Проверять пустой ввод?", "choices": []object{}, "response": object{"text": "Да"}},
			{"stage": "tests", "id": "spaces", "question": "Учитывать пробелы?", "choices": []object{}, "response": object{"text": "Нет"}},
		}}
	w := &workflow{ctx: t.Context(), directory: d, out: d.dir.Name(), piDir: d.dir.Name(), checkpoint: c, revision: 1, repairsLeft: 2,
		current: sourceFiles{}, piUsage: &piUsage{}, config: &config{inputLimit: 65536, outputLimit: 65536, timeout: 5 * time.Second,
			automatic: &policy, frozen: &frozenSnapshot{files: original}, roles: map[string]object{"tests": model.selection()},
			writePaths: map[string][]string{"code": {"app.go"}, "tests": {"app_test.go", "other_test.go"}}}}
	w.autoTree = w.openHeadTree(strings.Repeat("a", 40))
	w.endRoleReplay()
	start := startProcess
	defer func() { startProcess = start }()
	startProcess = func(cmd *exec.Cmd) error {
		reply := object{"status": "ok", "files": []object{{"path": "app_test.go", "text": "package app"}}}
		message := object{"role": "assistant", "provider": model.provider, "model": model.model, "stopReason": "stop",
			"content": []object{{"type": "text", "text": string(jsonBytes(reply))}}}
		var stream []byte
		for _, event := range []object{{"type": "session"}, {"type": "agent_start"}, {"type": "message_end", "message": message},
			{"type": "agent_end", "willRetry": false}, {"type": "agent_settled", "aborted": false}} {
			stream = append(stream, jsonLine(event)...)
		}
		cmd.Path, cmd.Err = "/bin/sh", nil
		cmd.Args = []string{cmd.Path, "-c", `/bin/cat > request.json && printf '%s' "$1"`, "fixture", string(stream)}
		return cmd.Start()
	}
	_, attempt, err := w.restoreRepairs(original, object{})
	if err != nil || attempt != 3 || w.repairsLeft != 0 || w.piUsage.repairs.calls != 1 || c.pendingRepair != nil || len(c.repairs) != 2 {
		t.Fatal("После двух вопросов должна завершиться вторая доработка", attempt, w.repairsLeft, err)
	}
	req, err := d.read("request.json", 65536)
	if err != nil || req["role"] != "tests" {
		t.Fatal("Доработка ушла другому автору", err)
	}
	pack := req["package"].(object)
	if !bytes.Equal(jsonBytes(pack["write_paths"]), jsonBytes(paths)) || pack["repair"].(object)["reason"] != c.priorRejection["reason"] ||
		pack["question_response"].(object)["id"] != "spaces" || !bytes.Equal(jsonBytes(pack["decisions"]), jsonBytes(c.decisions[:1])) {
		t.Fatal("Автор не получил замечание, разрешенный путь или решение по своему вопросу")
	}
	err = w.repair("tests", []string{"app_test.go"}, original, w.current, pack, pack["repair"].(object), attempt, "")
	if err == nil || w.reasonCode != "repair_limit" || w.piUsage.repairs.calls != 1 {
		t.Fatal("После двух доработок лимит должен остановить следующий вызов", err)
	}
}

func TestResumePendingRedRequiresSameFailedCheck(t *testing.T) {
	paths := []string{"app.go"}
	pending, err := strictJSON(jsonBytes(object{"status": "red", "stage": "code", "write_paths": paths,
		"candidate_sha256": deferredHash(nil), "check_id": "check:1", "exit_code": 4}))
	if err != nil {
		t.Fatal(err)
	}
	c := &roleCheckpoint{pendingRepair: pending.(object), priorRejection: object{"reason": "Нет теста", "repair_paths": []any{"app_test.go"}}}
	cfg := &config{checks: []check{{red: map[int]bool{4: true}}}, writePaths: map[string][]string{"code": {"app.go", "other.go"}}}
	if !validPendingRepair(c.pendingRepair, c.priorRejection, cfg.writePaths["code"], cfg.checks) {
		t.Fatal("Старое замечание помешало продолжить доработку после RED")
	}
	w := &workflow{config: cfg, checkpoint: c}
	report := object{"exit_code": 4, "stderr": "Другое время выполнения"}
	author, allowed, err := w.redRepairOwner("red", []object{report}, false)
	if err != nil || author != "code" || !slices.Equal(allowed, paths) {
		t.Fatal("Сменился автор или набор файлов", err)
	}
	for _, reports := range [][]object{{{"exit_code": 0}}, {{"exit_code": 5}}, {{"exit_code": 0}, report}} {
		status := "red"
		if len(reports) == 1 && reports[0]["exit_code"] == 0 {
			status = "ok"
		}
		if _, _, err := w.redRepairOwner(status, reports, false); err != changedRed {
			t.Fatal("Изменился результат проверки, доработка продолжилась", err)
		}
	}
}

package flow

import (
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"sdlc-flow/internal/prompts"
)

const (
	checkpointName    = ".checkpoint.json"
	checkpointLimit   = 16 << 20
	checkpointRoles   = 64
	checkpointVersion = 2
	restartHint       = " Чтобы начать заново с вашим ответом, добавьте --restart к --retry-from"
	invalidCheckpoint = deferredError("Не удалось проверить сохраненные ответы ролей." + restartHint)
	changedEngine     = deferredError("Версия программы, инструкции или маршруты изменились." + restartHint)
	changedRed        = deferredError("Повторная проверка не подтвердила прежний RED." + restartHint)
)

type roleCheckpoint struct {
	mu sync.Mutex
	// Номер попытки назначаем до параллельного запуска авторов. Порядок ответов может меняться
	entries         object
	repairs         []object
	pendingRepair   object
	priorRejection  object
	size            int
	initial         int // сколько решений уже было в первом запросе
	decisions       []object
	questionAttempt string
	cooldown        object
	authorsDone     bool
	queued          []object
}

func (c *config) checkpointRoleLimit() int {
	if c.docs {
		// Помимо страниц сохраняем поиск, план и продолжения после вопросов
		return 2 * checkpointRoles
	}
	return checkpointRoles
}

func (w *workflow) endRoleReplay() {
	if c := w.checkpoint; c != nil {
		c.authorsDone = true
		if c.decisions != nil {
			w.decisions = c.decisions
		}
	}
}

func (c *roleCheckpoint) lookup(s step) object {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, _ := c.entries[str(s.ref["attempt_id"])].(object)
	return entry
}

func requestHash(inv invocation) string {
	return deferredHash(jsonBytes(object{"argv": inv.argv, "payload_sha256": deferredHash(inv.payload), "write_paths": inv.writePaths}))
}

func safeCheckpointResponse(value any, policy *automaticPolicy) bool {
	switch v := value.(type) {
	case string:
		// В вопросе допустимы управляющие символы. Текст файлов отдельно проверяем в validateRoleResult
		return !containsSecret([]byte(v), policy)
	case object:
		for _, field := range v {
			if !safeCheckpointResponse(field, policy) {
				return false
			}
		}
	case []any:
		for _, item := range v {
			if !safeCheckpointResponse(item, policy) {
				return false
			}
		}
	default:
		return false
	}
	return true
}

func (w *workflow) recordRole(s step, inv invocation, answer any, corrected bool) {
	c := w.checkpoint
	entry := object{"stage": s.stage, "request_sha256": requestHash(inv), "selection": inv.selection,
		"corrected": corrected, "response": answer}
	if corrected {
		_, hint, _ := strings.Cut(inv.guidance, correctionInstruction)
		entry["hint"] = hint
	}
	if w.config.docs && s.stage == "code" {
		entry["write_paths"] = slices.Clone(inv.writePaths)
	}
	size := len(jsonBytes(entry))
	safe := size <= checkpointLimit && safeCheckpointResponse(answer, w.config.automatic)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !safe || size > checkpointLimit-c.size || len(c.entries) >= w.config.checkpointRoleLimit() {
		c.entries = nil
		return
	}
	if c.entries != nil {
		c.entries[str(s.ref["attempt_id"])] = entry
		c.size += size
	}
}

// Сохраняем всю волну после завершения обоих авторов и до применения ответов.
// При вопросе ни одна половина исправления не попадет в следующий кандидат.
func (w *workflow) recordRepairs(jobs []roleJob, results []roleResult) {
	c := w.checkpoint
	if c == nil {
		return
	}
	c.pendingRepair = nil
	if c.entries == nil {
		return
	}
	candidate := implementation(w.config.frozen.files, w.current)
	entries := make([]object, len(jobs))
	for i, job := range jobs {
		if !safeCheckpointResponse(results[i].repairResponse, w.config.automatic) {
			c.entries = nil
			return
		}
		entries[i] = object{"stage": job.role, "selection": results[i].route.selection(), "response": results[i].repairResponse, "write_paths": job.paths}
	}
	entry := entries[0]
	entry["candidate_sha256"] = deferredHash(jsonBytes(candidate))
	if len(entries) == 2 {
		entry["second"] = entries[1]
	}
	c.size += len(jsonBytes(entry))
	if c.size > checkpointLimit || len(c.repairs) >= checkpointRoles {
		c.entries = nil
		return
	}
	c.repairs = append(c.repairs, entry)
}

func repairEntries(entry object) []object {
	if second, ok := entry["second"].(object); ok {
		return []object{entry, second}
	}
	return []object{entry}
}

func (w *workflow) restoreRepairs(original sourceFiles, pack object) (object, int, error) {
	c := w.checkpoint
	if c == nil {
		return nil, 1, nil
	}
	// После доработки проверяем последнюю версию. Иначе можно опубликовать уже отклоненный патч
	for i, wave := range c.repairs {
		if wave["candidate_sha256"] != deferredHash(jsonBytes(implementation(original, w.current))) {
			return nil, 0, invalidCheckpoint
		}
		entries := repairEntries(wave)
		specs := make([]step, len(entries))
		for j, entry := range entries {
			stage := str(entry["stage"])
			paths, _ := stringList(entry["write_paths"])
			if !permittedRepairPaths(paths, w.config.writePaths[stage]) {
				return nil, 0, invalidCheckpoint
			}
			specs[j] = step{stage: stage, ref: object{"candidate_attempt": i + 1, "repair": true}}
		}
		steps, err := w.begin(specs, true, false)
		if err != nil {
			return nil, 0, err
		}
		changed := false
		for j, entry := range entries {
			paths, _ := stringList(entry["write_paths"])
			result, err := w.restoredResult(steps[j], invocation{writePaths: paths}, entry)
			if err != nil {
				return nil, 0, err
			}
			if err := w.finishRole(steps[j], result); err != nil {
				return nil, 0, err
			}
			changed = w.applyChanges(w.current, steps[j].stage, result) || changed
		}
		if !changed {
			return nil, 0, invalidCheckpoint
		}
	}
	attempt := len(c.repairs) + 1
	if pending := c.pendingRepair; pending != nil {
		if pending["candidate_sha256"] != deferredHash(jsonBytes(implementation(original, w.current))) {
			return nil, 0, invalidCheckpoint
		}
		// После вопроса автора замечание остается открытым. Ревьюерам нужна уже исправленная версия
		if pending["status"] == "review_reject" {
			if err := w.repairReview(original, w.current, pack, c.priorRejection, attempt); err != nil {
				return nil, 0, err
			}
			attempt++
		} else if pending["status"] == "mini_reject" {
			problem := merge(c.priorRejection, object{"status": "mini_reject"})
			paths, _ := stringList(pending["write_paths"])
			if err := w.repair(str(pending["stage"]), paths, original, w.current, pack, problem, attempt, ""); err != nil {
				return nil, 0, err
			}
			attempt++
		}
	}
	return c.priorRejection, attempt, nil
}

func (w *workflow) resumeRole(s step, inv invocation, entry object) (roleResult, error) {
	selection := entry["selection"].(object)
	route := routeOf(selection)
	if entry["corrected"] == true {
		inv.guidance += correctionInstruction + str(entry["hint"])
	}
	if entry["stage"] != s.stage || entry["request_sha256"] != requestHash(inv.withRoute(route)) {
		return roleResult{}, invalidCheckpoint
	}
	if w.config.docs && s.stage == "code" {
		paths, _ := entry["write_paths"].([]string)
		if !slices.Equal(paths, inv.writePaths) {
			return roleResult{}, invalidCheckpoint
		}
	}
	return w.restoredResult(s, inv, entry)
}

func (w *workflow) restoredResult(s step, inv invocation, entry object) (roleResult, error) {
	selection := entry["selection"].(object)
	route := routeOf(selection)
	process := object{"resumed": true}
	if w.routeState != nil {
		process["routing"] = []object{merge(selection, object{"outcome": "resumed"})}
	}
	result, err := w.validateRoleResult(s, inv, roleResult{route: route, process: process}, entry["response"])
	if err != nil {
		return roleResult{}, invalidCheckpoint
	}
	return result, nil
}

func (w *workflow) resumeQuestion(s step, result roleResult, ref object) (object, object, error) {
	c := w.checkpoint
	n := len(w.decisions)
	decision := c.decisions[n]
	question := result.parsed.(roleQuestion)
	if decision["stage"] != s.stage || !question.matches(decision) ||
		n == len(c.decisions)-1 && c.questionAttempt != s.ref["attempt_id"] {
		return nil, nil, invalidCheckpoint
	}
	details := merge(result.measurements(s), object{"question_id": decision["id"]})
	if err := w.finish(s, "question", details); err != nil {
		return nil, nil, err
	}
	delete(w.activeAuthors, str(s.ref["attempt_id"]))
	w.decisions = c.decisions[:n+1]
	answer := merge(question.values(), object{"id": decision["id"], "response": decision["response"]})
	return answer, merge(ref, object{"continuation_of": s.ref["attempt_id"]}), nil
}

func checkpointEngine(c *config) (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	instructions, routes := object{}, object{}
	for _, lane := range slices.Concat(c.roleNames(), []string{"red_advisor", "format_advisor"}) {
		instructions[lane] = prompts.ForRole(lane, c.docs)
		if c.routed() {
			var selections []object
			for _, route := range c.routesFor(lane) {
				selections = append(selections, route.selection())
			}
			routes[lane] = selections
		} else {
			routes[lane] = c.roles[lane]
		}
	}
	hash.Write(jsonBytes(object{"system": prompts.System, "discovery": prompts.Discovery(c.docs, c.allowSingleWriter), "prompts": instructions,
		"routes": routes, "matrix": c.routeMatrix}))
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func (w *workflow) saveCheckpoint(d *runDirectory) (string, error) {
	c := w.checkpoint
	if c == nil || len(c.entries) == 0 || w.question == nil || w.revision != 1 || w.bundle != nil {
		return "", w.finishQueuedQuestion(false)
	}
	engine, err := checkpointEngine(w.config)
	if err != nil {
		return "", w.finishQueuedQuestion(false)
	}
	used, cooldown := object{}, object{}
	if w.routeState != nil {
		for reservation, models := range w.routeState.used {
			for model := range models {
				list, _ := used[reservation.lane].([]string)
				used[reservation.lane] = append(list, model)
			}
		}
		for _, models := range used {
			slices.Sort(models.([]string))
		}
		resets, err := d.readWithMode(routeCooldownName, 1024, 0600)
		if err != nil || !validCooldown(resets) {
			return "", invalidCheckpoint
		}
		maps.Copy(cooldown, resets)
	}
	if c.priorRejection != nil && containsSecret([]byte(str(c.priorRejection["reason"])), w.config.automatic) {
		return "", w.finishQueuedQuestion(false)
	}
	data := jsonLine(object{"version": checkpointVersion, "engine_sha256": engine, "initial": c.initial,
		"entries": c.entries, "repairs": c.repairs, "prior_rejection": c.priorRejection, "pending_repair": c.pendingRepair,
		"used": used, "cooldown": cooldown, "question_id": w.question.id,
		"question_attempt": w.question.attemptID})
	if len(data) > checkpointLimit {
		return "", w.finishQueuedQuestion(false)
	}
	if err := d.writeNew(checkpointName, 0600, data); err != nil || d.sync() != nil {
		return "", deferredError("Не удалось сохранить ответы ролей. Проверьте права на папку запуска и свободное место")
	}
	return deferredHash(data), w.finishQueuedQuestion(true)
}

func (w *workflow) finishQueuedQuestion(saved bool) error {
	c := w.checkpoint
	if c == nil || len(c.queued) == 0 {
		return nil
	}
	rows := c.queued
	c.queued = nil
	if saved {
		for _, row := range rows {
			row["queued"] = true
		}
	}
	return w.directory.durableRows(nil, rows...)
}

func (w *workflow) loadCheckpoint(d *runDirectory, q deferredQuestion) error {
	f, err := d.file(checkpointName, os.O_RDONLY)
	if err != nil {
		return invalidCheckpoint
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || info.Mode() != 0600 || info.Size() > checkpointLimit {
		return invalidCheckpoint
	}
	data, err := readLimited(f, checkpointLimit, checkpointName)
	if err != nil || deferredHash(data) != q.checkpointHash {
		return invalidCheckpoint
	}
	raw, err := strictJSON(data)
	header, _ := raw.(object)
	version, ok := integer(header["version"])
	if err != nil || !ok {
		return invalidCheckpoint
	}
	if version != checkpointVersion {
		return changedEngine
	}
	record, err := fields(raw, "version engine_sha256 initial entries repairs prior_rejection pending_repair used cooldown question_id question_attempt", "checkpoint")
	if err != nil || record["question_id"] != q.ID || w.bundle != nil {
		return invalidCheckpoint
	}
	engineHash := str(record["engine_sha256"])
	if len(engineHash) != 64 || !headID.MatchString(engineHash) {
		return invalidCheckpoint
	}
	initial, ok := integer(record["initial"])
	entries, _ := record["entries"].(object)
	repairs, _ := record["repairs"].([]any)
	prior, _ := record["prior_rejection"].(object)
	pending, _ := record["pending_repair"].(object)
	used, _ := record["used"].(object)
	cooldown, _ := record["cooldown"].(object)
	if !ok || initial < 0 || initial >= len(w.decisions) || len(entries) == 0 ||
		len(entries) > w.config.checkpointRoleLimit() || used == nil || cooldown == nil || !validCooldown(cooldown) ||
		repairs == nil || len(repairs) > min(w.config.repairRetries, checkpointRoles) || prior == nil || pending == nil {
		return invalidCheckpoint
	}
	engine, err := checkpointEngine(w.config)
	if err != nil {
		return invalidCheckpoint
	}
	if engineHash != engine {
		return changedEngine
	}
	routes := &routeState{}
	if !w.config.routed() && (len(used) != 0 || len(cooldown) != 0) || !routes.restore(w.config, used) {
		return invalidCheckpoint
	}
	c := &roleCheckpoint{initial: initial, entries: entries, decisions: w.decisions, cooldown: cooldown, size: len(data),
		questionAttempt: str(record["question_attempt"])}
	if !c.validEntries(w, routes, repairs, prior, pending) {
		return invalidCheckpoint
	}
	if w.config.routed() {
		w.routeState = routes
	}
	w.checkpoint, w.decisions = c, c.decisions[:initial]
	return nil
}

func (s *routeState) restore(c *config, used object) bool {
	for lane, value := range used {
		models, ok := stringList(value)
		if !ok || len(models) == 0 || len(pathSet(models)) != len(models) {
			return false
		}
		for _, model := range models {
			routes := c.routesFor(lane)
			i := slices.IndexFunc(routes, func(r modelRoute) bool { return r.physical() == model })
			if i < 0 {
				return false
			}
			reservation, allowed := c.reservation(lane, routes[i])
			if !allowed || s.claim(c.routeMatrix, reservation, routes[i]) != "" {
				return false
			}
			s.complete(reservation, routes[i], true)
		}
	}
	return true
}

func (w *workflow) checkpointResult(entry object, routes *routeState, paths []string) (roleResult, error) {
	stage := str(entry["stage"])
	selection, err := fields(entry["selection"], "provider model thinking", "checkpoint model")
	route := routeOf(selection)
	if err != nil || len(jsonBytes(entry["response"])) > w.config.outputLimit || !safeCheckpointResponse(entry["response"], w.config.automatic) {
		return roleResult{}, invalidCheckpoint
	}
	if w.config.routed() {
		if !slices.Contains(w.config.routesFor(stage), route) || !routes.used[routeReservation{stage, stage}][route.physical()] {
			return roleResult{}, invalidCheckpoint
		}
	} else if route != routeOf(w.config.roles[stage]) {
		return roleResult{}, invalidCheckpoint
	}
	return w.validateRoleResult(step{stage: stage}, invocation{writePaths: paths}, roleResult{route: route}, entry["response"])
}

func (c *roleCheckpoint) validEntries(w *workflow, routes *routeState, repairs []any, prior, pending object) bool {
	questionAttempt := c.questionAttempt
	number, err := strconv.Atoi(strings.TrimPrefix(questionAttempt, "r1:"))
	if err != nil || questionAttempt != fmt.Sprintf("r1:%d", number) || number < 1 {
		return false
	}
	writes := map[string][]string{}
	done := stringSet{}
	pages := stringSet{}
	last := c.decisions[len(c.decisions)-1]
	for i := 1; i <= len(c.entries); i++ {
		id := fmt.Sprintf("r1:%d", i)
		entry, _ := c.entries[id].(object)
		stage := str(entry["stage"])
		keys := "stage request_sha256 selection corrected response"
		if entry["corrected"] == true {
			keys += " hint"
			if !hasText(entry["hint"]) || len(str(entry["hint"])) > 256 {
				return false
			}
		}
		paths := writes[stage]
		if w.config.docs && stage == "code" {
			keys += " write_paths"
			paths, _ = stringList(entry["write_paths"])
			if !permittedRepairPaths(paths, writes[stage]) || slices.ContainsFunc(paths, func(name string) bool { return pages[name] }) {
				return false
			}
			entry["write_paths"] = paths
		}
		_, err := fields(entry, keys, "checkpoint role")
		hash := str(entry["request_sha256"])
		_, corrected := entry["corrected"].(bool)
		if err != nil || !corrected || len(hash) != 64 || !headID.MatchString(hash) ||
			!slices.Contains([]string{"explore", "plan", "plan_review", "code", "tests"}, stage) ||
			i == 1 && stage != "explore" || w.config.docs && stage == "tests" {
			return false
		}
		result, err := w.checkpointResult(entry, routes, paths)
		if err != nil {
			return false
		}
		if stage == "explore" && result.status == "ok" {
			answer := result.parsed.(object)
			if answer["action"] == "ok" {
				scope := pathSelection{input: answer["read"].([]string), code: answer["code"].([]string), tests: answer["tests"].([]string)}
				if !w.selectionAllowed(scope) {
					return false
				}
				writes["code"], writes["tests"] = scope.code, scope.tests
			}
		}
		if slices.Contains(writers, stage) {
			done[stage] = result.status == "ok"
			if w.config.docs && done[stage] {
				if len(result.parsed.(changes)) != len(paths) {
					return false
				}
				for _, name := range paths {
					pages[name] = true
				}
			}
		}
		if id == questionAttempt && (stage != last["stage"] || result.status != "question" || !result.parsed.(roleQuestion).matches(last)) {
			return false
		}
	}
	if number <= len(c.entries) {
		return len(repairs) == 0 && len(prior) == 0 && len(pending) == 0
	}
	if len(writes) == 0 || !slices.Contains([]string{"code", "tests", "mini_review", "review", "extra_review"}, str(last["stage"])) {
		return false
	}
	if w.config.docs && len(pages) != len(writes["code"]) {
		return false
	}
	for role, paths := range writes {
		if len(paths) != 0 && !done[role] {
			return false
		}
	}
	for _, value := range repairs {
		const keys = "stage selection response write_paths"
		entry, err := optionalFields(value, keys+" candidate_sha256", "second", "checkpoint repair")
		hash := str(entry["candidate_sha256"])
		if err != nil || len(hash) != 64 || !headID.MatchString(hash) {
			return false
		}
		if value, ok := entry["second"]; ok {
			second, err := fields(value, keys, "second repair")
			if err != nil || !w.config.tiered() || entry["stage"] != "code" || second["stage"] != "tests" {
				return false
			}
		}
		for _, author := range repairEntries(entry) {
			stage := str(author["stage"])
			paths, _ := stringList(author["write_paths"])
			if !permittedRepairPaths(paths, writes[stage]) {
				return false
			}
			result, err := w.checkpointResult(author, routes, paths)
			if err != nil || result.status != "ok" {
				return false
			}
		}
		c.repairs = append(c.repairs, entry)
	}
	if len(prior) > 0 {
		paths, _ := stringList(prior["repair_paths"])
		if len(prior) != 2 || !hasText(prior["reason"]) || !safeCheckpointResponse(prior, w.config.automatic) ||
			!permittedRepairPaths(paths, writes["code"]) && !permittedRepairPaths(paths, writes["tests"]) &&
				!(w.config.tiered() && permittedRepairPaths(paths, slices.Concat(writes["code"], writes["tests"]))) {
			return false
		}
		c.priorRejection = prior
	}
	if slices.Contains(writers, str(last["stage"])) {
		allowed := writes[str(last["stage"])]
		if pending["status"] == "review_reject" {
			if !w.config.tiered() {
				return false
			}
			allowed = slices.Concat(writes["code"], writes["tests"])
		}
		if len(repairs) >= w.config.repairRetries || pending["stage"] != last["stage"] ||
			!validPendingRepair(pending, prior, allowed, w.config.candidateChecks()) {
			return false
		}
		c.pendingRepair = pending
	} else if len(pending) != 0 {
		return false
	}
	return true
}

func validPendingRepair(pending, prior object, allowed []string, checks []check) bool {
	paths, _ := stringList(pending["write_paths"])
	hash := str(pending["candidate_sha256"])
	if len(hash) != 64 || !headID.MatchString(hash) || !permittedRepairPaths(paths, allowed) {
		return false
	}
	switch pending["status"] {
	case "mini_reject", "review_reject":
		rejected, _ := stringList(prior["repair_paths"])
		return len(pending) == 4 && slices.Equal(paths, rejected)
	case "red":
		code, ok := integer(pending["exit_code"])
		for i, check := range checks {
			if pending["check_id"] == fmt.Sprintf("check:%d", i+1) {
				return len(pending) == 6 && ok && check.red[code]
			}
		}
	}
	return false
}

func (w *workflow) redRepairOwner(status string, checks []object, testsOnly bool) (string, []string, error) {
	var last object
	if len(checks) > 0 {
		last = checks[len(checks)-1]
	}
	var targets []string
	if path, ok := last["failed_path"]; ok {
		targets = []string{str(path)}
	} else if w.config.docs {
		targets = w.config.writePaths["code"]
	}
	if c := w.checkpoint; c != nil && c.pendingRepair != nil {
		pending := c.pendingRepair
		code, ok := integer(pending["exit_code"])
		// Время и текст диагностики меняются между запусками. Нужны та же проверка и тот же код выхода
		if status != "red" || pending["status"] != "red" || len(checks) == 0 || !ok ||
			pending["check_id"] != fmt.Sprintf("check:%d", len(checks)) || last["exit_code"] != code {
			return "", nil, changedRed
		}
		author := str(pending["stage"])
		paths, _ := stringList(pending["write_paths"])
		if !permittedRepairPaths(paths, w.config.writePaths[author]) || testsOnly && author != "tests" {
			return "", nil, invalidCheckpoint
		}
		if w.config.docs && author != "code" || targets != nil && !slices.Equal(paths, targets) {
			return "", nil, changedRed
		}
		return author, paths, nil
	}
	if targets != nil {
		author, err := w.repairAuthor(targets)
		if err != nil || testsOnly && author != "tests" || w.config.docs && author != "code" {
			return "", nil, w.stopFor("repair_unresolved", "Проверка указала файл за пределами разрешенной доработки")
		}
		return author, targets, nil
	}
	if testsOnly {
		return "tests", w.config.writePaths["tests"], nil
	}
	return "", nil, nil
}

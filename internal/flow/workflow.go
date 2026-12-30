package flow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

type workflow struct {
	ctx                                 context.Context
	repo, out, task, piDir, executable  string
	repoInfo                            os.FileInfo
	patchOnly, applied                  bool
	config                              *config
	directory                           *runJournal
	amendmentInput, publication         object
	profilePath, reasonCode, scenario   string
	redAdvisorFailure                   piFailure
	redAdvisorRouting                   any
	piUsage                             *piUsage
	routeState                          *routeState
	autoTree                            *headTree
	available, docTargets, sharedInputs stringSet
	decisions                           []object
	deferred                            *deferredRun
	checkpoint                          *roleCheckpoint
	waitMS, answers                     int
	previousPlan                        object
	current                             sourceFiles
	testsOnly                           bool
	bundle, askBundle                   *inputBundle
	imageModels                         map[string]bool
	analyzed                            []analyzedAmendment
	analyzing                           *analyzedAmendment
	questionTimeout                     time.Duration
	question                            *pendingQuestion
	activeAuthors                       map[string]step
	authorModels                        map[string][]object
	revision, attempt, repairsLeft      int
}

type piTotals struct {
	calls, measured, tokens int
}

func (t piTotals) details() object {
	return object{"calls": t.calls, "measured": t.measured, "tokens": t.tokens}
}

type piUsage struct {
	mu                    sync.Mutex
	total, repairs        piTotals
	models                map[string]piTotals
	advisors, corrections int
	partial               bool
}

func (u *piUsage) record(kind piCallKind, call piCallUsage) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.total.calls++
	switch kind {
	case piAdvisorCall:
		u.advisors++
	case piCorrectionCall:
		u.corrections++
	}
	repair := kind == piCorrectionCall || kind == piRepairCall
	if repair {
		u.repairs.calls++
	}
	u.partial = u.partial || !call.complete
	if call.model == "" {
		return
	}
	if u.models == nil {
		u.models = make(map[string]piTotals)
	}
	model := u.models[call.model]
	model.calls++
	// BB принимает только целые числа, которые JavaScript представляет точно
	const maxTokens = min(math.MaxInt, 1<<53-1)
	if call.tokens > 0 && call.tokens <= maxTokens-u.total.tokens {
		u.total.measured++
		u.total.tokens += call.tokens
		model.measured++
		model.tokens += call.tokens
		if repair {
			u.repairs.measured++
			u.repairs.tokens += call.tokens
		}
	}
	u.models[call.model] = model
}

func (u *piUsage) snapshot(incompleteRun bool) object {
	u.mu.Lock()
	defer u.mu.Unlock()

	models := make([]object, 0, len(u.models))
	for _, model := range slices.Sorted(maps.Keys(u.models)) {
		details := u.models[model].details()
		details["model"] = model
		models = append(models, details)
	}
	details := u.total.details()
	details["advisors"] = u.advisors
	details["corrections"] = u.corrections
	details["partial"] = incompleteRun || u.partial || u.total.measured != u.total.calls
	details["models"] = models
	details["repair_usage"] = u.repairs.details()
	return details
}

type analyzedAmendment struct {
	entry     amendmentEntry
	record    object
	bundle    *inputBundle
	effect    string
	forwarded bool
	corrected bool
}

func (w *workflow) amendmentEvent(a amendmentEntry, status string, details object) error {
	return w.directory.journal("amendment", "finished", merge(object{
		"status": status, "amendment_id": a.id, "revision": w.revision, "attempt_id": "amendment:" + a.id,
	}, details))
}

func (w *workflow) checkAmendment() error {
	entries, err := w.directory.amendmentEntries()
	if err != nil {
		return err
	}
	if len(entries) < len(w.analyzed) {
		return errors.New("amendment history disappeared")
	}
	for i, a := range entries {
		if i < len(w.analyzed) {
			previous := w.analyzed[i].entry
			if a.state != "queued" || a.id != previous.id || a.revision != previous.revision {
				return errors.New("amendment history changed")
			}
			continue
		}
		if a.state == "pending" && int(time.Now().UnixMilli()) < a.deadline {
			return errAmendmentPending
		}
		if a.state != "queued" {
			return w.stopFor("amendment_package", rejectedAmendment(a).Error())
		}
		return &replanError{entry: a}
	}
	return nil
}

func (w *workflow) checkPendingAmendment() error {
	return w.directory.gate(w.checkAmendment)
}

var errRevisionSuperseded = errors.New("revision superseded by clarification")
var errAmendmentPending = errors.New("amendment decoding is pending")

func (w *workflow) amendmentBoundary(next func() error) error {
	for {
		err := next()
		var pending *replanError
		switch {
		case errors.Is(err, errAmendmentPending):
			select {
			case <-w.ctx.Done():
				return w.ctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
		case errors.As(err, &pending):
			if err = w.resolveAmendment(pending.entry); err != nil {
				return err
			}
		default:
			return err
		}
	}
}

func amendmentReferences(entries []amendmentEntry) (amendmentEntry, object) {
	var latest amendmentEntry
	ids := make([]string, 0, len(entries))
	for _, a := range entries {
		if a.state == "queued" {
			latest = a
			ids = append(ids, a.id)
		}
	}
	result := object{}
	if latest.id != "" {
		result["amendment_id"] = latest.id
	}
	result["amendment_ids"] = ids
	return latest, result
}

func (w *workflow) ref(details object) object {
	w.attempt++
	return merge(object{"revision": w.revision, "attempt_id": fmt.Sprintf("r%d:%d", w.revision, w.attempt)}, details)
}

func (w *workflow) begin(specs []step, allowAmend, active bool) ([]step, error) {
	steps := make([]step, 0, len(specs))
	transaction := func() error {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if err := w.checkRunPath(); err != nil {
			return err
		}
		if allowAmend {
			if err := w.checkAmendment(); err != nil {
				return err
			}
		}
		charged := false
		for _, s := range specs {
			chargeRepair := !charged && s.ref["repair"] == true && s.ref["continuation_of"] == nil
			if chargeRepair && w.repairsLeft == 0 {
				return w.stopFor("repair_limit", "repair limit reached; see journal and attempt artifacts")
			}
			s.ref = w.ref(s.ref)
			if s.ref["continuation_of"] != nil {
				delete(s.ref, "plan_rework")
			}
			if err := w.directory.journal(s.stage, "started", s.ref); err != nil {
				return err
			}
			steps = append(steps, s)
			if chargeRepair {
				charged = true
				w.repairsLeft--
			}
			if active {
				w.activeAuthors[str(s.ref["attempt_id"])] = s
			}
			if s.stage == "plan" {
				for i := range w.analyzed {
					a := &w.analyzed[i]
					if (a.effect == "tests" || a.effect == "contract") && !a.forwarded {
						if err := w.amendmentEvent(a.entry, "forwarded", object{"plan_attempt_id": s.ref["attempt_id"]}); err != nil {
							return err
						}
						a.forwarded = true
					}
				}
			}
		}
		return nil
	}
	err := w.amendmentBoundary(func() error { return w.directory.gate(transaction) })
	return steps, err
}

func (w *workflow) finish(s step, status string, details object) error {
	return w.directory.gate(func() error {
		return w.directory.journal(s.stage, "finished", s.finishedDetails(status, details))
	})
}

func (w *workflow) runDetails(status string) (object, error) {
	phase, err := w.directory.phase()
	if err != nil {
		return nil, err
	}
	if phase != "closed" {
		if err = w.directory.setPhase("closed"); err != nil {
			return nil, err
		}
	}
	entries, err := w.directory.amendmentEntries()
	if err != nil {
		return nil, err
	}
	latest, references := amendmentReferences(entries)
	if status != "stopped" || len(entries) != 0 {
		if err = w.finishQueuedQuestion(false); err != nil {
			return nil, err
		}
	}
	details, err := w.questionMetrics()
	if err != nil {
		return nil, err
	}
	maps.Copy(details, references)
	if w.redAdvisorRouting != nil {
		details["red_advisor_routing"] = w.redAdvisorRouting
	}
	if status == "unknown" && w.redAdvisorFailure.code != "" && w.ctx.Err() == nil {
		w.redAdvisorFailure.journalDetails(details)
		details["protocol_source"] = "red_advisor"
	}
	if status == "ok" && w.publication == nil {
		return nil, errors.New("no publication")
	}
	if latest.id != "" {
		details["amendment_status"] = map[string]string{"ok": "applied", "stopped": "not_applied", "unknown": "unknown"}[status]
		forwarded := false
		for _, a := range w.analyzed {
			if a.entry.id == latest.id {
				forwarded = a.forwarded
			}
		}
		details["forwarded"] = forwarded
	}
	return details, nil
}

func realpathAllowMissing(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("expected absolute path")
	}
	var resolved []string
	pending := strings.Split(path, "/")
	links := 0
	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(resolved) > 0 {
				resolved = resolved[:len(resolved)-1]
			}
			continue
		}
		resolved = append(resolved, part)
		target, err := os.Readlink("/" + strings.Join(resolved, "/"))
		if errors.Is(err, syscall.EINVAL) || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		links++
		if links > 255 {
			return "", errors.New("too many symlinks in path")
		}
		resolved = resolved[:len(resolved)-1]
		if filepath.IsAbs(target) {
			resolved = nil
		}
		pending = append(strings.Split(target, "/"), pending...)
	}
	return "/" + strings.Join(resolved, "/"), nil
}

func (w *workflow) agentDirectory() (string, error) {
	agent := os.Getenv("PI_CODING_AGENT_DIR")
	if agent == "" {
		agent = "~/.pi/agent"
	}
	if strings.HasPrefix(agent, "~") {
		account, suffix, _ := strings.Cut(agent[1:], "/")
		if account == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			agent = home + "/" + suffix
		} else if owner, err := user.Lookup(account); err == nil {
			agent = owner.HomeDir + "/" + suffix
		} else {
			var unknown user.UnknownUserError
			if !errors.As(err, &unknown) {
				return "", err
			}
		}
	}
	if !filepath.IsAbs(agent) {
		agent = w.piDir + "/" + agent
	}
	return realpathAllowMissing(agent)
}

func (w *workflow) check(candidate, scratch string, entry check) (processResult, error) {
	if err := os.Mkdir(scratch, 0700); err != nil {
		return processResult{}, err
	}
	if entry.structural() {
		return checkStructure(w.ctx, candidate)
	}
	agent, err := w.agentDirectory()
	if err != nil {
		return processResult{}, err
	}
	profile, err := checkProfile(w.repo, agent, w.piDir, candidate, scratch)
	if err != nil {
		return processResult{}, err
	}
	return runCheck(w.ctx, candidate, scratch, profile, entry.argv, w.config.timeout, w.config.outputLimit)
}

func (w *workflow) checkTree(candidate, scratch string, files sourceFiles, entry check) (processResult, error) {
	var result processResult
	var err error
	if entry.documentation() {
		if err = os.Mkdir(scratch, 0700); err != nil {
			return result, err
		}
		result, err = w.checkDocumentation(files)
	} else {
		result, err = w.check(candidate, scratch, entry)
	}
	if err == nil {
		err = verifyTree(candidate, files, w.config.inputLimit)
	}
	if err == nil && result.code == 0 && nodeTestArgs(entry.argv) && !nodeTestsPassed(result.stdout) {
		err = errors.New("Node did not confirm any passing tests")
	}
	if err == nil && result.code < 0 {
		err = fmt.Errorf("check terminated by signal %d", -result.code)
	}
	return result, err
}

func (w *workflow) checks(attempt string, files sourceFiles, ref object) ([]object, []object, string, error) {
	var evidence, screenshots []object
	candidate := filepath.Join(attempt, "tree")
	for i, check := range w.config.checks {
		stage := fmt.Sprintf("check:%d", i+1)
		steps, err := w.begin([]step{{stage: stage, ref: ref}}, true, false)
		if err != nil {
			return nil, nil, "", err
		}
		s := steps[0]
		scratch := filepath.Join(attempt, fmt.Sprintf("artifacts-%d", i+1))
		details := object{}
		if check.structural() {
			details["check_kind"] = "structure"
		} else if check.documentation() {
			details["check_kind"] = "docs"
		}
		result, err := w.checkTree(candidate, scratch, files, check)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				if finishErr := w.finish(s, "unknown", merge(details, object{"summary": err.Error(), "reason_code": "check_failure"})); finishErr != nil {
					return nil, nil, "", finishErr
				}
			}
			return nil, nil, "", err
		}
		report := object{"argv": check.argv, "exit_code": result.code, "stdout": textWithReplacement(result.stdout), "stderr": textWithReplacement(result.stderr)}
		if (check.structural() || check.documentation()) && result.code != 0 && result.failedPath != "" {
			report["failed_path"] = result.failedPath
		}
		evidence = append(evidence, report)
		status := "unknown"
		if result.code == 0 {
			status = "ok"
		} else if check.red[result.code] {
			status = "red"
		}
		details["exit_code"] = result.code
		if status != "ok" {
			details["reason_code"] = map[string]string{"red": "check_red", "unknown": "check_exit"}[status]
		}
		if err = w.finish(s, status, details); err != nil {
			return nil, nil, "", err
		}
		if status != "ok" {
			return evidence, screenshots, status, nil
		}
		relative := filepath.Join(str(ref["artifact_dir"]), filepath.Base(scratch))
		screenshots, err = w.collectScreenshots(scratch, relative, screenshots)
		if err != nil {
			return nil, nil, "", err
		}
	}
	return evidence, screenshots, "ok", nil
}

func (w *workflow) oldCodeChecks(attempt string, original, files sourceFiles) ([]object, error) {
	if w.config.docs && len(w.config.writePaths["tests"]) == 0 {
		return nil, nil
	}
	var reports []object
	var comparison sourceFiles
	tree := filepath.Join(attempt, "old-code")
	for i, entry := range w.config.checks {
		if !entry.oldCode || entry.structural() {
			continue
		}
		if comparison == nil {
			comparison = maps.Clone(original)
			for _, path := range w.config.writePaths["tests"] {
				if file, ok := files[path]; ok {
					comparison[path] = file
				}
			}
			if err := materialize(tree, comparison); err != nil {
				return nil, err
			}
			if err := verifyTree(tree, comparison, w.config.inputLimit); err != nil {
				return nil, err
			}
		}
		id := fmt.Sprintf("check:%d", i+1)
		scratch := filepath.Join(attempt, fmt.Sprintf("old-code-artifacts-%d", i+1))
		result, err := w.checkTree(tree, scratch, comparison, entry)
		if err != nil {
			return nil, fmt.Errorf("old code %s: %w", id, err)
		}
		if result.code != 0 && !entry.red[result.code] {
			return nil, fmt.Errorf("old code %s: unexpected exit %d", id, result.code)
		}
		reports = append(reports, object{"id": id, "exit_code": result.code})
	}
	return reports, nil
}

func (w *workflow) approvedPlan(pack object, docs *docsPipeline) (object, error) {
	retry := object{}
	var reason string
	for i := 0; ; i++ {
		var ref object
		if i > 0 {
			ref = object{"plan_rework": true}
		}
		result, err := w.role("plan", merge(pack, retry), true, ref, nil)
		if err != nil {
			return nil, err
		}
		plan := result.parsed.(object)
		if docs != nil {
			// Ревьюер должен видеть именно то распределение страниц, с которым запустим авторов
			if err := docs.schedule(plan); err != nil {
				return nil, w.stopFor("docs_plan", err.Error())
			}
		}
		if w.config.tiered() && pack["tier"] == "S" {
			return plan, nil
		}
		outcome, err := w.role("plan_review", merge(pack, object{"plan": plan, "plan_attempt": i + 1}), true, nil, nil)
		if err != nil {
			return nil, err
		}
		if outcome.status == "approve" {
			return plan, nil
		}
		reason = str(outcome.parsed)
		if i == w.config.planRetries {
			if err := w.amendmentBoundary(w.checkPendingAmendment); err != nil {
				return nil, err
			}
			break
		}
		retry = object{"previous_plan": plan, "review_reject": reason}
	}
	return nil, w.stopFor("plan_retry_limit", w.reviewRejection("plan_review: reject; plan retry limit reached", reason))
}

func (w *workflow) applyChanges(files sourceFiles, role string, result roleResult) bool {
	changed := false
	for path, data := range result.parsed.(changes) {
		file, ok := files[path]
		changed = changed || !ok || !bytes.Equal(file.data, data)
		if !ok {
			file.mode = 0644
		}
		file.data = data
		files[path] = file
	}
	if w.authorModels == nil {
		w.authorModels = map[string][]object{}
	}
	author := object{"role": role, "provider": result.route.provider, "model": result.route.model}
	for _, previous := range w.authorModels[role] {
		if maps.Equal(previous, author) {
			return changed
		}
	}
	w.authorModels[role] = append(w.authorModels[role], author)
	return changed
}

func (w *workflow) repairAuthor(paths []string) (string, error) {
	author := ""
	for _, path := range paths {
		code := slices.Contains(w.config.writePaths["code"], path)
		tests := slices.Contains(w.config.writePaths["tests"], path)
		if code == tests {
			return "", stopped("%s", w.reviewRejection("repair path has no unique writer", path))
		}
		owner := "code"
		if tests {
			owner = "tests"
		}
		if author != "" && author != owner {
			return "", stopped("repair paths span code and tests writers")
		}
		author = owner
	}
	return author, nil
}

func (w *workflow) checkRepairBudget(status string) error {
	if err := w.amendmentBoundary(w.checkPendingAmendment); err != nil {
		return err
	}
	if w.repairsLeft == 0 {
		return w.stopFor("repair_limit", fmt.Sprintf("%s: repair limit reached; see journal and attempt artifacts", status))
	}
	return nil
}

func (w *workflow) repair(author string, writePaths []string, original, files sourceFiles, pack object, problem object, candidateAttempt int, checkID string) error {
	if err := w.checkRepairBudget(str(problem["status"])); err != nil {
		return err
	}
	candidate := implementation(original, files)
	if author == "" {
		var adviceErr error
		author, writePaths, adviceErr = w.adviseRedRepair(pack, candidate, problem, checkID)
		if err := w.ctx.Err(); err != nil {
			return err
		}
		var stop *stoppedError
		if errors.As(adviceErr, &stop) {
			return adviceErr
		}
		var failure piFailure
		if errors.As(adviceErr, &failure) && (failure.code == piEventProtocol || failure.code == piProcess || failure.code == routesUnavailable) {
			w.redAdvisorFailure = failure
			return fmt.Errorf("red_advisor: %w", adviceErr)
		}
		if author == "" {
			if err := w.amendmentBoundary(w.checkPendingAmendment); err != nil {
				return err
			}
			return w.stopFor("repair_unresolved", "could not identify one permitted repair owner for the failed check")
		}
	}
	outcome, err := w.role(author, merge(pack, object{"implementation": candidate, "repair": problem}), true,
		object{"candidate_attempt": candidateAttempt, "repair": true}, writePaths)
	if err != nil {
		if c := w.checkpoint; c != nil && w.reasonCode == "question_wait_disabled" && w.question != nil {
			c.pendingRepair = object{"stage": author, "status": problem["status"], "write_paths": writePaths,
				"candidate_sha256": deferredHash(jsonBytes(candidate))}
			if problem["status"] == "red" {
				c.pendingRepair["check_id"] = checkID
				c.pendingRepair["exit_code"] = problem["check"].(object)["exit_code"]
			}
		}
		return err
	}
	w.recordRepairs([]roleJob{{role: author, paths: writePaths}}, []roleResult{outcome})
	if !w.applyChanges(files, author, outcome) {
		return w.unchangedRepair()
	}
	return nil
}

func (w *workflow) unchangedRepair() error {
	return w.amendmentBoundary(func() error {
		return w.stopBeforePublish("repair_unchanged", "repair returned the rejected candidate unchanged")
	})
}

func (w *workflow) replay(attempt string, original, files sourceFiles) ([]byte, error) {
	if err := materialize(filepath.Join(attempt, "baseline"), original); err != nil {
		return nil, err
	}
	var patch []byte
	var err error
	replayFiles := original
	plain := w.autoTree != nil && w.autoTree.folder != nil && w.autoTree.folder.gitDir == ""
	if plain {
		patch, replayFiles, err = w.plainPatch(attempt, original, files)
	} else {
		_, patch, err = w.git(attempt, []int{0, 1}, "diff", "--no-index", "--no-prefix", "--no-color", "--no-ext-diff", "--no-textconv",
			"--no-renames", "--binary", "--full-index", "--", "baseline", "tree")
	}
	if err != nil {
		return nil, err
	}
	if err = writeDurable(filepath.Join(attempt, "candidate.patch"), patch); err != nil {
		return nil, err
	}
	replay := filepath.Join(attempt, "replay")
	if err = materialize(replay, replayFiles); err != nil {
		return nil, err
	}
	if !plain && len(patch) > 0 {
		result, err := runProcess(w.ctx, []string{w.executable, replayHelper}, replay, w.config.timeout, w.config.outputLimit, patch, gitEnv(replay), false)
		if err != nil {
			return nil, err
		}
		if result.code != 0 {
			return nil, fmt.Errorf("git apply failed (exit %d)", result.code)
		}
	}
	if err = verifyTree(replay, files, w.config.inputLimit); err != nil {
		return nil, err
	}
	if err = verifyTree(filepath.Join(attempt, "tree"), files, w.config.inputLimit); err != nil {
		return nil, err
	}
	if !utf8.Valid(patch) {
		return nil, errors.New("candidate patch is not UTF-8")
	}
	return patch, nil
}

func (w *workflow) attemptEvidence(attempt string, original, files sourceFiles, pack object, checks, screenshots []object, ref object) ([]byte, object, object, error) {
	steps, err := w.begin([]step{{stage: "replay", ref: ref}}, true, false)
	if err != nil {
		return nil, nil, nil, err
	}
	s := steps[0]
	patch, err := w.replay(attempt, original, files)
	var oldCode []object
	if err == nil {
		oldCode, err = w.oldCodeChecks(attempt, original, files)
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			if finishErr := w.finish(s, "unknown", object{"summary": err.Error()}); finishErr != nil {
				return nil, nil, nil, finishErr
			}
		}
		return nil, nil, nil, err
	}
	evidence := merge(pack, object{"patch": string(patch), "checks": checks,
		"authors": slices.Concat(w.authorModels["code"], w.authorModels["tests"])})
	delete(evidence, "implementation")
	if len(oldCode) != 0 {
		evidence["old_code_checks"] = oldCode
	}
	if len(screenshots) > 0 {
		evidence["screenshots"] = screenshots
	}
	if err = w.finish(s, "ok", nil); err != nil {
		return nil, nil, nil, err
	}
	return patch, evidence, ref, nil
}

func (w *workflow) checkRunPath() error {
	if !linuxPatchOnly {
		return nil
	}
	if err := requirePrivate(w.directory.dir); err != nil {
		return errOutChanged
	}
	return verifyStorageDirectory(w.out, w.directory.dir)
}

func (w *workflow) publish(attempt string, files sourceFiles, patch []byte, evidence, refData object) error {
	if err := w.autoTree.verifySource(); err != nil {
		if errors.Is(err, errSourceChanged) {
			return w.stopBeforePublish("source_changed", errSourceChanged.Error())
		}
		return err
	}
	for _, dir := range []string{"tree", "replay"} {
		if err := verifyTree(filepath.Join(attempt, dir), files, w.config.inputLimit); err != nil {
			return err
		}
	}
	screenshots, _ := evidence["screenshots"].([]object)
	return w.directory.gate(func() error {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if err := w.checkAmendment(); err != nil {
			return err
		}
		entries, err := w.directory.amendmentEntries()
		if err != nil {
			return err
		}
		for i := range entries {
			applied := w.analyzed[i]
			if applied.effect != "report" && !applied.forwarded {
				return errors.New("amendment was not forwarded to the reviewed revision")
			}
		}
		phase, revision, err := w.directory.currentPhase()
		if err != nil {
			return err
		}
		if phase != "open" || revision != w.revision {
			return errors.New("amendment or input version changed before publication")
		}
		if err := w.verifyScreenshots(screenshots); err != nil {
			return err
		}
		if err = w.directory.setPhase("closed"); err != nil {
			return err
		}
		const pending = ".result.patch.pending"
		const result = "result.patch"
		_, references := amendmentReferences(entries)
		ref := w.ref(merge(refData, references, object{"path": result}))
		if err = w.directory.journal("publish", "started", ref); err != nil {
			return err
		}
		if err = w.directory.writeArtifact(pending, patch); err != nil {
			return err
		}
		details := merge(ref, object{"status": "ok"})
		if len(screenshots) != 0 {
			details["screenshots"] = screenshots
		}
		row := journalRow("publish", "finished", details)
		err = w.directory.durableRow(row, func() error {
			if err := w.checkRunPath(); err != nil {
				return errors.Join(err, w.directory.unlink(pending), w.directory.sync())
			}
			if err := w.directory.link(pending, result); err != nil {
				return err
			}
			err := w.directory.unlink(pending)
			if err == nil {
				err = w.directory.sync()
			}
			if err == nil {
				err = w.checkRunPath()
			}
			if err != nil {
				return errors.Join(err, w.directory.unlink(result), w.directory.sync())
			}
			return nil
		})
		if err != nil {
			return err
		}
		w.publication = ref
		if !w.patchOnly {
			return w.apply(files)
		}
		return nil
	})
}

// Блокировку публикации еще держим, новые уточнения уже не принимаем
func (w *workflow) apply(files sourceFiles) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if len(w.activeAuthors) != 0 {
		return errors.New("unfinished authors")
	}
	ref := w.ref(object{
		"candidate_attempt":  w.publication["candidate_attempt"],
		"publish_attempt_id": w.publication["attempt_id"],
	})
	if err := w.directory.journal("apply", "started", ref); err != nil {
		return err
	}
	// Даже если сейчас придет сигнал отмены, нужно завершить транзакцию или откатить изменения
	w.ctx = context.WithoutCancel(w.ctx)
	err := w.applyProject(files, func() error {
		details, err := w.runDetails("ok")
		if err != nil {
			return err
		}
		// Если запись apply или run в журнал не удалась, нужно сохранить возможность отката
		finished := journalRow("apply", "finished", merge(ref, object{"status": "ok"}))
		return w.directory.durableRows(nil, finished, w.runFinished("ok", "", details))
	})
	if err == nil {
		w.applied = true
		return nil
	}
	status := "stopped"
	if errors.Is(err, errApplyPartial) {
		status, w.reasonCode = "unknown", "apply_partial"
		err = fmt.Errorf("%w. Check the project files before retrying.", errApplyPartial)
	} else {
		err = w.stopFor("apply_conflict", "could not apply changes to the project. The patch was saved.")
	}
	if finishErr := w.directory.journal("apply", "finished", merge(ref, object{"status": status, "reason_code": w.reasonCode})); finishErr != nil {
		return errors.Join(err, errors.New("could not record the apply outcome"))
	}
	return err
}

func implementation(original, files sourceFiles) object {
	delta := []object{}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		f := files[p]
		if base, ok := original[p]; !ok || !bytes.Equal(base.data, f.data) {
			delta = append(delta, object{"path": p, "text": string(f.data)})
		}
	}
	return object{"files": delta}
}

func (w *workflow) stopBeforePublish(code, message string) error {
	return w.directory.gate(func() error {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if err := w.checkAmendment(); err != nil {
			return err
		}
		if err := w.directory.setPhase("closed"); err != nil {
			return err
		}
		return w.stopFor(code, message)
	})
}

// Полный вывод остается в checks.json. В запросах сохраняем начало и конец диагностики.
func checkExcerpt(text string) string {
	const limit = 4096
	const omitted = "\n... [truncated] ...\n"
	if len(text) <= limit {
		return text
	}
	n := (limit - len(omitted)) / 2
	return strings.ToValidUTF8(text[:n], "") + omitted + strings.ToValidUTF8(text[len(text)-n:], "")
}

func (w *workflow) runRevision(original sourceFiles, baseline, planInput object) error {
	if err := w.amendmentBoundary(w.checkPendingAmendment); err != nil {
		return err
	}
	if w.previousPlan != nil {
		planInput = merge(planInput, object{"previous_plan": w.previousPlan, "implementation": implementation(original, w.current), "tests_only": w.testsOnly})
	}
	if w.config.tiered() {
		if w.revision > 1 {
			planInput = merge(planInput, object{"tier": w.amendmentInput["tier"]})
		}
		if err := w.preflightClaude(str(planInput["tier"])); err != nil {
			return err
		}
	}
	var docs *docsPipeline
	if w.config.docs {
		docs = newDocsPipeline(w.config)
		planInput = merge(planInput, object{"documentation": docs.scope()})
	}
	plan, err := w.approvedPlan(planInput, docs)
	if err != nil {
		return err
	}
	w.previousPlan = plan
	if err = w.storeProgress(); err != nil {
		return err
	}
	pack := merge(planInput, object{"baseline": baseline, "plan": plan})
	testsOnly := w.testsOnly
	if docs != nil {
		err = w.writeDocumentation(pack, docs)
	} else {
		err = w.authors(pack, testsOnly)
	}
	if err != nil {
		return err
	}
	w.endRoleReplay()
	priorRejection, candidateAttempt, err := w.restoreRepairs(original, pack)
	if err != nil {
		return err
	}
	files := w.current
	w.testsOnly = true
	if err = w.checkRunPath(); err != nil {
		return err
	}
	rev := fmt.Sprintf("revision-%d", w.revision)
	if err = os.Mkdir(filepath.Join(w.out, rev), 0777); err != nil {
		return err
	}
	for i := candidateAttempt; ; i++ {
		if err = w.storeProgress(); err != nil {
			return err
		}
		if maps.EqualFunc(original, files, func(a, b sourceFile) bool { return bytes.Equal(a.data, b.data) }) {
			return w.amendmentBoundary(func() error {
				return w.stopBeforePublish("empty_patch", "authors returned no changes to the original files")
			})
		}
		artifact := filepath.Join(rev, fmt.Sprintf("candidate-%d", i))
		attempt := filepath.Join(w.out, artifact)
		if err = os.Mkdir(attempt, 0777); err != nil {
			return err
		}
		candidate := filepath.Join(attempt, "tree")
		if err = materialize(candidate, files); err != nil {
			return err
		}
		if err = verifyTree(candidate, files, w.config.inputLimit); err != nil {
			return err
		}
		ref := object{"candidate_attempt": i, "artifact_dir": artifact}
		if w.config.tiered() {
			ref["tier"] = pack["tier"]
		}
		checks, screenshots, status, err := w.checks(attempt, files, ref)
		if err != nil {
			return err
		}
		if err = writeDurable(filepath.Join(attempt, "checks.json"), jsonLine(checks)); err != nil {
			return err
		}
		for i, report := range checks {
			if nodeTestArgs(w.config.checks[i].argv) {
				delete(report, "stdout")
				delete(report, "stderr")
			} else {
				report["stdout"] = checkExcerpt(str(report["stdout"]))
				report["stderr"] = checkExcerpt(str(report["stderr"]))
			}
		}
		if status == "unknown" {
			return fmt.Errorf("check:%d: exit %d is not configured as RED", len(checks), checks[len(checks)-1]["exit_code"])
		}
		if status == "red" || w.checkpoint != nil && w.checkpoint.pendingRepair != nil {
			author, paths, err := w.redRepairOwner(status, checks, testsOnly)
			if err != nil {
				return err
			}
			problem := object{"status": "red", "check": checks[len(checks)-1]}
			if err = w.repair(author, paths, original, files, pack, problem, i, fmt.Sprintf("check:%d", len(checks))); err != nil {
				return err
			}
			continue
		}
		patch, evidence, proof, err := w.attemptEvidence(attempt, original, files, pack, checks, screenshots, ref)
		if err != nil {
			return err
		}
		deferredFix, err := w.reviewCandidate(evidence, proof, priorRejection, testsOnly)
		if err != nil {
			return err
		}
		if deferredFix != nil {
			priorRejection = deferredFix
			if w.checkpoint != nil {
				w.checkpoint.priorRejection = priorRejection
			}
			if err = w.repairReview(original, files, pack, priorRejection, i); err != nil {
				return err
			}
			continue
		}
		return w.amendmentBoundary(func() error { return w.publish(attempt, files, patch, evidence, proof) })
	}
}

func (w *workflow) run(unborn bool, discovery *discoveryStart) error {
	if err := w.checkRunPath(); err != nil {
		return err
	}
	w.piUsage = &piUsage{}
	if w.config.routed() {
		if w.routeState == nil {
			w.routeState = &routeState{}
		}
		w.routeState.directory = w.directory.runDirectory
	}
	if w.deferred != nil && w.checkpoint == nil && w.bundle == nil {
		w.checkpoint = &roleCheckpoint{initial: len(w.decisions), entries: object{}}
	}
	var err error
	settings := filepath.Join(w.piDir, ".pi")
	if err = os.MkdirAll(settings, 0777); err != nil {
		return err
	}
	if err = writeDurable(filepath.Join(settings, "settings.json"), []byte("{\"retry\":{\"enabled\":false,\"provider\":{\"maxRetries\":0}},\"compaction\":{\"enabled\":false},\"images\":{\"autoResize\":false}}\n")); err != nil {
		return err
	}
	var findings object
	if w.autoTree != nil {
		head, err := w.sourceHead(false)
		if err != nil {
			return err
		}
		if head != w.autoTree.head {
			return errors.New("HEAD changed after preflight")
		}
		if w.deferred != nil && w.deferred.retryFrom != "" {
			if err := w.retryDeferred(true); err != nil {
				return err
			}
			if err := w.directory.gate(func() error {
				decisions := w.decisions
				if c := w.checkpoint; c != nil && c.decisions != nil {
					decisions = c.decisions
					if len(c.cooldown) > 0 {
						if err := w.directory.replace(routeCooldownName, c.cooldown); err != nil {
							return err
						}
					}
				}
				return w.directory.replace(askDecisionsName, object{"decisions": decisions})
			}); err != nil {
				return deferredError("Не удалось сохранить решения в папке нового запуска")
			}
		}
		if len(discovery.inv.imageProof) != 0 {
			if err := w.prepareImageReader(); err != nil {
				return w.stopFor("images_unsupported", err.Error())
			}
		}
		findings, err = w.discover(discovery)
		if err != nil {
			return err
		}
	}
	head, original, err := w.snapshot(unborn)
	if err != nil {
		return err
	}
	baseline, err := sourcePackage(head, original)
	if err != nil {
		return err
	}
	if err = w.directory.gate(func() error { return w.storeActiveContext(merge(baseline, findings)) }); err != nil {
		return err
	}
	scope := object{"baseline": baseline, "write_paths": w.config.raw["write_paths"], "checks": w.config.raw["checks"]}
	if findings == nil {
		explore, err := w.role("explore", scope, false, nil, nil)
		if err != nil {
			return err
		}
		findings = explore.parsed.(object)
	}
	w.current = maps.Clone(original)
	planInput := merge(scope, findings)
	checkIDs := make([]string, len(w.config.checks))
	for i := range checkIDs {
		checkIDs[i] = fmt.Sprintf("check:%d", i+1)
	}
	w.amendmentInput = merge(planInput, object{"input_paths": w.config.inputPaths, "write_paths": scope["write_paths"],
		"checks": scope["checks"], "checkIds": checkIDs})
	for {
		if err = w.runRevision(original, baseline, planInput); !errors.Is(err, errRevisionSuperseded) {
			return err
		}
	}
}

func (w *workflow) hasPrivateRoleInput() bool {
	return w.bundle != nil || len(w.decisions) > 0 || w.hasOpenQuestionOrAmendment()
}

func (w *workflow) hasOpenQuestionOrAmendment() bool {
	if w.question != nil || w.analyzing != nil {
		return true
	}
	for _, a := range w.analyzed {
		if a.effect != "report" {
			return true
		}
	}
	return false
}

func (w *workflow) reviewRejection(message, reason string) string {
	if w.hasPrivateRoleInput() {
		return message
	}
	return message + ": " + pythonRepr(reason)
}

func amendmentValues(value any) []any {
	if entries, ok := value.([]any); ok {
		return entries
	}
	return []any{value}
}

func (w *workflow) amendmentOutsideScope(response object) bool {
	if response["effect"] == "scope" || (response["effect"] == "tests" && len(w.config.writePaths["tests"]) == 0) {
		return true
	}
	requested := amendmentValues(response["paths"])
	allowed := pathSet(slices.Concat(w.config.inputPaths, w.config.writePaths["code"], w.config.writePaths["tests"]))
	read := response["status"] == "read"
	var seen stringSet
	if read {
		if w.autoTree == nil || w.analyzing.record["read_only_context"] != nil || len(requested) > min(4, w.config.fileLimit) {
			return true
		}
		seen = pathSet(w.config.inputPaths)
		if _, hasEffect := response["effect"]; !hasEffect {
			allowed = w.available
		}
	}
	for _, value := range requested {
		if !hasText(value) {
			continue
		}
		path := str(value)
		if !allowed[path] || (read && !w.available[path]) {
			return true
		}
		if read {
			seen[path] = true
		}
	}
	if read && len(seen) > w.config.fileLimit {
		return true
	}
	checkIDs, _ := w.amendmentInput["checkIds"].([]string)
	for _, value := range amendmentValues(response["checkIds"]) {
		if hasText(value) && !slices.Contains(checkIDs, str(value)) {
			return true
		}
	}
	return false
}

func (w *workflow) validateAmendmentResponse(answer any) (string, any, error) {
	response, ok := answer.(object)
	invalid := errors.New("invalid amendment analysis")
	if !ok {
		return "", nil, invalid
	}
	if w.amendmentOutsideScope(response) {
		return "ok", object{"effect": "scope"}, nil
	}
	switch response["status"] {
	case "question":
		q, err := parseQuestion(response)
		return "question", q, err
	case "read":
		// При разборе уточнения в запросе read допустимы только status и paths
		return parseDiscovery(response)
	case "ok":
		keys := "status effect paths checkIds"
		if w.config.tiered() && (response["effect"] == "contract" || response["effect"] == "tests") {
			keys += " tier"
			if !validTier(str(response["tier"])) {
				return "", nil, errors.New("tier must be S, M or L for a contract or tests amendment")
			}
		}
		if w.analyzing != nil && w.analyzing.bundle != nil && len(w.analyzing.bundle.Images) > 0 {
			keys += " image_findings"
			if strings.TrimSpace(str(response["image_findings"])) == "" {
				return "", nil, invalid
			}
		}
		if _, err := fields(response, keys, "amend_analysis"); err != nil {
			return "", nil, err
		}
	default:
		return "", nil, invalid
	}
	effect := str(response["effect"])
	paths, pathsOK := stringList(response["paths"])
	ids, idsOK := stringList(response["checkIds"])
	if !slices.Contains([]string{"report", "tests", "contract", "unknown"}, effect) ||
		!pathsOK || !idsOK || len(pathSet(paths)) != len(paths) || len(pathSet(ids)) != len(ids) {
		return "", nil, invalid
	}
	tests := w.config.writePaths["tests"]
	if effect == "tests" && ((len(paths) == 0 && len(ids) == 0) || slices.ContainsFunc(paths, func(path string) bool { return !slices.Contains(tests, path) })) {
		effect = "unknown"
	}
	analysis := object{"effect": effect, "paths": paths, "checkIds": ids}
	if tier, ok := response["tier"]; ok {
		analysis["tier"] = tier
	}
	if notes, ok := response["image_findings"]; ok {
		analysis["image_findings"] = notes
	}
	return "ok", analysis, nil
}

func (w *workflow) analyzeAmendment(a *analyzedAmendment, pack object) (object, object, error) {
	var answer, ref object
	for {
		s, outcome, err := w.roleAttempt("amend_analysis", pack, false, ref, nil, answer)
		if err != nil {
			if _, malformed := formatFailure(err); malformed && w.ctx.Err() == nil {
				err = w.stopFor("amendment_format", "clarification analysis returned an invalid response")
			}
			return nil, nil, err
		}
		if outcome.status == "question" {
			if answer != nil {
				err := w.finish(s, "unknown", merge(outcome.measurements(s), object{"reason_code": "amendment_unknown"}))
				return object{"effect": "unknown"}, nil, err
			}
			answer, ref, err = w.answerRoleQuestion(s, outcome, ref)
			if err != nil {
				return nil, nil, err
			}
			continue
		}
		analysis := outcome.parsed.(object)
		if analysis["action"] != "read" {
			return analysis, answer, nil
		}
		paths := analysis["paths"].([]string)
		remaining := min(w.config.inputLimit, w.config.automatic.searchBytes)
		extra, err := w.autoTree.readContext(paths, w.available, pathSet(w.config.inputPaths), &remaining)
		if err != nil {
			return nil, nil, w.stopFor("amendment_scope", "additional context refused")
		}
		a.record = merge(a.record, object{"read_only_context": extra})
	}
}

func (w *workflow) resolveAmendment(entry amendmentEntry) error {
	w.endRoleReplay()
	w.checkpoint = nil
	record, bundle, err := w.directory.amendmentPayload(entry)
	if err != nil {
		return err
	}
	a := analyzedAmendment{entry: entry, record: record, bundle: bundle}
	w.analyzing = &a
	pack := merge(w.amendmentInput, object{"previous_plan": w.previousPlan, "implementation": implementation(w.config.frozen.files, w.current)})
	defer func() { w.analyzing = nil }()
	analysis, answer, err := w.analyzeAmendment(&a, pack)
	if err != nil {
		return err
	}
	a.effect = str(analysis["effect"])
	a.record = merge(a.record, object{"analysis": analysis})
	compatible := a.effect == "report" || a.effect == "tests" || a.effect == "contract"
	revise := compatible && a.effect != "report"
	if revise {
		if err := w.cancelAuthors(); err != nil {
			return err
		}
	}
	err = w.directory.gate(func() error {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if a.effect == "report" {
			name := "report-amendment-" + entry.id + ".json"
			if err := w.directory.replace(name, a.record); err != nil {
				return err
			}
		}
		if err := w.amendmentEvent(entry, "analyzed", object{"effect": a.effect, "compatible": compatible}); err != nil {
			return err
		}
		if !revise {
			return nil
		}
		row := journalRow("revision", "finished", object{"revision": w.revision,
			"attempt_id": fmt.Sprintf("revision:%d", w.revision), "status": "superseded", "amendment_id": entry.id})
		if err := w.directory.durableRow(row, func() error {
			return w.directory.replace(amendState, object{"phase": "open", "revision": w.revision + 1})
		}); err != nil {
			return err
		}
		w.revision++
		return nil
	})
	if err != nil {
		return err
	}
	if compatible && answer != nil {
		a.record["decision"] = answer
	}
	w.analyzed = append(w.analyzed, a)
	switch a.effect {
	case "report":
		return nil
	case "tests", "contract":
		// Новые требования требуют проверки плана. Уже выбранный L не понижаем.
		if w.config.tiered() && w.amendmentInput["tier"] != "L" {
			w.amendmentInput["tier"] = "M"
			if analysis["tier"] == "L" {
				w.amendmentInput["tier"] = "L"
			}
		}
		if a.effect == "contract" {
			w.testsOnly = false
		}
		return errRevisionSuperseded
	case "scope":
		return w.stopFor("amendment_scope", "clarification exceeds the prepared scope; prepare and confirm a new run")
	default:
		return w.stopFor("amendment_unknown", "clarification impact is unclear; resolve it before starting a new run")
	}
}

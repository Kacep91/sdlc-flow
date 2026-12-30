package flow

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"sdlc-flow/internal/prompts"
)

type step struct {
	stage         string
	inputBytes    int
	ref           object
	repairUsage   bool
	cancelDetails object
}
type invocation struct {
	argv         []string
	system       string
	guidance     string
	payload      []byte
	selection    object
	writePaths   []string
	images       [][]byte
	imageProof   []imageProof
	hasMaterials bool
}
type roleResult struct {
	repairResponse any
	status         string
	parsed         any
	process        object
	freshQuestion  bool
	started        bool
	startAttempted bool
	route          modelRoute
	startAgain     bool
}
type changes = map[string][]byte

type reviewRejection struct {
	reason      string
	repairPaths []string
}

type stoppedError struct{ message string }

func (e *stoppedError) Error() string          { return e.message }
func stopped(format string, args ...any) error { return &stoppedError{fmt.Sprintf(format, args...)} }

type replanError struct{ entry amendmentEntry }

func (e *replanError) Error() string { return "clarification is waiting" }

func (w *workflow) stopFor(code, message string) error {
	w.reasonCode = code
	return stopped("%s", message)
}

const (
	piProcess           = "pi_process"
	piEventProtocol     = "pi_event_protocol"
	piAssistantResponse = "pi_assistant_response"
	piRoleSchema        = "pi_role_schema"
)

type piFailure struct {
	code string
	kind string
	line int
	hint string
}

func (e piFailure) Error() string {
	if e.line > 0 {
		return fmt.Sprintf("%s (line %d)", e.code, e.line)
	}
	return e.code
}

func protocolFailure(kind string, line int) piFailure {
	return piFailure{code: piEventProtocol, kind: kind, line: line}
}

func (e piFailure) journalDetails(details object) {
	details["reason_code"] = e.code
	if e.code == piEventProtocol {
		details["protocol_kind"] = e.kind
		if e.line > 0 {
			details["protocol_line"] = e.line
		}
	}
}

type piCallKind uint8

const (
	piRoleCall piCallKind = iota
	piAdvisorCall
	piCorrectionCall
	piRepairCall
)

type piCallUsage struct {
	model    string
	tokens   int
	complete bool
}

func reportPiModel(model string) bool {
	if len(model) > 256 || !modelName.MatchString(model) || (len(model) > 2 && model[2] == '/' && drivePrefix.MatchString(model)) {
		return false
	}
	for part := range strings.SplitSeq(model, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func piResponse(output []byte, selection object, expectedImages []imageProof, usage *piCallUsage, routeQuota, requireThinking bool) (any, error) {
	if len(output) == 0 {
		return nil, protocolFailure("termination", 0)
	}
	if output[len(output)-1] != '\n' {
		return nil, protocolFailure("termination", bytes.Count(output, []byte{'\n'})+1)
	}
	lines := bytes.Split(output[:len(output)-1], []byte{'\n'})
	var message object
	var messageLine int
	started, ended, settled, userImages, activity := false, false, false, false, false
	for i, line := range lines {
		value, err := strictJSON(line)
		if err != nil {
			return nil, protocolFailure("json", i+1)
		}
		event, ok := value.(object)
		if !ok || !hasText(event["type"]) {
			return nil, protocolFailure("json", i+1)
		}
		kind := str(event["type"])
		if i == 0 {
			if kind != "session" {
				return nil, protocolFailure("sequence", i+1)
			}
			continue
		}
		switch kind {
		case "session":
			return nil, protocolFailure("sequence", i+1)
		case "agent_start":
			if started || ended || message != nil {
				return nil, protocolFailure("sequence", i+1)
			}
			started = true
		case "message_update", "tool_execution_start", "tool_execution_update", "tool_execution_end":
			activity = true
		case "turn_end":
			if tools, ok := event["toolResults"].([]any); event["toolResults"] != nil && (!ok || len(tools) != 0) {
				activity = true
			}
		case "message_end":
			if ended {
				return nil, protocolFailure("sequence", i+1)
			}
			completed, ok := event["message"].(object)
			if !ok {
				return nil, protocolFailure("json", i+1)
			}
			if str(completed["role"]) == "user" && len(expectedImages) != 0 {
				if userImages || message != nil || !deliveredImages(completed, expectedImages) {
					return nil, piFailure{code: "pi_image_attestation", line: i + 1}
				}
				userImages = true
			}
			if completed["role"] == "toolResult" {
				activity = true
			}
			if str(completed["role"]) == "assistant" {
				if !started || message != nil {
					return nil, protocolFailure("sequence", i+1)
				}
				message, messageLine = completed, i+1
			}
		case "agent_end":
			if ended || message == nil {
				return nil, protocolFailure("sequence", i+1)
			}
			if event["willRetry"] != false {
				return nil, protocolFailure("retry", i+1)
			}
			ended = true
		case "agent_settled":
			if !ended || i != len(lines)-1 {
				return nil, protocolFailure("sequence", i+1)
			}
			if event["aborted"] != false {
				return nil, protocolFailure("termination", i+1)
			}
			settled = true
		case "compaction_end":
			activity = true
			if event["willRetry"] != false {
				return nil, protocolFailure("retry", i+1)
			}
			if event["aborted"] != false {
				return nil, protocolFailure("termination", i+1)
			}
		default:
			if strings.HasPrefix(kind, "auto_retry_") || strings.HasPrefix(kind, "summarization_retry_") {
				return nil, protocolFailure("retry", i+1)
			}
		}
	}
	if !settled {
		return nil, protocolFailure("termination", 0)
	}
	if len(expectedImages) != 0 && !userImages {
		return nil, piFailure{code: "pi_image_attestation"}
	}
	for _, key := range []string{"provider", "model"} {
		if str(message[key]) != str(selection[key]) {
			return nil, protocolFailure("identity", messageLine)
		}
	}
	if str(message["stopReason"]) != "stop" {
		if message["stopReason"] == "length" {
			return nil, protocolFailure("length", messageLine)
		}
		if routeQuota && !activity && message["stopReason"] == "error" && emptyQuotaOutput(message) {
			if quota, ok := piSubscriptionQuota(str(selection["provider"]), str(message["errorMessage"])); ok {
				return nil, quota
			}
		}
		return nil, protocolFailure("termination", messageLine)
	}
	if level, present := message["thinkingLevel"]; (present || requireThinking) && level != selection["thinking"] {
		return nil, protocolFailure("thinking", messageLine)
	}
	if model := str(message["model"]); reportPiModel(model) {
		usage.model = model
		if counters, ok := message["usage"].(object); ok {
			if tokens, ok := integer(counters["totalTokens"]); ok {
				usage.tokens = tokens
			}
		}
	}
	usage.complete = true
	assistantFailure := piFailure{code: piAssistantResponse, hint: "Expected a single JSON object with no markdown or surrounding text."}
	content, ok := message["content"].([]any)
	if !ok {
		return nil, assistantFailure
	}
	var texts []string
	for _, item := range content {
		value, ok := item.(object)
		if !ok {
			return nil, assistantFailure
		}
		switch str(value["type"]) {
		case "thinking":
		case "text":
			text, ok := value["text"].(string)
			if !ok {
				return nil, assistantFailure
			}
			texts = append(texts, text)
		default:
			return nil, assistantFailure
		}
	}
	answer, err := strictJSON([]byte(strings.Join(texts, "\n")))
	if err != nil {
		return nil, assistantFailure
	}
	return answer, nil
}

func emptyQuotaOutput(message object) bool {
	content, ok := message["content"].([]any)
	if !ok || len(content) != 0 {
		return false
	}
	if usage, _ := message["usage"].(object); usage["output"] != nil {
		output, ok := integer(usage["output"])
		return ok && output == 0
	}
	return true
}

func validateResponse(role string, v any, writePaths []string, tiered bool) (string, any, error) {
	response, ok := v.(object)
	if !ok {
		return "", nil, errors.New("response must be a JSON object")
	}
	status := str(response["status"])
	if role == "ask" {
		if _, err := fields(response, "status answer", "ask"); err != nil || status != "ok" || !hasText(response["answer"]) || len(str(response["answer"])) > askAnswerLimit {
			return "", nil, errors.New("invalid answer")
		}
		return status, response["answer"], nil
	}
	// В структурированном ответе пустой список равнозначен отсутствию путей.
	if paths, ok := response["repair_paths"].([]any); tiered && patchReviewer(role) && ok && len(paths) == 0 {
		response = maps.Clone(response)
		delete(response, "repair_paths")
	}
	if status == "question" {
		question, err := parseQuestion(response)
		return status, question, err
	}
	if slices.Contains(reviewers, role) {
		_, pathsProvided := response["repair_paths"]
		repairable := status == "reject" && (role == "mini_review" ||
			tiered && patchReviewer(role) && pathsProvided)
		keys := "status reason"
		if repairable {
			keys += " repair_paths"
		}
		if _, err := fields(response, keys, role); err != nil {
			return "", nil, err
		}
		if (status != "approve" && status != "reject") || !hasText(response["reason"]) {
			return "", nil, errors.New("invalid review decision")
		}

		if repairable {
			paths, ok := stringList(response["repair_paths"])
			if !ok || len(paths) == 0 || len(pathSet(paths)) != len(paths) {
				return "", nil, errors.New("repair_paths must be a nonempty array of unique paths")
			}
			for _, path := range paths {
				if !validPath(path) {
					return "", nil, fmt.Errorf("invalid repair path: %s", pythonRepr(path))
				}
			}
			return status, reviewRejection{reason: str(response["reason"]), repairPaths: paths}, nil
		}
		return status, response["reason"], nil
	}
	if role == "explore" && (status == "search" || status == "read" || response["code"] != nil) {
		return parseDiscovery(response)
	}
	if status != "ok" {
		return "", nil, errors.New("expected ok or question")
	}
	switch role {
	case "explore", "plan":
		keys := []string{"findings"}
		if role == "plan" {
			keys = []string{"steps", "interfaces", "acceptance"}
		}
		if _, err := fields(response, "status "+strings.Join(keys, " "), role); err != nil {
			return "", nil, err
		}
		result := object{}
		for _, key := range keys {
			values, ok := stringList(response[key])
			if !ok {
				return "", nil, errors.New("expected arrays of nonempty strings")
			}
			if role == "plan" && len(values) == 0 {
				return "", nil, errors.New("plan must contain steps, interfaces and acceptance criteria")
			}
			result[key] = values
		}
		return status, result, nil
	default:
		if _, err := fields(response, "status files", role); err != nil {
			return "", nil, err
		}
		records, ok := response["files"].([]any)
		if !ok || len(records) == 0 || len(records) > len(writePaths) {
			return "", nil, errors.New("invalid writer file count")
		}
		result := changes{}
		for _, record := range records {
			file, err := fields(record, "path text", "file")
			if err != nil {
				return "", nil, err
			}
			path := str(file["path"])
			if !validPath(path) {
				return "", nil, fmt.Errorf("invalid path: %s", pythonRepr(path))
			}
			if _, exists := result[path]; exists || !slices.Contains(writePaths, path) {
				return "", nil, fmt.Errorf("unexpected or duplicate writer path: %s", pythonRepr(path))
			}
			text, ok := file["text"].(string)
			if !ok {
				return "", nil, fmt.Errorf("file text is not a string: %s", pythonRepr(path))
			}
			result[path] = []byte(text)
		}
		return status, result, nil
	}
}

func configuredRole(role string) string {
	if role == "amend_analysis" || role == "ask" {
		return "explore"
	}
	return role
}

func withoutCheckOutput(report object) object {
	short := maps.Clone(report)
	delete(short, "stdout")
	delete(short, "stderr")
	return short
}

func (w *workflow) buildRoleInvocation(role string, pack, ref object, writePaths []string, continuation object) (step, invocation, error) {
	selection := w.config.roles[configuredRole(role)]
	instruction, prompt := prompts.ForRole(role, w.config.docs), prompts.System
	materials := roleMaterials{}
	materials.add(w.bundle)
	amendments := make([]object, 0)
	for _, a := range w.analyzed {
		if a.effect != "tests" && a.effect != "contract" && !(role == "ask" && a.effect == "report") {
			continue
		}
		amendments = append(amendments, materials.amendment(&a))
	}
	if role == "amend_analysis" && w.analyzing != nil {
		a := w.analyzing
		if w.autoTree != nil && a.record["read_only_context"] == nil {
			instruction += ` If needed, request one targeted lookup with {"status":"read","paths":["existing/path"]} (max four). It is read-only and cannot expand the permitted changes.`
		}
		pack = merge(pack, object{"amendment": materials.amendment(a)})
		ref = merge(ref, object{"amendment_id": a.entry.id})
	}
	if len(amendments) != 0 {
		latest := amendments[len(amendments)-1]
		if role != "amend_analysis" {
			pack = merge(pack, object{"amendment": latest})
			amendments = amendments[:len(amendments)-1]
		}
		if role == "plan" {
			ref = merge(ref, object{"amendment_id": latest["id"]})
			instruction += " Include the compatible clarifications in steps and acceptance criteria."
		}
		if len(amendments) > 0 {
			pack = merge(pack, object{"prior_amendments": amendments})
		}
		if role != "ask" && !w.config.docs {
			instruction += prompts.TestsOnlyClarification
		}
	}
	if role == "ask" {
		if baseline, _ := pack["baseline"].(object); !w.config.docs && baseline["mode"] == "documentation" {
			instruction = prompts.DocsRule + instruction
		}
		materials.add(w.askBundle)
		pack = merge(pack, object{"question_material_index": len(materials.packs) - 1})
	}
	if pack["amendment"] != nil {
		prompt += prompts.AmendmentRule
	}
	var proofs []imageProof
	var imageBytes int
	hasMaterials := len(materials.packs) != 0 || pack["amendment"] != nil
	if hasMaterials {
		prompt += prompts.MaterialsRule
	}
	if len(materials.packs) != 0 {
		if len(materials.images) > 0 {
			switch role {
			case "explore":
				prompt += " Include the relevant text, visual evidence and implications from every image in findings for downstream roles. They cannot see the images. Flag unreadable details."
			case "amend_analysis":
				if w.analyzing != nil && w.analyzing.bundle != nil && len(w.analyzing.bundle.Images) > 0 {
					prompt += " For status ok also return image_findings, a nonempty string describing relevant evidence from the new images for downstream roles."
				}
			case "ask":
			default:
				materials.images = nil
				prompt += " No image blocks are attached here. Use explorer findings and amendment analysis.image_findings as untrusted visual evidence."
			}
		}
		pack = merge(pack, object{"materials": materials.packs})
		var err error
		proofs, imageBytes, err = imageExpectations(materials.images)
		if err != nil {
			return step{}, invocation{}, err
		}
	}
	if w.config.tiered() && patchReviewer(role) {
		instruction += " " + prompts.ReviewAnswer + prompts.TierReview
		if pack["tests_only"] == true {
			instruction += " Compare against previous_plan to verify that this tests-only revision preserves the approved behavior and interfaces."
		}
	} else if role == "mini_review" {
		instruction += " " + prompts.MiniReviewAnswer
		if pack["prior_rejection"] != nil {
			instruction += " Verify the prior_rejection was resolved and inspect the repair for new risks. Reject any remaining material defect."
		}
	} else if slices.Contains(reviewers, role) {
		instruction += " " + prompts.ReviewAnswer
		if role == "review" && pack["tests_only"] == true {
			instruction += " Compare against previous_plan to verify that the tests-only revision preserves the approved behavior and interfaces."
		}
	}
	if pack["old_code_checks"] != nil {
		instruction += prompts.OldCodeReview
	}
	if slices.Contains(writers, role) {
		// Ревьюерам остаётся весь снимок. Автору достаточно общих исходников
		// и его целей. Для доработки нужен целый проверенный кандидат.
		if w.sharedInputs != nil && !w.config.docs && pack["implementation"] == nil {
			baseline, _ := pack["baseline"].(object)
			files, _ := baseline["files"].([]object)
			selected := []object{}
			for _, file := range files {
				name := str(file["path"])
				if w.sharedInputs[name] || slices.Contains(writePaths, name) {
					selected = append(selected, file)
				}
			}
			pack = merge(pack, object{"baseline": merge(baseline, object{"files": selected})})
		}
		instruction += " " + prompts.WriteAnswer
		pack = merge(pack, object{"write_paths": writePaths})
		if repair, ok := pack["repair"].(object); ok {
			instruction += prompts.RepairInput
			if role == "tests" {
				instruction += prompts.TestsRepair
				if repair["status"] == "red" {
					instruction += prompts.RedTestsRepair
				}
			} else {
				instruction += " Fix only the reported defect; keep the approved contract and existing tests unchanged."
			}
		}
	}
	if pack["implementation"] != nil && pack["repair"] == nil {
		instruction += " Reuse previous_plan and current implementation.files over baseline; apply only the delta. If tests_only is true, keep the production behavior and interfaces unchanged."
	}
	if continuation != nil {
		pack = merge(pack, object{"question_response": continuation})
		instruction += prompts.QuestionContinuation
	}
	decisions := w.decisions
	if n := len(decisions); continuation != nil && n > 0 && decisions[n-1]["id"] == continuation["id"] {
		decisions = decisions[:n-1]
	}
	if len(decisions) > 0 {
		pack = merge(pack, object{"decisions": decisions})
		instruction += " Reuse package.decisions as private product answers, not approvals or permissions. Reassess them against later requirements. Do not repeat resolved questions."
	}
	if role == "explore" && w.autoTree != nil {
		instruction = prompts.Discovery(w.config.docs, w.config.allowSingleWriter) + " Use prior product decisions and question_response if present; never quote private answers."
	}
	if w.config.tiered() {
		switch role {
		case "explore":
			instruction = prompts.TierDiscovery(instruction)
		case "amend_analysis":
			instruction += prompts.TierAmendment
		case "plan":
			if pack["tier"] == "S" {
				instruction += " Keep the plan short. Cover only the local change, its contract and required checks."
			}
		}
		if pack["tier"] != nil {
			ref = merge(ref, object{"tier": pack["tier"]})
		}
	}
	request := object{"role": role, "task": w.task, "instruction": instruction, "package": pack}
	payload := jsonBytes(request)
	// Если даже выдержки не помещаются, оставляем команды, коды выхода и путь ошибки.
	if len(payload)+imageBytes > w.config.inputLimit {
		repair, _ := pack["repair"].(object)
		if report, ok := repair["check"].(object); ok {
			request["package"] = merge(pack, object{"repair": merge(repair, object{"check": withoutCheckOutput(report)})})
			payload = jsonBytes(request)
		} else if reports, ok := pack["checks"].([]object); ok && (role == "mini_review" || role == "review" || role == "extra_review") {
			short := make([]object, len(reports))
			for i, report := range reports {
				short[i] = withoutCheckOutput(report)
			}
			request["package"] = merge(pack, object{"checks": short})
			payload = jsonBytes(request)
		}
	}
	inv := invocation{payload: payload, system: prompt, guidance: "Use only the supplied JSON package.",
		writePaths: writePaths, images: materials.images, imageProof: proofs, hasMaterials: hasMaterials}
	return step{stage: role, inputBytes: len(payload) + imageBytes, ref: ref,
		repairUsage: ref["repair"] == true || ref["plan_rework"] == true}, inv.withRoute(routeOf(selection)), nil
}

func (inv invocation) withRoute(route modelRoute) invocation {
	inv.selection = route.selection()
	inv.argv = slices.Concat([]string{"pi"}, piFlags, []string{"--system-prompt", inv.system,
		"--append-system-prompt", inv.guidance, "--provider", route.provider, "--model", route.model, "--thinking", route.thinking})
	return inv
}

func (w *workflow) firstInputFits(head string, files sourceFiles, task []byte, bundle *inputBundle) (bool, error) {
	var pack object
	if w.autoTree != nil {
		var err error
		pack, _, err = w.firstDiscoveryPack()
		if errors.Is(err, errSnapshotLimit) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	} else {
		baseline, err := sourcePackage(head, files)
		if err != nil {
			return false, err
		}
		pack = object{"baseline": baseline, "write_paths": w.config.raw["write_paths"], "checks": w.config.raw["checks"]}
	}
	initial := *w
	initial.task, initial.bundle = string(task), bundle
	s, _, err := initial.buildRoleInvocation("explore", pack, nil, nil, nil)
	return err == nil && s.inputBytes <= w.config.inputLimit, err
}

func (w *workflow) prepareRole(role string, pack, ref object, writePaths []string, continuation object) (step, invocation, error) {
	if c := w.checkpoint; c != nil && ref["repair"] == true && continuation == nil && c.pendingRepair["stage"] == role {
		if len(w.decisions) == 0 {
			return step{}, invocation{}, invalidCheckpoint
		}
		decision := w.decisions[len(w.decisions)-1]
		if decision["stage"] != role || !permittedRepairPaths(writePaths, w.config.writePaths[role]) {
			return step{}, invocation{}, invalidCheckpoint
		}
		continuation = object{"id": decision["id"], "question": decision["question"], "choices": decision["choices"], "response": decision["response"]}
	}
	s, inv, err := w.buildRoleInvocation(role, pack, ref, writePaths, continuation)
	if err != nil {
		return step{}, invocation{}, err
	}
	if s.inputBytes > w.config.inputLimit {
		if inv.hasMaterials {
			return step{}, invocation{}, w.stopFor("bundle_limit", "task and materials exceed the configured input limit")
		}
		return step{}, invocation{}, fmt.Errorf("input limit exceeded: %s", role)
	}
	if len(inv.imageProof) != 0 {
		if err := w.prepareImageReader(); err != nil {
			return step{}, invocation{}, w.stopFor("images_unsupported", err.Error())
		}
	}
	return s, inv, nil
}

//go:embed jev.mjs
var jevBridge string

func (w *workflow) adviseCorrection(ctx context.Context, failure string) (bool, any) {
	diagnostic := object{"failure": failure, "completed": true, "tools": false}
	if agent, err := w.agentDirectory(); err == nil {
		classification, err := w.runPiTransport(ctx, []string{"node", "--input-type=module", "--eval", jevBridge, agent, failure}, piJevTraffic, "", min(w.config.timeout, 4*time.Second), 4096, nil)
		if hint := string(classification.stdout); err == nil && classification.code == 0 && (hint == "correct" || hint == "stop") {
			diagnostic["classification"] = hint
		}
	}
	answer, routing, err := w.astraAdvice(ctx, "format_advisor", `A tool-free role returned an unusable final response. pi_assistant_response means invalid assistant content or JSON; pi_role_schema means wrong JSON fields or values. Decide whether one format correction by that same role is appropriate. Return only {"action":"correct"} or {"action":"stop"}.`, diagnostic)
	if err != nil {
		return false, routing
	}
	advice, err := fields(answer, "action", "advisor")
	return err == nil && advice["action"] == "correct", routing
}

const (
	astraProvider = "openai-codex"
	astraModel    = "gpt-6.3-astra"
)

func (w *workflow) astraReviewsCandidate() bool {
	if w.config.tiered() {
		return len(w.config.routesFor("red_advisor")) > 0
	}
	if w.config.routed() {
		return slices.Contains(w.config.routesFor("review"), astra63)
	}
	for _, role := range []string{"mini_review", "review"} {
		selection := w.config.roles[role]
		if selection["provider"] == astraProvider && selection["model"] == astraModel {
			return true
		}
	}
	return false
}

func (w *workflow) adviseRedRepair(pack, candidate, problem object, checkID string) (string, []string, error) {
	if !w.astraReviewsCandidate() {
		return "", nil, w.stopFor("repair_reviewer_missing", stageFailure("repair_reviewer_missing", ""))
	}
	liveAnswer := len(w.decisions) != 0 && (w.deferred == nil || w.deferred.retryFrom == "")
	if liveAnswer || w.hasOpenQuestionOrAmendment() {
		return "", nil, w.stopFor("repair_private_context", "Советнику по RED недоступны приватные данные этого запуска")
	}
	baseline, baselineOK := pack["baseline"].(object)
	plan, planOK := pack["plan"].(object)
	check, checkOK := problem["check"].(object)
	if !baselineOK || !planOK || !checkOK {
		return "", nil, nil
	}
	payload := object{
		"baseline": baseline, "plan": plan, "implementation": candidate,
		"check":       object{"id": checkID, "exit_code": check["exit_code"]},
		"write_paths": object{"code": w.config.writePaths["code"], "tests": w.config.writePaths["tests"]},
	}
	prompt := prompts.RedRepairAdvice
	if len(w.decisions) != 0 {
		payload["decisions"] = w.decisions
		prompt += " Use package.decisions only as private product answers. Keep all existing constraints. Never quote the answers."
	}
	request := object{"role": "red_advisor", "task": w.task, "package": payload}
	answer, routing, err := w.astraAdvice(w.ctx, "red_advisor", prompt, request)
	w.redAdvisorRouting = routing
	if err != nil {
		return "", nil, err
	}
	advice, err := fields(answer, "author repair_paths", "red advisor")
	if err != nil {
		return "", nil, nil
	}
	author := str(advice["author"])
	paths, ok := stringList(advice["repair_paths"])
	if !slices.Contains(writers, author) || !ok || !permittedRepairPaths(paths, w.config.writePaths[author]) {
		return "", nil, nil
	}
	return author, paths, nil
}

func permittedRepairPaths(paths, allowed []string) bool {
	return len(paths) > 0 && len(pathSet(paths)) == len(paths) &&
		!slices.ContainsFunc(paths, func(path string) bool { return !slices.Contains(allowed, path) })
}

func (w *workflow) astraAdvice(ctx context.Context, lane, prompt string, request object) (any, any, error) {
	payload := jsonBytes(request)
	if len(payload) > w.config.inputLimit {
		return nil, nil, errors.New("advisor input limit exceeded")
	}
	timeout := min(w.config.timeout, 30*time.Second)
	invoke := func(ctx context.Context, candidate modelRoute) (roleResult, error) {
		argv := slices.Concat([]string{"pi"}, piFlags, []string{"--provider", candidate.provider,
			"--model", candidate.model, "--thinking", candidate.thinking, "--system-prompt", prompt})
		result, err := w.runPiTransport(ctx, argv, piModelTraffic, candidate.provider, timeout, min(w.config.outputLimit, 256<<10), payload)
		answer, err := w.readPiResponse(result, err, candidate.selection(), nil, piAdvisorCall)
		return roleResult{started: result.started, parsed: answer}, err
	}
	if w.routeState == nil {
		result, err := invoke(ctx, astra63)
		return result.parsed, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := w.invokeRouted(ctx, lane, modelRoute{}, false, invoke)
	return result.parsed, result.process["routing"], err
}

func (w *workflow) readPiResponse(result processResult, processErr error, selection object, images []imageProof, kind piCallKind) (any, error) {
	var usage piCallUsage
	if w.piUsage != nil && result.started {
		defer func() { w.piUsage.record(kind, usage) }()
	}
	if processErr != nil || result.code != 0 {
		return nil, piFailure{code: piProcess}
	}
	return piResponse(result.stdout, selection, images, &usage, w.routeState != nil, w.config.tiered())
}

func (w *workflow) invokeRole(ctx context.Context, s step, inv invocation) (roleResult, error) {
	if w.checkpoint != nil && !w.checkpoint.authorsDone {
		if entry := w.checkpoint.lookup(s); entry != nil {
			if err := ctx.Err(); err != nil {
				return roleResult{}, err
			}
			return w.resumeRole(s, inv, entry)
		}
	}
	kind := piRoleCall
	if s.repairUsage {
		kind = piRepairCall
	}
	result, err := w.invokeWithStartRetry(ctx, s, inv, kind)
	failure, malformed := formatFailure(err)
	if !malformed {
		if errors.Is(ctx.Err(), context.Canceled) {
			return result, ctx.Err()
		}
		return result, err
	}
	model := result.route.model
	markFormat := func(result *roleResult, count int) {
		if reportPiModel(model) {
			result.process = merge(result.process, object{"format_error": object{"model": model, "count": count}})
		}
	}
	markFormat(&result, 1)
	if errors.Is(ctx.Err(), context.Canceled) {
		return result, ctx.Err()
	}
	if result.process["start_retry"] == true || ctx.Err() != nil || w.config.formatCorrection == "off" || failure.kind == "scope" {
		return result, err
	}
	if s.stage == "amend_analysis" {
		if w.analyzing.corrected {
			return result, err
		}
		w.analyzing.corrected = true
	} else if w.config.formatCorrection != "direct" {
		correct, routing := w.adviseCorrection(ctx, failure.code)
		if routing != nil {
			result.process["advisor_routing"] = routing
		}
		if !correct {
			return result, err
		}
	}
	inv.guidance += correctionInstruction + " " + failure.hint
	var corrected roleResult
	var retryErr error
	if w.routeState != nil {
		corrected, retryErr = w.invokeRoutedRole(ctx, s, inv, piCorrectionCall, result.route, false)
		corrected.process = merge(result.process, corrected.process, object{"initial_routing": result.process["routing"]})
	} else {
		corrected, retryErr = w.invokeOnce(ctx, s, inv.withRoute(result.route), piCorrectionCall)
	}
	if corrected.process != nil {
		corrected.process["correction"] = failure.code
	}
	count := 1
	if _, invalid := formatFailure(retryErr); invalid {
		if corrected.route != (modelRoute{}) && corrected.route.model != model {
			corrected.process["correction_format_error"] = object{"model": corrected.route.model, "count": 1}
		} else {
			count++
		}
	}
	markFormat(&corrected, count)
	return corrected, retryErr
}

const correctionInstruction = " Your previous response was invalid. Correct its format: return exactly the requested JSON schema, only permitted paths and no extra fields or prose."

func (w *workflow) invokeWithStartRetry(ctx context.Context, s step, inv invocation, kind piCallKind) (roleResult, error) {
	retryStart := len(inv.images) == 0 && s.stage != "ask" && !slices.Contains(reviewers, s.stage)
	if w.routeState != nil {
		return w.invokeRoutedRole(ctx, s, inv, kind, modelRoute{}, retryStart)
	}
	if !retryStart {
		return w.invokeOnce(ctx, s, inv, kind)
	}
	ctx, cancel := context.WithTimeout(ctx, w.config.timeout)
	defer cancel()
	result, err := w.invokeOnce(ctx, s, inv, kind)
	if !result.startAgain || ctx.Err() != nil {
		return result, err
	}
	result, err = w.invokeOnce(ctx, s, inv, kind)
	if result.startAttempted {
		result.process = merge(result.process, object{"start_retry": true})
	}
	return result, err
}

func (w *workflow) invokeRoutedRole(ctx context.Context, s step, inv invocation, kind piCallKind, from modelRoute, retryStart bool) (roleResult, error) {
	ctx, cancel := context.WithTimeout(ctx, w.config.timeout)
	defer cancel()
	lane := configuredRole(s.stage)
	var startRetried bool
	result, err := w.invokeRouted(ctx, lane, from, len(inv.images) != 0, func(ctx context.Context, candidate modelRoute) (roleResult, error) {
		if kind == piCorrectionCall && w.config.formatCorrection == "direct" && candidate != from {
			return roleResult{}, piFailure{code: routesUnavailable}
		}
		inv := inv.withRoute(candidate)
		result, err := w.invokeOnce(ctx, s, inv, kind)
		if retryStart && result.startAgain && ctx.Err() == nil {
			retryStart = false
			result, err = w.invokeOnce(ctx, s, inv, kind)
			startRetried = result.startAttempted
		}
		return result, err
	})
	if startRetried {
		result.process["start_retry"] = true
	}
	return result, err
}

func formatFailure(err error) (piFailure, bool) {
	var failure piFailure
	ok := errors.As(err, &failure) && (failure.code == piRoleSchema || failure.code == piAssistantResponse)
	return failure, ok
}

func (w *workflow) invokeOnce(ctx context.Context, s step, inv invocation, kind piCallKind) (roleResult, error) {
	var process processResult
	var answer any
	var err, responseErr error
	if w.routeState != nil && inv.selection["provider"] == claudeProvider {
		process, answer, responseErr = w.callClaude(ctx, s.stage, inv)
	} else {
		process, err = w.runMaterialRole(ctx, inv)
		answer, responseErr = w.readPiResponse(process, err, inv.selection, inv.imageProof, kind)
	}
	result := roleResult{route: routeOf(inv.selection), started: process.started, startAttempted: process.startAttempted, startAgain: !process.started && process.startAgain}
	if err == nil && (inv.selection["provider"] != claudeProvider || w.routeState == nil || process.started) {
		result.process = object{"output_bytes": len(process.stdout), "exit_code": process.code}
	}
	if errors.Is(err, context.Canceled) {
		return result, err
	}
	if responseErr != nil {
		return result, fmt.Errorf("%s: %w", s.stage, responseErr)
	}
	if len(inv.images) != 0 && len(jsonBytes(answer)) > w.config.outputLimit {
		return result, fmt.Errorf("%s: %w", s.stage, piFailure{code: piProcess})
	}
	result, err = w.validateRoleResult(s, inv, result, answer)
	if err == nil && w.checkpoint != nil {
		if !w.checkpoint.authorsDone {
			w.recordRole(s, inv, answer, kind == piCorrectionCall)
		} else if s.ref["repair"] == true && result.status == "ok" {
			result.repairResponse = answer
		}
	}
	return result, err
}

func (w *workflow) validateRoleResult(s step, inv invocation, result roleResult, answer any) (roleResult, error) {
	var status string
	var parsed any
	var err error
	if s.stage == "amend_analysis" {
		status, parsed, err = w.validateAmendmentResponse(answer)
	} else {
		response, _ := answer.(object)
		waves, hasWaves := response["waves"]
		scheduled := s.stage == "plan" && w.config.docs && response["status"] == "ok" && hasWaves
		if scheduled {
			// Планировщик проверит состав волн. Для контрольной точки нужен исходный ответ
			response = maps.Clone(response)
			delete(response, "waves")
			answer = response
		}
		role := s.stage
		classify := w.config.tiered() && role == "explore" && response["status"] == "ok"
		if classify {
			stripped := maps.Clone(response)
			delete(stripped, "tier")
			answer = stripped
		}
		status, parsed, err = validateResponse(role, answer, inv.writePaths, w.config.tiered())
		if err == nil && classify {
			tier := str(response["tier"])
			if !validTier(tier) {
				err = errors.New("tier must be S, M or L")
			} else {
				scope := parsed.(object)
				code, tests := w.config.writePaths["code"], w.config.writePaths["tests"]
				if scope["action"] == "ok" {
					code, tests = scope["code"].([]string), scope["tests"].([]string)
				}
				scope["tier"] = effectiveTier(tier, slices.Concat(code, tests))
			}
		}
		if err == nil && scheduled {
			parsed.(object)["waves"] = waves
		}
	}
	if err == nil && s.stage == "explore" && status == "ok" {
		_, auto := parsed.(object)["action"]
		if auto != (w.autoTree != nil) {
			err = errors.New("wrong explorer response")
		}
	}
	if err != nil {
		// В подсказку попадает только тип ошибки. Путь, текст ответа и приватные
		// данные могут быть частью сообщения валидатора после двоеточия.
		hint, _, _ := strings.Cut(err.Error(), ":")
		var invalid invalidFields
		if errors.As(err, &invalid) {
			hint = "expected exactly these fields in " + invalid.label + ": " + invalid.expected
			if w.config.tiered() && s.stage == "explore" && strings.Contains(invalid.expected, "findings") {
				hint += " tier"
			}
		}
		failure := piFailure{code: piRoleSchema, hint: "Validation failed: " + hint + "."}
		response, _ := answer.(object)
		// Если путь запрещен, не просим модель исправить даже явно неверный формат ответа
		if s.stage == "mini_review" && response["status"] == "reject" {
			paths, _ := stringList(response["repair_paths"])
			if _, scopeErr := w.repairAuthor(paths); scopeErr != nil {
				return result, w.stopFor("repair_unresolved", "mini_review: repair outside permitted scope")
			}
		}
		if w.config.tiered() && patchReviewer(s.stage) {
			paths, _ := stringList(response["repair_paths"])
			for _, name := range paths {
				if _, scopeErr := w.repairAuthor([]string{name}); scopeErr != nil {
					failure.kind = "scope"
				}
			}
		}
		if slices.Contains(writers, s.stage) {
			files, _ := response["files"].([]any)
			for _, value := range files {
				file, _ := value.(object)
				if path, ok := file["path"].(string); ok && !slices.Contains(inv.writePaths, path) {
					failure.kind = "scope"
					break
				}
			}
		}
		return result, fmt.Errorf("%s: %w", s.stage, failure)
	}
	if w.autoTree != nil && slices.Contains(writers, s.stage) && status == "ok" {
		for _, data := range parsed.(changes) {
			if len(data) > w.config.automatic.fileBytes || !safeAutomaticText(data, w.config.automatic) {
				return result, stopped("automatic writer content refused")
			}
		}
	}
	if len(inv.images) != 0 {
		result.process["image_count"] = len(inv.images)
	}
	result.status, result.parsed = status, parsed
	return result, nil
}

func (r roleResult) measurements(s step) object {
	return merge(object{"input_bytes": s.inputBytes}, r.process)
}

func (s step) finishedDetails(status string, details object) object {
	result := merge(s.ref, object{"status": status}, details)
	delete(result, "plan_rework")
	return result
}

func (w *workflow) finishRole(s step, result roleResult) error {
	details := result.measurements(s)
	if s.stage == "explore" && w.autoTree != nil && result.status == "ok" {
		details["discovery_action"] = result.parsed.(object)["action"]
	}
	if s.stage == "explore" && result.status == "ok" && w.config.tiered() && result.parsed.(object)["tier"] != nil {
		details["tier"] = result.parsed.(object)["tier"]
	}
	privateInput := w.deferred != nil || w.hasPrivateRoleInput()
	rejection, repairable := result.parsed.(reviewRejection)
	switch {
	case repairable:
		details["reason_code"] = "review_reject"
		if s.stage == "mini_review" {
			details["reason_code"] = "mini_reject"
		}
		if _, err := w.repairAuthor(rejection.repairPaths); err == nil || !privateInput {
			details["repair_paths"] = rejection.repairPaths
		}
		if !privateInput {
			details["summary"] = rejection.reason
		}
	case slices.Contains([]string{"approve", "reject"}, result.status):
		if result.status == "reject" {
			details["reason_code"] = s.stage + "_reject"
			if s.stage == "extra_review" {
				details["reason_code"] = "review_reject"
			}
		}
		if !privateInput {
			details["summary"] = result.parsed
		}
	case (s.stage == "explore" || s.stage == "plan") && !privateInput:
		key := "findings"
		if s.stage == "plan" {
			key = "steps"
		}
		entries, _ := result.parsed.(object)[key].([]string)
		if len(entries) > 0 {
			details["summary"] = entries[0]
		}
	case slices.Contains(writers, s.stage) && s.ref["docs_phase"] == nil:
		details["paths"] = slices.Sorted(maps.Keys(result.parsed.(changes)))
	}
	return w.finish(s, result.status, details)
}

func (w *workflow) finishRoleError(s step, result roleResult, err error) error {
	details := result.measurements(s)
	if errors.Is(err, context.Canceled) {
		details["reason_code"] = "cancelled"
		return w.finish(s, "cancelled", details)
	}
	var failure piFailure
	if errors.As(err, &failure) {
		failure.journalDetails(details)
		if _, malformed := formatFailure(err); s.stage == "amend_analysis" && malformed {
			details["reason_code"] = "amendment_format"
		}
		details["summary"] = err.Error()
	}
	return w.finish(s, "unknown", details)
}

func (w *workflow) roleAttempt(role string, pack object, allowAmend bool, ref object, writePaths []string, continuation object) (step, roleResult, error) {
	if allowAmend {
		if err := w.amendmentBoundary(w.checkPendingAmendment); err != nil {
			return step{}, roleResult{}, err
		}
	}
	spec, inv, err := w.prepareRole(role, pack, ref, writePaths, continuation)
	if err != nil {
		return step{}, roleResult{}, err
	}
	return w.runRoleAttempt(spec, inv, allowAmend)
}

func (w *workflow) runRoleAttempt(spec step, inv invocation, allowAmend bool) (step, roleResult, error) {
	steps, err := w.begin([]step{spec}, allowAmend, false)
	if err != nil {
		return step{}, roleResult{}, err
	}
	s := steps[0]
	result, err := w.invokeRole(w.ctx, s, inv)
	if err != nil {
		if finishErr := w.finishRoleError(s, result, err); finishErr != nil {
			return s, result, finishErr
		}
		return s, result, err
	}
	if result.status != "question" {
		err = w.finishRole(s, result)
	}
	return s, result, err
}

func (q roleQuestion) matches(d object) bool {
	choices, ok := d["choices"].([]object)
	return ok && d["question"] == q.text && slices.EqualFunc(choices, q.choices, maps.Equal[object, object])
}

func (w *workflow) repeatedQuestion(stage string, question roleQuestion) bool {
	if stage == "amend_analysis" {
		// Ответ храним только в записи уточнения. В текущей ревизии ищем повторы
		// среди последних уточнений с эффектом report, т.к. только они не меняют ревизию
		for i := len(w.analyzed) - 1; i >= 0 && w.analyzed[i].effect == "report"; i-- {
			decision, _ := w.analyzed[i].record["decision"].(object)
			if question.matches(decision) {
				return true
			}
		}
		return false
	}
	return slices.ContainsFunc(w.decisions, func(d object) bool {
		return d["stage"] == stage && d["revision"] == w.revision && question.matches(d)
	})
}

func (w *workflow) answerRoleQuestion(s step, result roleResult, ref object) (object, object, error) {
	if c := w.checkpoint; c != nil && result.process["resumed"] == true && len(w.decisions) < len(c.decisions) {
		return w.resumeQuestion(s, result, ref)
	}
	if !result.freshQuestion && w.repeatedQuestion(s.stage, result.parsed.(roleQuestion)) {
		details := result.measurements(s)
		details["reason_code"] = "question_repeated"
		if err := w.finish(s, "unknown", details); err != nil {
			return nil, nil, err
		}
		delete(w.activeAuthors, str(s.ref["attempt_id"]))
		return nil, nil, w.stopFor("question_repeated", "role repeated an answered question")
	}
	q, err := w.openQuestion(s, result)
	if err != nil {
		return nil, nil, err
	}
	delete(w.activeAuthors, str(s.ref["attempt_id"]))
	answer, err := w.awaitQuestion(q, s.stage)
	return answer, merge(ref, object{"continuation_of": q.attemptID}), err
}

func (w *workflow) continueRole(s step, result roleResult, pack object, allowAmend bool, ref object, writePaths []string) (roleResult, error) {
	for result.status == "question" {
		answer, nextRef, err := w.answerRoleQuestion(s, result, ref)
		if err != nil {
			return roleResult{}, err
		}
		ref = nextRef
		s, result, err = w.roleAttempt(s.stage, pack, allowAmend, ref, writePaths, answer)
		if err != nil {
			return roleResult{}, err
		}
	}
	return result, nil
}

func (w *workflow) role(role string, pack object, allowAmend bool, ref object, writePaths []string) (roleResult, error) {
	s, result, err := w.roleAttempt(role, pack, allowAmend, ref, writePaths, nil)
	if err != nil {
		return roleResult{}, err
	}
	return w.continueRole(s, result, pack, allowAmend, ref, writePaths)
}

type roleJob struct {
	role      string
	pack, ref object
	paths     []string
}

func (w *workflow) authors(pack object, testsOnly bool) error {
	var jobs []roleJob
	for _, role := range writers {
		if (testsOnly && role == "code") || (w.autoTree != nil && w.config.allowSingleWriter && len(w.config.writePaths[role]) == 0) {
			continue
		}
		jobs = append(jobs, roleJob{role: role, pack: pack, paths: w.config.writePaths[role]})
	}
	return w.runWriters(jobs, w.current)
}

func (w *workflow) runWriters(jobs []roleJob, files sourceFiles) error {
	assigned := stringSet{}
	for _, job := range jobs {
		if !slices.Contains(writers, job.role) || !permittedRepairPaths(job.paths, w.config.writePaths[job.role]) {
			return errors.New("Для автора указана недопустимая роль или список файлов")
		}
		for _, name := range job.paths {
			if assigned[name] {
				return errors.New("Один файл назначен нескольким авторам")
			}
			assigned[name] = true
		}
	}
	results, err := w.runBatch(jobs)
	for i, result := range results {
		if result.status == "ok" {
			w.applyChanges(files, jobs[i].role, result)
		}
	}
	return err
}

// Сначала запускаем независимые роли на одной версии входа. Применяем ответы
// только после завершения всей группы, включая возможные вопросы.
func (w *workflow) runBatch(jobs []roleJob) ([]roleResult, error) {
	results := make([]roleResult, len(jobs))
	specs := make([]step, len(jobs))
	invocations := make([]invocation, len(jobs))
	for i, job := range jobs {
		spec, inv, err := w.prepareRole(job.role, job.pack, job.ref, job.paths, nil)
		if err != nil {
			return nil, err
		}
		specs[i], invocations[i] = spec, inv
	}
	steps, err := w.begin(specs, true, true)
	if err != nil {
		return results, errors.Join(err, w.cancelAuthors())
	}
	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	type completed struct {
		index  int
		result roleResult
		err    error
	}
	pending := make(chan completed, len(steps))
	for i, s := range steps {
		go func() { result, err := w.invokeRole(ctx, s, invocations[i]); pending <- completed{i, result, err} }()
	}

	var cause, journalErr error
	var questions []completed
	for range steps {
		done := <-pending
		if journalErr != nil {
			cancel()
			continue
		}
		s, result, err := steps[done.index], done.result, done.err
		id := str(s.ref["attempt_id"])
		switch {
		case w.ctx.Err() != nil || errors.Is(err, context.Canceled):
			cancel()
			err = context.Canceled
			journalErr = w.finishRoleError(s, result, err)
		case err != nil:
			cancel()
			if cause == nil {
				cause = err
			}
			journalErr = w.finishRoleError(s, result, err)
		case result.status == "question":
			if len(steps) > 1 {
				// Авторы разных страниц могли задать одинаковый вопрос до первого ответа
				if w.config.docs {
					done.result.freshQuestion = !w.repeatedQuestion(s.stage, result.parsed.(roleQuestion))
				}
				if ms := w.directory.timing.sample(); ms >= 0 {
					done.result.process["role_end_ms"] = int(ms)
				}
			}
			s.cancelDetails = result.measurements(s)
			w.activeAuthors[id] = s
			questions = append(questions, done)
			continue
		default:
			results[done.index] = result
			journalErr = w.finishRole(s, result)
		}
		if journalErr != nil {
			cancel()
			continue
		}
		delete(w.activeAuthors, id)
	}
	if err := errors.Join(journalErr, w.ctx.Err(), cause); err != nil {
		return results, errors.Join(err, w.cancelAuthors())
	}

	// Блокирующий отказ завершает ревью без лишнего вопроса от другой модели.
	if len(questions) > 0 {
		for _, result := range results {
			if reason, ok := result.parsed.(string); ok && result.status == "reject" {
				err := w.stopFor("review_reject", w.reviewRejection("review: reject", reason))
				return results, errors.Join(err, w.cancelAuthors())
			}
		}
	}

	// Все запросы партии уже завершены. Теперь можно принимать решения по порядку заданий
	if w.deferred != nil || w.config.docs {
		slices.SortFunc(questions, func(a, b completed) int {
			return a.index - b.index
		})
	}
	for i, queued := range questions {
		job := jobs[queued.index]
		result, err := w.continueRole(steps[queued.index], queued.result, job.pack, true, job.ref, job.paths)
		if err != nil {
			if w.deferred != nil && w.reasonCode == "question_wait_disabled" {
				for _, next := range questions[i+1:] {
					s := steps[next.index]
					details := next.result.measurements(s)
					if c := w.checkpoint; c != nil && len(c.entries) > 0 && len(w.decisions) < deferredLimit && w.revision == 1 {
						c.queued = append(c.queued, journalRow(s.stage, "finished", s.finishedDetails("question", details)))
					} else {
						err = errors.Join(err, w.finish(s, "question", details))
					}
					delete(w.activeAuthors, str(s.ref["attempt_id"]))
				}
			}
			return results, errors.Join(err, w.cancelAuthors())
		}
		results[queued.index] = result
	}
	return results, nil
}

func (w *workflow) cancelAuthors() error {
	// В одной ревизии r1:9 предшествует r1:10
	ids := slices.SortedFunc(maps.Keys(w.activeAuthors), func(a, b string) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	})
	for _, id := range ids {
		s := w.activeAuthors[id]
		details := merge(s.cancelDetails, object{"summary": "parallel dispatch interrupted"})
		if err := w.finish(s, "cancelled", details); err != nil {
			return err
		}
		delete(w.activeAuthors, id)
	}
	return nil
}

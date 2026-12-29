package flow

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const activeContextName = ".flow-context.json"
const askContextName = ".ask-context.json"
const askPlanName = ".ask-plan.json"
const askAnswerLimit = 16 << 10

func (w *workflow) storeProgress() error {
	if w.profilePath == "" {
		return nil
	}
	snapshot := object{"revision": w.revision, "plan": w.previousPlan, "implementation": implementation(w.config.frozen.files, w.current)}
	if len(jsonLine(snapshot)) > w.config.inputLimit {
		snapshot = object{"revision": w.revision, "overflow": true}
	}
	return w.directory.gate(func() error { return w.directory.replace(askPlanName, snapshot) })
}

func (w *workflow) storeActiveContext(baseline object) error {
	binding := object{"repo": w.repo, "profile": w.profilePath, "input_limit": w.config.inputLimit,
		"context_bytes": 0, "bundle_limits": w.config.raw["bundle_limits"]}
	if w.profilePath != "" {
		if w.config.docs {
			// Отдельный процесс ask читает исходный профиль без флагов запуска
			baseline = merge(baseline, object{"mode": "documentation"})
		}
		data := object{"task": w.task, "baseline": baseline, "bundle": nil, "explore": w.config.roles["explore"]}
		if w.config.routed() {
			data["route_matrix"] = w.config.routeMatrix
		}
		if fallback, ok := w.config.fallbacks["explore"]; ok {
			data["explore_fallback"] = fallback.selection()
		}
		if w.bundle != nil {
			data["bundle"] = storedBundle(w.bundle)
		}
		wire := jsonLine(data)
		if err := w.directory.replace(askContextName, data); err != nil {
			return err
		}
		binding["context_bytes"] = len(wire)
	}
	return w.directory.replace(activeContextName, binding)
}

func (d *runDirectory) activeBinding() (object, error) {
	binding, err := d.read(activeContextName, 64<<10)
	if err != nil || binding == nil {
		return nil, errors.New("active run binding unavailable")
	}
	if _, err = fields(binding, "repo profile input_limit context_bytes bundle_limits", "active run binding"); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(str(binding["repo"])) {
		return nil, errors.New("invalid active run binding")
	}
	return binding, nil
}

func (d *runDirectory) askSnapshot() ([]object, error) {
	latest := make([]object, 0, 12)
	_, err := d.hasJournalRow(func(line []byte) bool {
		value, err := strictJSON(line)
		row, ok := value.(object)
		if err == nil && ok && str(row["event"]) == "finished" && str(row["stage"]) != "amendment" {
			if len(latest) == cap(latest) {
				copy(latest, latest[1:])
				latest = latest[:len(latest)-1]
			}
			latest = append(latest, object{"stage": row["stage"], "status": row["status"], "revision": row["revision"]})
		}
		return false
	})
	return latest, err
}

func (d *runDirectory) askAmendments(revision int) ([]analyzedAmendment, error) {
	entries, err := d.amendmentEntries()
	if err != nil {
		return nil, err
	}
	accepted := make(map[string]amendmentEntry)
	for _, entry := range entries {
		if entry.state == "queued" {
			if _, duplicate := accepted[entry.id]; duplicate || entry.revision > revision {
				return nil, errors.New("invalid question amendment binding")
			}
			accepted[entry.id] = entry
		}
	}
	if len(accepted) == 0 {
		return nil, nil
	}
	type decision struct {
		effect     string
		revision   int
		superseded bool
	}
	decisions := make(map[string]decision)
	questions := make(map[string]pendingQuestion)
	mismatch, err := d.hasJournalRow(func(line []byte) bool {
		value, err := strictJSON(line)
		row, ok := value.(object)
		if err != nil || !ok || str(row["event"]) != "finished" {
			return false
		}
		stage, status := str(row["stage"]), str(row["status"])
		if stage == "amend_analysis" && status == "question" {
			id := str(row["amendment_id"])
			entry, found := accepted[id]
			rev, ok := integer(row["revision"])
			if !found || !ok || rev < entry.revision || rev > revision || questions[id].id != "" {
				return true
			}
			questions[id] = pendingQuestion{id: str(row["question_id"]), attemptID: str(row["attempt_id"]), revision: rev}
			return false
		}
		analyzed := stage == "amendment" && status == "analyzed"
		superseded := stage == "revision" && status == "superseded"
		if !analyzed && !superseded {
			return false
		}
		id := str(row["amendment_id"])
		entry, found := accepted[id]
		rev, _ := integer(row["revision"])
		if !found || rev < entry.revision || rev > revision {
			return true
		}
		previous, seen := decisions[id]
		if analyzed {
			effect := str(row["effect"])
			compatible, _ := row["compatible"].(bool)
			if seen || str(row["attempt_id"]) != "amendment:"+id {
				return true
			}
			if !compatible || (effect != "report" && effect != "tests" && effect != "contract") {
				effect = ""
			}
			decisions[id] = decision{effect: effect, revision: rev}
			return false
		}
		if (previous.effect != "tests" && previous.effect != "contract") || previous.revision != rev ||
			previous.superseded || rev >= revision || str(row["attempt_id"]) != "revision:"+strconv.Itoa(rev) {
			return true
		}
		previous.superseded = true
		decisions[id] = previous
		return false
	})
	if err != nil || mismatch {
		return nil, errors.New("invalid question amendment history")
	}
	var snapshot []analyzedAmendment
	for _, entry := range entries {
		state := decisions[entry.id]
		if state.effect != "report" && !state.superseded {
			continue
		}
		record, bundle, err := d.amendmentPayload(entry)
		if err != nil {
			return nil, err
		}
		record = merge(record, object{"analysis": object{"effect": state.effect}})
		if q, asked := questions[entry.id]; asked {
			receipt, err := d.read(amendmentDecisionName(entry.id), questionFileLimit+answerFileLimit+512)
			answer, ok := receipt["decision"].(object)
			rev, valid := integer(receipt["revision"])
			if err != nil || !ok || !valid || rev != state.revision || rev != q.revision ||
				receipt["attempt_id"] != q.attemptID || receipt["amendment_id"] != entry.id || answer["id"] != q.id {
				return nil, errors.New("invalid clarification decision binding")
			}
			record["decision"] = answer
		}
		snapshot = append(snapshot, analyzedAmendment{entry: entry, record: record, bundle: bundle, effect: state.effect})
	}
	return snapshot, nil
}

func askCLI(ctx context.Context, args cliArgs) int {
	id := args.values["id"]
	request := ".ask-" + id + ".json"
	reservedName := strings.ToLower(request)
	if !amendmentID.MatchString(id) || reservedName == askContextName || reservedName == askPlanName || reservedName == askDecisionsName {
		return 2
	}
	out, err := absolute(args.values["out"])
	if err != nil {
		return 2
	}
	fd, err := openPrivate(out)
	if err != nil {
		return 3
	}
	defer fd.Close()
	d := runDirectory{dir: fd}
	gate := func(transaction func() error) error {
		return d.withGate(func(gate *os.File) error { return waitAmendGate(ctx, gate) }, transaction)
	}
	var binding, snapshot object
	if err := gate(func() error {
		phase, err := d.phase()
		if err != nil || phase != "open" {
			return err
		}
		live, err := d.live()
		if err != nil || !live {
			return err
		}
		binding, err = d.activeBinding()
		if err != nil || !hasText(binding["profile"]) {
			return err
		}
		length, _ := integer(binding["context_bytes"])
		if length < 1 {
			return nil
		}
		snapshot, err = d.read(askContextName, length)
		return err
	}); err != nil {
		return 3
	}
	if snapshot == nil {
		return 2
	}
	repo := str(binding["repo"])
	profile, config, err := preparationConfig(args.values["config"], repo)
	route, _ := snapshot["explore"].(object)
	fallback, _ := snapshot["explore_fallback"].(object)
	if err != nil || profile != str(binding["profile"]) || !maps.Equal(route, config.roles["explore"]) ||
		config.routeMatrix != str(snapshot["route_matrix"]) || config.fallbacks["explore"] != routeOf(fallback) {
		return 2
	}
	name := args.values["bundle"]
	limits := config.bundleLimits
	limits.decodedBytes = min(limits.decodedBytes, config.inputLimit)
	_, bundle, err := loadBundleFor(ctx, name, repo, limits)
	if err != nil {
		return refuseAskBundle(err)
	}
	if !bundleFits(bundle, config.inputLimit) {
		return 2
	}
	initial, err := restoreBundle(snapshot["bundle"])
	if err != nil {
		return 3
	}
	w := &workflow{ctx: ctx, repo: repo, out: out, piDir: filepath.Join(out, "pi"), task: str(snapshot["task"]), config: config,
		bundle: initial, askBundle: bundle, piUsage: &piUsage{}}
	if config.routed() {
		w.routeState = &routeState{directory: &d}
	}
	var pack object
	reserved := false
	err = gate(func() error {
		phase, revision, err := d.currentPhase()
		if err != nil || phase != "open" {
			return err
		}
		live, err := d.live()
		if err != nil || !live {
			return err
		}
		if exists, err := d.exists(request); err != nil || exists {
			return err
		}
		recent, err := d.askSnapshot()
		if err != nil {
			return err
		}
		pack = object{"baseline": snapshot["baseline"], "revision": revision, "recent": recent}
		plan, err := d.read(askPlanName, config.inputLimit)
		if err != nil {
			return err
		}
		if r, ok := integer(plan["revision"]); ok && r == revision {
			if plan["overflow"] == true {
				return errors.New("ask progress exceeds input limit")
			}
			pack["approved_plan"] = plan["plan"]
			pack["implementation"] = plan["implementation"]
		}
		decisions, err := d.askDecisions(revision, config.inputLimit)
		if err != nil {
			return err
		}
		if len(decisions) > 0 {
			pack["decisions"] = decisions
		}
		w.revision = revision
		w.analyzed, err = d.askAmendments(revision)
		if err != nil {
			return err
		}
		if err = d.replace(request, object{"id": id}); err != nil {
			return err
		}
		reserved = true
		return nil
	})
	if err != nil {
		return 3
	}
	if !reserved {
		return 2
	}
	s, inv, err := w.prepareRole("ask", pack, nil, nil, nil)
	if err != nil {
		return 2
	}
	result, err := w.invokeRole(ctx, s, inv)
	// Если расход токенов неизвестен, оставляем ID за запросом и ставим partial.
	// Ни данные о расходе, ни поздний ответ не влияют на приемку изменений
	metrics := object{"id": id, "pi_usage": w.piUsage.snapshot(err != nil)}
	if routing, found := result.process["routing"]; found {
		metrics["routing"] = routing
	}
	_ = d.replace(request, metrics)
	if err != nil || result.status != "ok" {
		return 3
	}
	if _, err = os.Stdout.Write(jsonLine(object{"id": id, "answer": result.parsed})); err != nil {
		return 3
	}
	return 0
}

func refuseAskBundle(err error) int {
	if issue := bundleIssue(err); len(issue) != 0 {
		if _, err := os.Stdout.Write(jsonLine(issue)); err != nil {
			return 3
		}
	}
	return 2
}

package flow

import (
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
)

func patchReviewer(role string) bool {
	return role == "review" || role == "extra_review"
}

func validTier(tier string) bool {
	return tier == "S" || tier == "M" || tier == "L"
}

var camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)
var acronymBoundary = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)

// Разведчик оценивает смысл задачи. Размер записи и явно рискованные пути
// могут только повысить уровень проверки.
func effectiveTier(tier string, paths []string) string {
	if len(paths) > 6 {
		return "L"
	}
	if len(paths) > 2 && tier == "S" {
		tier = "M"
	}
	for _, name := range paths {
		// Разделяем как userAuth, так и APIHandler до приведения к нижнему регистру.
		name = camelBoundary.ReplaceAllString(name, "$1.$2")
		name = strings.ToLower(acronymBoundary.ReplaceAllString(name, "$1.$2"))
		switch path.Base(name) {
		case "package.json", "go.mod", "cargo.toml", "tsconfig.json":
			if tier == "S" {
				tier = "M"
			}
		}
		for _, part := range strings.FieldsFunc(name, func(r rune) bool {
			return strings.ContainsRune("/._-", r)
		}) {
			switch part {
			case "auth", "authentication", "authorization", "oauth", "login", "session", "sessions", "crypto", "permission", "permissions", "rbac", "security", "payments", "payment", "billing", "migration", "migrations", "infra", "infrastructure", "terraform", "tf", "k8s", "kubernetes", "dockerfile":
				return "L"
			case "api", "apis", "contract", "contracts", "schema", "schemas", "config", "configs", "settings", "toml", "yaml", "yml":
				if tier == "S" {
					tier = "M"
				}
			}
		}
	}
	return tier
}

func (w *workflow) reviewCandidate(evidence, proof, prior object, testsOnly bool) (object, error) {
	acceptance := object{"revision": w.revision, "candidate_attempt": proof["candidate_attempt"], "replay": "ok"}
	input := evidence
	if prior != nil {
		input = merge(input, object{"prior_rejection": prior})
	}
	if !w.config.tiered() {
		mini, err := w.role("mini_review", input, true, proof, nil)
		if err != nil {
			return nil, err
		}
		if mini.status == "reject" {
			rejected := mini.parsed.(reviewRejection)
			author, err := w.repairAuthor(rejected.repairPaths)
			if err != nil {
				return nil, w.stopFor("repair_unresolved", err.Error())
			}
			if testsOnly && author != "tests" {
				return nil, w.stopFor("repair_unresolved", "review requires changes outside the test update")
			}
			return object{"reason": rejected.reason, "repair_paths": rejected.repairPaths}, nil
		}
		acceptance["mini_review"] = mini.status
		input = evidence
	}
	final := merge(input, object{"acceptance": acceptance})
	if !testsOnly {
		delete(final, "previous_plan")
	}
	jobs := []roleJob{{role: "review", pack: final, ref: proof}}
	if w.config.tiered() && evidence["tier"] == "L" {
		jobs = append(jobs, roleJob{role: "extra_review", pack: final, ref: proof})
	}
	var results []roleResult
	if len(jobs) == 1 {
		result, err := w.role("review", final, true, proof, nil)
		if err != nil {
			return nil, err
		}
		results = []roleResult{result}
	} else {
		var err error
		results, err = w.runBatch(jobs)
		if err != nil {
			return nil, err
		}
	}

	var reasons []string
	paths := stringSet{}
	for _, result := range results {
		if result.status == "approve" {
			continue
		}
		rejected, ok := result.parsed.(reviewRejection)
		if !ok {
			return nil, w.stopFor("review_reject", w.reviewRejection("review: reject", str(result.parsed)))
		}
		reasons = append(reasons, rejected.reason)
		for _, name := range rejected.repairPaths {
			owner, err := w.repairAuthor([]string{name})
			if err != nil || testsOnly && owner != "tests" {
				return nil, w.stopFor("repair_unresolved", "review requires changes outside the permitted scope")
			}
			paths[name] = true
		}
	}
	if len(reasons) == 0 {
		return nil, nil
	}
	return object{"reason": strings.Join(reasons, "\n"), "repair_paths": slices.Sorted(maps.Keys(paths))}, nil
}

func (w *workflow) repairReview(original, files sourceFiles, pack, prior object, attempt int) error {
	paths, ok := prior["repair_paths"].([]string)
	if !ok {
		paths, _ = stringList(prior["repair_paths"])
	}
	status := "mini_reject"
	if w.config.tiered() {
		status = "review_reject"
	}
	problem := merge(prior, object{"status": status})
	if owner, err := w.repairAuthor(paths); err == nil {
		return w.repair(owner, paths, original, files, pack, problem, attempt, "")
	}
	if err := w.checkRepairBudget(status); err != nil {
		return err
	}
	// Оба автора получают один отклонённый кандидат и расходуют одну волну.
	candidate := implementation(original, files)
	jobs := make([]roleJob, 0, len(writers))
	for _, role := range writers {
		var targets []string
		for _, name := range paths {
			if slices.Contains(w.config.writePaths[role], name) {
				targets = append(targets, name)
			}
		}
		if !permittedRepairPaths(targets, w.config.writePaths[role]) {
			return w.stopFor("repair_unresolved", "review repair outside scope")
		}
		jobs = append(jobs, roleJob{role: role, paths: targets,
			pack: merge(pack, object{"implementation": candidate, "repair": problem}),
			ref:  object{"candidate_attempt": attempt, "repair": true}})
	}
	results, err := w.runBatch(jobs)
	if err != nil {
		if c := w.checkpoint; c != nil && w.reasonCode == "question_wait_disabled" && w.question != nil {
			c.pendingRepair = object{"stage": w.question.stage, "status": status, "write_paths": paths,
				"candidate_sha256": deferredHash(jsonBytes(candidate))}
		}
		return err
	}
	w.recordRepairs(jobs, results)
	changed := false
	for i, result := range results {
		changed = w.applyChanges(files, jobs[i].role, result) || changed
	}
	if !changed {
		return w.unchangedRepair()
	}
	return nil
}

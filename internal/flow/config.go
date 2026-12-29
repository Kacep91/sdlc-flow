package flow

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"sdlc-flow/internal/projectpath"
)

var roles = []string{"explore", "plan", "plan_review", "code", "tests", "mini_review", "review"}
var tieredRoles = []string{"explore", "plan", "plan_review", "code", "tests", "review", "extra_review"}
var writers = []string{"code", "tests"}
var reviewers = []string{"plan_review", "mini_review", "review", "extra_review"}
var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@+\-]*$`)
var drivePrefix = regexp.MustCompile(`^[A-Za-z]:`)

type stringSet = map[string]bool

type check struct {
	raw     object
	argv    []string
	red     map[int]bool
	probe   *checkProbe
	oldCode bool
}

func (c check) structural() bool {
	return slices.Equal(c.argv, []string{"sdlc", "structure"})
}

type checkProbe struct {
	argv     []string
	fixture  string
	exitCode int
}

type scenario struct {
	id, script, marker string
	checks             []check
}

type config struct {
	raw                                                 object
	roles                                               map[string]object
	fallbacks                                           map[string]modelRoute
	subscriptionRoutes                                  bool
	routeMatrix                                         string
	formatCorrection                                    string
	allowSingleWriter, docs                             bool
	docWaves, docParallel                               int
	inputPaths                                          []string
	writePaths                                          map[string][]string
	checks                                              []check
	scenarios                                           []scenario
	frozen                                              *frozenSnapshot
	automatic                                           *automaticPolicy
	bundleLimits                                        bundleLimits
	questionTimeout                                     time.Duration
	fileLimit                                           int
	timeout                                             time.Duration
	inputLimit, outputLimit, planRetries, repairRetries int
}

func (c *config) tiered() bool { return c.routeMatrix == tieredMatrix }
func (c *config) routed() bool { return c.subscriptionRoutes || c.tiered() }

func (c *config) roleNames() []string {
	if c.tiered() {
		return tieredRoles
	}
	return roles
}

func (c *config) enableDocs() {
	c.docs = true
	c.allowSingleWriter = true
	c.setDocDefaults()
}

func (c *config) setDocDefaults() {
	if c.docWaves == 0 {
		c.docWaves = 3
	}
	if c.docParallel == 0 {
		c.docParallel = 2
	}
}

func validPath(p string) bool {
	if !hasText(p) || !utf8.ValidString(p) || drivePrefix.MatchString(p) {
		return false
	}
	if strings.ContainsFunc(p, func(r rune) bool { return r == '\\' || r < 32 || r == 127 }) {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		switch projectpath.Fold(part) {
		case "", ".", "..", ".git":
			return false
		}
	}
	return true
}

func pathSet(paths []string) stringSet {
	found := stringSet{}
	for _, name := range paths {
		found[name] = true
	}
	return found
}

func directories(paths []string) stringSet {
	result := stringSet{}
	for _, name := range paths {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			result[parent] = true
		}
	}
	return result
}

func validatePaths(groups ...[]string) error {
	return validateScopePaths(true, groups...)
}

func validateScopePaths(requireWriters bool, groups ...[]string) error {
	paths := stringSet{}
	for _, group := range groups {
		if len(pathSet(group)) != len(group) {
			return errors.New("invalid or duplicate configured paths")
		}
		for _, p := range group {
			if !validPath(p) {
				return fmt.Errorf("invalid path: %s", pythonRepr(p))
			}
			paths[p] = true
		}
	}
	code, tests := pathSet(groups[1]), pathSet(groups[2])
	if requireWriters && (len(code) == 0 || len(tests) == 0) {
		return errors.New("write allowlists must be nonempty and disjoint")
	}
	for p := range code {
		if tests[p] {
			return errors.New("write allowlists must be nonempty and disjoint")
		}
	}
	parents := directories(slices.Collect(maps.Keys(paths)))
	for p := range parents {
		if paths[p] {
			return errors.New("a configured file is also a parent directory")
		}
		paths[p] = true
	}
	folded := stringSet{}
	for p := range paths {
		f := projectpath.Fold(p)
		if folded[f] {
			return errors.New("configured paths alias on a case-insensitive filesystem")
		}
		folded[f] = true
	}
	return nil
}

func optionalFields(value any, required, optional, label string) (object, error) {
	raw, ok := value.(object)
	if !ok {
		return nil, fmt.Errorf("invalid fields: %s", label)
	}
	base := merge(raw)
	for _, key := range strings.Fields(optional) {
		delete(base, key)
	}
	if _, err := fields(base, required, label); err != nil {
		return nil, err
	}
	return raw, nil
}

func loadConfig(path string) (*config, error) {
	return readProfile(path, false)
}

func readProfile(path string, preparing bool) (*config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	value, err := strictJSON(data)
	if err != nil {
		return nil, err
	}
	return parseProfile(value, preparing)
}

func parseConfig(value any) (*config, error) {
	return parseProfile(value, false)
}

func parseProfilePaths(raw object) ([]string, map[string][]string, error) {
	var input []string
	writes := map[string][]string{}
	if value, ok := raw["input_paths"]; ok {
		if input, ok = stringList(value); !ok {
			return nil, nil, errors.New("invalid or duplicate configured paths")
		}
	}
	if value, ok := raw["write_paths"]; ok {
		paths, err := fields(value, "code tests", "write_paths")
		if err != nil {
			return nil, nil, err
		}
		for _, role := range writers {
			if writes[role], ok = stringList(paths[role]); !ok {
				return nil, nil, errors.New("invalid or duplicate configured paths")
			}
		}
	}
	return input, writes, nil
}

func (c *config) parseRoute(value any, role string) (object, error) {
	selection, err := fields(value, "provider model thinking", role)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"provider", "model"} {
		if !modelName.MatchString(str(selection[key])) {
			return nil, fmt.Errorf("invalid %s.%s", role, key)
		}
	}
	levels := []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
	if c.tiered() && selection["provider"] == claudeProvider {
		if !slices.Contains(reviewers, role) {
			return nil, fmt.Errorf("claude-code requires a review role: %s", role)
		}
		levels = levels[2:] // CLI Claude Code принимает --effort от low до max.
	}
	if !slices.Contains(levels, str(selection["thinking"])) {
		return nil, fmt.Errorf("invalid %s.thinking", role)
	}
	return selection, nil
}

func parseProfile(value any, preparing bool) (*config, error) {
	required, optional := "roles checks timeout limits", "scenarios question_timeout automatic bundle_limits route_policy fallbacks format_correction allow_single_writer documentation"
	if preparing {
		optional += " input_paths write_paths"
	} else {
		required += " input_paths write_paths"
	}
	raw, err := optionalFields(value, required, optional, "config")
	if err != nil {
		return nil, err
	}
	c := &config{raw: raw, roles: map[string]object{}, writePaths: map[string][]string{}, formatCorrection: "advisor"}
	if value, found := raw["format_correction"]; found {
		c.formatCorrection = str(value)
		if !slices.Contains([]string{"advisor", "direct", "off"}, c.formatCorrection) {
			return nil, errors.New("invalid format_correction")
		}
	}
	if value, found := raw["allow_single_writer"]; found {
		var ok bool
		if c.allowSingleWriter, ok = value.(bool); !ok {
			return nil, errors.New("invalid allow_single_writer")
		}
	}
	c.setDocDefaults()
	if value, found := raw["documentation"]; found {
		options, err := optionalFields(value, "", "max_waves max_parallel_writers", "documentation")
		if err != nil {
			return nil, err
		}
		var ok bool
		if value, found := options["max_waves"]; found {
			if c.docWaves, ok = integer(value); !ok || c.docWaves < 2 || c.docWaves > 3 {
				return nil, errors.New("invalid documentation.max_waves")
			}
		}
		if value, found := options["max_parallel_writers"]; found {
			if c.docParallel, ok = integer(value); !ok || c.docParallel < 1 || c.docParallel > 5 {
				return nil, errors.New("invalid documentation.max_parallel_writers")
			}
		}
	}
	declared, _ := raw["roles"].(object)
	if _, ok := declared["extra_review"]; ok {
		c.routeMatrix = tieredMatrix
	}
	names := strings.Join(c.roleNames(), " ")
	rawRoles, err := fields(declared, names, "roles")
	if err != nil {
		return nil, err
	}
	for _, role := range c.roleNames() {
		selection, err := c.parseRoute(rawRoles[role], role)
		if err != nil {
			return nil, err
		}
		c.roles[role] = selection
	}
	if v, ok := raw["fallbacks"]; ok {
		if !c.tiered() {
			return nil, errors.New("fallbacks require extra_review")
		}
		fallbacks, err := optionalFields(v, "", names, "fallbacks")
		if err != nil {
			return nil, err
		}
		c.fallbacks = make(map[string]modelRoute)
		for role, value := range fallbacks {
			selection, err := c.parseRoute(value, role)
			if err != nil {
				return nil, err
			}
			c.fallbacks[role] = routeOf(selection)
		}
	}
	if c.tiered() {
		for _, role := range []string{"review", "extra_review"} {
			for _, other := range routeConflicts[role] {
				if selection := c.roles[other]; selection != nil && routeOf(c.roles[role]).physical() == routeOf(selection).physical() {
					return nil, fmt.Errorf("%s and %s must use different models", role, other)
				}
			}
		}
	}
	plan, reviewer := routeOf(c.roles["plan"]), routeOf(c.roles["plan_review"])
	if strings.EqualFold(plan.model, reviewer.model) || plan.physical() == reviewer.physical() {
		return nil, errors.New("plan and plan_review must use different models")
	}
	if policy, found := raw["route_policy"]; found {
		if c.tiered() {
			return nil, errors.New("subscription-v1 and subscription-v2 require mini_review")
		}
		if err := c.enableSubscriptionRoutes(policy); err != nil {
			return nil, err
		}
	}
	if !preparing {
		if c.inputPaths, c.writePaths, err = parseProfilePaths(raw); err != nil {
			return nil, err
		}
		if err = validatePaths(c.inputPaths, c.writePaths["code"], c.writePaths["tests"]); err != nil {
			return nil, err
		}
	}
	if c.checks, err = parseChecks(raw["checks"]); err != nil {
		return nil, err
	}
	if value, found := raw["scenarios"]; found {
		if c.scenarios, err = parseScenarios(value); err != nil {
			return nil, err
		}
	}
	if value, found := raw["question_timeout"]; found {
		n, ok := integer(value)
		if !ok || n < 1 || n > 3600 {
			return nil, errors.New("invalid question_timeout")
		}
		c.questionTimeout = time.Duration(n) * time.Second
	}
	n, ok := raw["timeout"].(json.Number)
	if !ok {
		return nil, errors.New("invalid timeout")
	}
	timeout, err := strconv.ParseFloat(string(n), 64)
	if err != nil || timeout <= 0 {
		return nil, errors.New("invalid timeout")
	}
	if ns := timeout * float64(time.Second); ns >= 1<<63 {
		c.timeout = time.Duration(1<<63 - 1)
	} else {
		c.timeout = time.Duration(ns)
	}
	limits, err := fields(raw["limits"], "files input_bytes output_bytes plan_retries repair_retries", "limits")
	if err != nil {
		return nil, err
	}
	for key, target := range map[string]*int{"files": &c.fileLimit, "input_bytes": &c.inputLimit, "output_bytes": &c.outputLimit, "plan_retries": &c.planRetries, "repair_retries": &c.repairRetries} {
		n, ok := integer(limits[key])
		min := 1
		if strings.HasSuffix(key, "_retries") {
			min = 0
		}
		if !ok || n < min {
			return nil, fmt.Errorf("invalid limit: %s", key)
		}
		*target = n
	}
	if configured, found := raw["automatic"]; found {
		if c.automatic, err = parseAutomatic(configured); err != nil {
			return nil, err
		}
	}
	limitsValue, configured := raw["bundle_limits"]
	if c.bundleLimits, err = parseBundleLimits(limitsValue, configured); err != nil {
		return nil, err
	}
	if !preparing && c.tooManyPaths() {
		return nil, errors.New("too many configured files")
	}
	return c, nil
}

func (c *config) tooManyPaths() bool {
	return len(pathSet(slices.Concat(c.inputPaths, c.writePaths["code"], c.writePaths["tests"]))) > c.fileLimit
}

func parseChecks(value any) ([]check, error) {
	rawChecks, ok := value.([]any)
	if !ok || len(rawChecks) == 0 {
		return nil, errors.New("at least one check argv is required")
	}
	checks := make([]check, 0, len(rawChecks))
	for _, value := range rawChecks {
		raw, err := optionalFields(value, "argv red_exit_codes", "probeArgv fixtureId probeExitCode old_code", "check")
		if err != nil {
			return nil, err
		}
		argv, ok := checkArgv(raw["argv"])
		if !ok {
			return nil, errors.New("invalid check argv")
		}
		red, ok := raw["red_exit_codes"].([]any)
		if !ok {
			return nil, errors.New("invalid RED exit codes")
		}
		entry := check{raw: raw, argv: argv, red: map[int]bool{}}
		for _, r := range red {
			code, ok := integer(r)
			if !ok || code < 1 || code > 255 || entry.red[code] {
				return nil, errors.New("invalid RED exit codes")
			}
			entry.red[code] = true
		}
		if path.Base(argv[0]) == "sdlc" && !entry.structural() {
			return nil, errors.New("invalid built-in check argv")
		}
		if value, found := raw["old_code"]; found {
			if entry.oldCode, ok = value.(bool); !ok || entry.oldCode && (entry.structural() || len(entry.red) == 0) {
				return nil, errors.New("old_code requires an external check with RED exit codes")
			}
		}
		_, hasArgv := raw["probeArgv"]
		_, hasFixture := raw["fixtureId"]
		_, hasExit := raw["probeExitCode"]
		if hasArgv || hasFixture || hasExit {
			probe, ok := checkArgv(raw["probeArgv"])
			exit, exitOK := integer(raw["probeExitCode"])
			if entry.structural() || !ok || path.Base(probe[0]) == "sdlc" || !hasText(raw["fixtureId"]) || !exitOK || exit < 0 || exit > 255 {
				return nil, errors.New("invalid check probe")
			}
			entry.probe = &checkProbe{argv: probe, fixture: str(raw["fixtureId"]), exitCode: exit}
		}
		checks = append(checks, entry)
	}
	return checks, nil
}

func checkArgv(value any) ([]string, bool) {
	argv, ok := stringList(value)
	return argv, ok && len(argv) > 0 && !slices.ContainsFunc(argv, func(s string) bool { return strings.ContainsRune(s, 0) })
}

var scenarioID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func parseScenarios(value any) ([]scenario, error) {
	entries, ok := value.([]any)
	if !ok {
		return nil, errors.New("invalid scenario catalog")
	}
	seen := stringSet{}
	var scenarios []scenario
	for _, value := range entries {
		raw, err := optionalFields(value, "id checks", "script marker", "scenario")
		if err != nil {
			return nil, err
		}
		for _, key := range []string{"script", "marker"} {
			if value, exists := raw[key]; exists && !hasText(value) {
				return nil, errors.New("invalid scenario selector")
			}
		}
		id := str(raw["id"])
		if !scenarioID.MatchString(id) || seen[id] {
			return nil, errors.New("invalid or duplicate scenario ID")
		}
		seen[id] = true
		checks, err := parseChecks(raw["checks"])
		if err != nil {
			return nil, err
		}
		scenarios = append(scenarios, scenario{id: id, script: str(raw["script"]), marker: str(raw["marker"]), checks: checks})
	}
	return scenarios, nil
}

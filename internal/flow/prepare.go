package flow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"sdlc-flow/internal/projectpath"
)

const selectionLimit = 1 << 20

var errPrivateInputLimit = errors.New("private input limit exceeded")

type pathSelection struct {
	input, code, tests []string
	scenario           string
}

func parseSelection(value any, receipt bool) (pathSelection, error) {
	var selection pathSelection
	raw, ok := value.(object)
	if !ok {
		return selection, errors.New("invalid selection")
	}
	if !receipt {
		if _, err := fields(raw, "input_paths write_paths scenario", "selection"); err != nil {
			return selection, err
		}
	}
	writes, err := fields(raw["write_paths"], "code tests", "write_paths")
	if err != nil {
		return selection, err
	}
	if selection.scenario, ok = raw["scenario"].(string); !ok {
		return selection, errors.New("invalid selected scenario")
	}
	if selection.input, ok = stringList(raw["input_paths"]); !ok {
		return selection, errors.New("invalid input list")
	}
	if selection.code, ok = stringList(writes["code"]); !ok {
		return selection, errors.New("invalid code list")
	}
	if selection.tests, ok = stringList(writes["tests"]); !ok {
		return selection, errors.New("invalid test list")
	}
	return selection, nil
}

func (c *config) catalog() []scenario {
	if len(c.scenarios) == 0 {
		return []scenario{{id: "default", checks: c.checks}}
	}
	return c.scenarios
}

func chooseScenario(t *headTree, manual string) (string, error) {
	catalog := t.w.config.catalog()
	if manual != "" {
		for _, entry := range catalog {
			if entry.id == manual {
				return manual, nil
			}
		}
		return "", nil
	}
	if len(t.w.config.scenarios) == 0 {
		return "default", nil
	}
	var pkg, agents []byte
	var err error
	if slices.ContainsFunc(catalog, func(s scenario) bool { return s.script != "" }) {
		if pkg, err = t.selectorData("package.json"); err != nil {
			return "", err
		}
	}
	if slices.ContainsFunc(catalog, func(s scenario) bool { return s.marker != "" }) {
		if agents, err = t.selectorData("AGENTS.md"); err != nil {
			return "", err
		}
	}
	value, _ := strictJSON(pkg)
	manifest, _ := value.(object)
	scripts, _ := manifest["scripts"].(object)
	matches := []string{}
	for _, entry := range catalog {
		if entry.script == "" && entry.marker == "" {
			continue
		}
		if _, exists := scripts[entry.script]; entry.script != "" && !exists {
			continue
		}
		if entry.marker == "" || bytes.Contains(agents, []byte(entry.marker)) {
			matches = append(matches, entry.id)
		}
	}
	if len(matches) != 1 {
		return "", nil
	}
	return matches[0], nil
}

func (t *headTree) selectorData(name string) ([]byte, error) {
	if t.folder != nil && !t.folderPath(name) {
		// Если корень проекта не входит в roots, читаем файлы для выбора сценария только локально.
		// Не добавляем их в индекс discovery и не расширяем список путей для чтения и записи
		p := t.w.config.automatic
		if (name != "package.json" && name != "AGENTS.md") || !automaticPath(name, p, t.w.config.docs) || !safeAutomaticText([]byte(name), p) {
			return nil, nil
		}
		local, folder := *t, *t.folder
		folder.files, folder.scope = map[string]os.FileInfo{}, stringSet{name: true}
		local.folder = &folder
		if err := local.indexFolder([]string{name}); err != nil {
			return nil, err
		}
		t = &local
	}
	entry, err := t.lookup(name)
	if errors.Is(err, errSnapshotPaths) {
		return nil, nil
	}
	if err != nil || !entry.regular() {
		return nil, err
	}
	file, err := t.readBlob(entry, min(t.w.config.inputLimit, t.w.config.outputLimit, selectionLimit))
	if errors.Is(err, errSnapshotLimit) || errors.Is(err, errSnapshotPaths) || !utf8.Valid(file.data) {
		return nil, nil
	}
	return file.data, err
}

func (entry check) documentation() bool {
	return slices.Equal(entry.argv, []string{"sdlc", "docs"})
}

// Вопрос можно восстановить до preflight. Проверки профиля в этот момент еще нужны без изменений
func (c *config) candidateChecks() []check {
	if !c.docs || slices.ContainsFunc(c.checks, check.documentation) {
		return c.checks
	}
	argv := []string{"sdlc", "docs"}
	return append(slices.Clip(c.checks), check{argv: argv, red: map[int]bool{1: true},
		raw: object{"argv": argv, "red_exit_codes": []any{1}}})
}

func (c *config) applySelection(s pathSelection) {
	catalog := c.catalog()
	for _, entry := range catalog {
		if entry.id == s.scenario {
			c.checks = entry.checks
			break
		}
	}
	c.checks = c.candidateChecks()
	for _, paths := range [][]string{s.input, s.code, s.tests} {
		slices.Sort(paths)
	}
	c.inputPaths = s.input
	c.writePaths = map[string][]string{"code": s.code, "tests": s.tests}
	checks := make([]object, 0, len(c.checks))
	for _, entry := range c.checks {
		checks = append(checks, entry.raw)
	}
	c.raw = merge(c.raw, object{"input_paths": s.input, "write_paths": s.writes(), "checks": checks})
}

func (s pathSelection) writes() object { return object{"code": s.code, "tests": s.tests} }

func validWriterCounts(code, tests int, allowSingle bool) bool {
	return code > 0 && tests > 0 || allowSingle && code+tests > 0
}

func prepareReceipt(t *headTree, s pathSelection) (object, sourceFiles, error) {
	c := t.w.config
	ids := make([]string, 0, len(c.catalog()))
	for _, entry := range c.catalog() {
		ids = append(ids, entry.id)
	}
	slices.Sort(ids)
	c.applySelection(s)
	receipt := object{"version": 1, "head": t.head, "scenario": s.scenario, "scenarios": ids,
		"input_paths": s.input, "write_paths": s.writes(), "new_paths": []string{}, "input_bytes": 0, "ready": false, "issue": ""}
	if c.tooManyPaths() {
		receipt["issue"] = "limit"
		return receipt, nil, nil
	}
	if err := validateScopePaths(false, s.input, s.code, s.tests); err != nil {
		receipt["issue"] = "paths"
		return receipt, nil, nil
	}
	files, err := t.snapshot()
	switch {
	case errors.Is(err, errSnapshotPaths):
		receipt["issue"] = "paths"
	case errors.Is(err, errSnapshotLimit):
		receipt["issue"] = "limit"
	case err != nil:
		return nil, nil, err
	default:
		var newPaths []string
		for _, name := range slices.Concat(s.code, s.tests) {
			if _, exists := files[name]; !exists {
				newPaths = append(newPaths, name)
			}
		}
		slices.Sort(newPaths)
		inputBytes := 0
		for _, file := range files {
			inputBytes += len(file.data)
		}
		receipt["new_paths"], receipt["input_bytes"] = newPaths, inputBytes
		switch {
		case !validWriterCounts(len(s.code), len(s.tests), t.w.autoTree == t && c.allowSingleWriter):
			receipt["issue"] = "paths"
		case s.scenario == "":
			receipt["issue"] = "scenario"
		}
	}
	return receipt, files, nil
}

var taskPath = regexp.MustCompile(`^[\pL\pN_.@/-]+$`)
var relativeImport = regexp.MustCompile(`\b(?:from\s+|import\s+|(?:import|require)\s*\(\s*)["'](\.{1,2}/[^"'\r\n]+)["']`)
var pythonRelativeImport = regexp.MustCompile(`(?m)^\s*from\s+(\.+)([a-zA-Z_]\w*(?:\.\w+)*)\s+import\b`)

func testFile(name string) bool {
	file := path.Base(name)
	stem := strings.TrimSuffix(file, path.Ext(file))
	return strings.HasPrefix(stem, "test_") || strings.HasSuffix(stem, "_test") ||
		strings.HasSuffix(stem, ".test") || strings.HasSuffix(stem, ".spec") || strings.Contains("/"+name+"/", "/__tests__/")
}

func taskSeparator(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune("()[]{}<>,;!?", r)
}

func taskName(token string) string {
	name := strings.TrimLeft(token, "`\"'")
	name = strings.TrimRight(name, "`\"':.、。")
	return strings.TrimPrefix(name, "./")
}

func suggestPaths(t *headTree, task string) (pathSelection, bool, error) {
	var s pathSelection
	inputs, codes, tests := stringSet{}, stringSet{}, stringSet{}
	ambiguous := false
	for _, token := range strings.FieldsFunc(task, taskSeparator) {
		name := taskName(token)
		qualified := strings.Contains(name, "/") || strings.Contains(token, "`")
		if !taskPath.MatchString(name) || !validPath(name) || (!qualified && path.Ext(name) == "") {
			continue
		}
		entry, err := t.lookup(name)
		if errors.Is(err, errSnapshotPaths) {
			ambiguous = true
			continue
		}
		if err != nil {
			return s, false, err
		}
		switch {
		case entry.regular():
			inputs[name] = true
		case entry.mode != "":
			ambiguous = true
			continue
		case !qualified && !testFile(name):
			continue
		}
		if testFile(name) {
			tests[name] = true
		} else {
			codes[name] = true
		}
	}
	if len(codes)+len(tests) <= t.w.config.fileLimit {
		findTests := len(tests) == 0
		remaining := t.w.config.inputLimit
		targets := slices.Concat(slices.Sorted(maps.Keys(codes)), slices.Sorted(maps.Keys(tests)))
		for _, name := range targets {
			if findTests && codes[name] {
				near, err := t.neighborTests(name)
				if err != nil {
					return s, false, err
				}
				ambiguous = ambiguous || len(near) > 1
				for _, test := range near {
					inputs[test], tests[test] = true, true
				}
			}
			if !inputs[name] {
				continue
			}
			entry, err := t.lookup(name)
			if err != nil {
				return s, false, err
			}
			file, err := t.readBlob(entry, min(remaining, t.w.config.outputLimit))
			if errors.Is(err, errSnapshotLimit) {
				break
			}
			if err != nil {
				return s, false, err
			}
			remaining -= len(file.data)
			imports, err := t.localImports(name, file.data)
			if err != nil {
				return s, false, err
			}
			for _, dep := range imports {
				inputs[dep] = true
			}
		}
	}
	s.input, s.code, s.tests = slices.Sorted(maps.Keys(inputs)), slices.Sorted(maps.Keys(codes)), slices.Sorted(maps.Keys(tests))
	return s, ambiguous, nil
}

func (t *headTree) existingHints(names []string) ([]string, error) {
	var found []string
	for _, name := range names {
		if !validPath(name) || slices.Contains(found, name) {
			continue
		}
		entry, err := t.lookup(name)
		if errors.Is(err, errSnapshotPaths) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if entry.regular() {
			found = append(found, name)
		}
	}
	return found, nil
}

func (t *headTree) neighborTests(target string) ([]string, error) {
	return t.existingHints(neighborTestPaths(target))
}

func neighborTestPaths(target string) []string {
	dir := path.Dir(target)
	ext := path.Ext(target)
	stem := strings.TrimSuffix(path.Base(target), ext)
	variants := []string{stem + "_test" + ext, "test_" + stem + ext, stem + ".test" + ext, stem + ".spec" + ext}
	var options []string
	for _, folder := range []string{dir, path.Join(dir, "__tests__"), path.Join(dir, "tests"), path.Join("tests", dir), "tests"} {
		for _, name := range variants {
			options = append(options, path.Join(folder, name))
		}
	}
	options = append(options, path.Join(dir, "__tests__", path.Base(target)))
	return options
}

func (t *headTree) localImports(name string, data []byte) ([]string, error) {
	return localImportPaths(name, data, t.existingHints)
}

func localImportPaths(name string, data []byte, existing func([]string) ([]string, error)) ([]string, error) {
	dir, ext := path.Dir(name), path.Ext(name)
	var imports []string
	for _, match := range relativeImport.FindAllSubmatch(data, -1) {
		base := path.Join(dir, string(match[1]))
		found, err := existing([]string{base, base + ext, path.Join(base, "index"+ext)})
		if err != nil {
			return nil, err
		}
		if len(found) == 1 {
			imports = append(imports, found[0])
		}
	}
	if ext == ".py" {
		for _, match := range pythonRelativeImport.FindAllSubmatch(data, -1) {
			dots, module := len(match[1]), strings.ReplaceAll(string(match[2]), ".", "/")
			base := path.Join(dir, strings.Repeat("../", dots-1), module)
			found, err := existing([]string{base + ext, path.Join(base, "__init__.py")})
			if err != nil {
				return nil, err
			}
			if len(found) == 1 {
				imports = append(imports, found[0])
			}
		}
	}
	return imports, nil
}

func privateInput(name, repo string) (string, *runDirectory, error) {
	absoluteName, err := absolute(name)
	if err != nil || absoluteName == "/" || slices.Contains(strings.Split(absoluteName, "/"), "..") {
		return "", nil, errors.New("invalid private input path")
	}
	parent := filepath.Dir(absoluteName)
	if parent, err = filepath.EvalSymlinks(parent); err != nil {
		return "", nil, err
	}
	name = filepath.Join(parent, filepath.Base(absoluteName))
	if repo != "" && projectpath.UnderFold(name, repo) {
		return "", nil, errors.New("private input must be outside the source repository")
	}
	fd, err := openPrivate(parent)
	if err != nil {
		return "", nil, err
	}
	return name, &runDirectory{dir: fd}, nil
}

func readPrivateInput(rawPath, repo string, limit int) (string, []byte, error) {
	name, dir, err := privateInput(rawPath, repo)
	if err != nil {
		return "", nil, err
	}
	defer dir.dir.Close()
	f, err := dir.file(filepath.Base(name), os.O_RDONLY)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode().Perm() != 0600 {
		return "", nil, errors.New("input must be a private regular file")
	}
	data, err := readLimited(f, limit, "private input")
	if len(data) > limit {
		return name, nil, errPrivateInputLimit
	}
	return name, data, err
}

func preparationConfig(raw, repo string) (string, *config, error) {
	name, err := absolute(raw)
	if err != nil {
		return "", nil, err
	}
	name, err = filepath.EvalSymlinks(name)
	if err != nil || projectpath.UnderFold(name, repo) {
		return "", nil, errors.New("invalid global profile path")
	}
	c, err := readProfile(name, true)
	return name, c, err
}

func preparationBundle(ctx context.Context, args cliArgs, repo string, config *config) (string, *inputBundle, error) {
	path, exists := args.values["bundle"]
	if !exists {
		return "", nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, config.timeout)
	defer cancel()
	limits := config.bundleLimits
	limits.decodedBytes = min(limits.decodedBytes, config.inputLimit)
	name, bundle, err := loadBundleFor(ctx, path, repo, limits)
	if err != nil {
		return "", nil, err
	}
	if bundle.Text != "" {
		return "", nil, errors.New("start bundle must use the task file")
	}
	size := len(jsonBytes(bundle.Files))
	for _, image := range bundle.Images {
		size += len(image)
	}
	if size > config.inputLimit {
		return "", nil, errors.New("bundle exceeds profile input limit")
	}
	return name, bundle, nil
}

func prepareCLI(ctx context.Context, args cliArgs) error {
	if linuxPatchOnly {
		return errors.New(linuxStartOnly)
	}
	repo, err := canonicalRepo(args.values["repo"])
	if err != nil {
		return err
	}
	prepared, dir, err := privateInput(args.values["prepared"], repo)
	if err != nil {
		return err
	}
	defer dir.dir.Close()
	if exists, err := dir.exists(filepath.Base(prepared)); err != nil || exists {
		return errors.New("prepared file must be new")
	}
	_, config, err := preparationConfig(args.values["config"], repo)
	if err != nil {
		return err
	}
	_, task, err := readPrivateInput(args.values["task"], repo, config.inputLimit)
	taskTooLarge := errors.Is(err, errPrivateInputLimit)
	if !taskTooLarge {
		if err != nil {
			return err
		}
		if err = validateTask(task); err != nil {
			return err
		}
	}
	parent := filepath.Dir(prepared)
	w := &workflow{ctx: ctx, repo: repo, config: config, task: string(task), piDir: filepath.Join(parent, "pi")}
	head, err := w.sourceHead(false)
	if err != nil {
		return err
	}
	tree := w.openHeadTree(head.(string))
	_, bundle, bundleErr := preparationBundle(ctx, args, repo, config)
	var selection pathSelection
	ambiguous := false
	if input, ok := args.values["selection"]; ok {
		_, selectionBytes, err := readPrivateInput(input, repo, selectionLimit)
		if err != nil {
			return err
		}
		value, err := strictJSON(selectionBytes)
		if err != nil {
			return err
		}
		if selection, err = parseSelection(value, false); err != nil {
			return err
		}
		writes := slices.Concat(selection.code, selection.tests)
		if len(pathSet(slices.Concat(selection.input, writes))) <= config.fileLimit {
			existing, err := tree.existingHints(writes)
			if err != nil {
				return err
			}
			inputs := pathSet(selection.input)
			for _, name := range existing {
				if !inputs[name] {
					selection.input = append(selection.input, name)
				}
			}
		}
	} else if !args.auto && !taskTooLarge && bundleErr == nil {
		selection, ambiguous, err = suggestPaths(tree, string(task))
		if err != nil {
			return err
		}
	}
	if selection.scenario, err = chooseScenario(tree, selection.scenario); err != nil {
		return err
	}
	var receipt object
	var files sourceFiles
	if args.auto {
		w.autoTree = tree
		receipt, err = w.automaticReceipt(tree, selection.scenario)
	} else {
		receipt, files, err = prepareReceipt(tree, selection)
	}
	if err != nil {
		return err
	}
	switch {
	case bundleErr != nil:
		receipt["issue"] = "bundle"
		if args.auto {
			maps.Copy(receipt, bundleIssue(bundleErr))
		}
	case taskTooLarge:
		receipt["issue"] = "limit"
	case ambiguous && receipt["issue"] != "limit":
		receipt["issue"] = "paths"
	}
	if receipt["issue"] == "" {
		issue, err := w.preflightChecks(parent)
		if err != nil {
			return err
		}
		receipt["issue"] = issue
		if issue == "" {
			fits, err := w.firstInputFits(tree.head, files, task, bundle)
			if err != nil {
				return err
			}
			if !fits {
				receipt["issue"] = "limit"
			}
		}
	}
	if receipt["issue"] == "" {
		receipt["ready"] = true
		packageBytes := jsonLine(object{"repo": repo, "auto": args.auto, "receipt": receipt})
		if err = dir.writeNew(filepath.Base(prepared), 0600, packageBytes); err != nil {
			return err
		}
		if err = dir.sync(); err != nil {
			return err
		}
	}
	_, err = os.Stdout.Write(jsonLine(receipt))
	return err
}

func autoRefusal(out string, parent *os.File, issue string, details object) error {
	fd, err := createRunOut(out, parent)
	if err != nil {
		return err
	}
	defer fd.Close()
	d := runDirectory{dir: fd}
	if err = d.replace("input-error.json", merge(object{"issue": issue}, details)); err != nil {
		return err
	}
	return fmt.Errorf("automatic preparation refused: %s", issue)
}

func (w *workflow) automaticReceipt(tree *headTree, scenario string) (object, error) {
	c := w.config
	if c.automatic == nil {
		p := defaultAutomatic()
		c.automatic = &p
	}
	if len(c.automatic.roots) == 0 {
		scope := configuredDiscoveryScope(c)
		if !validWriterCounts(len(scope.code), len(scope.tests), c.allowSingleWriter) {
			return nil, errors.New("automatic scope requires roots or configured paths")
		}
	}
	ids := []string{}
	for _, option := range c.catalog() {
		ids = append(ids, option.id)
		if option.id == scenario {
			c.checks = option.checks
		}
	}
	issue := ""
	if scenario == "" {
		issue = "scenario"
	}
	return object{"version": 1, "head": tree.head, "scenario": scenario, "scenarios": ids, "input_paths": []string{}, "write_paths": object{"code": []string{}, "tests": []string{}}, "new_paths": []string{}, "input_bytes": 0, "ready": false, "issue": issue}, nil
}

func (w *workflow) loadPreparation(args cliArgs) error {
	_, data, err := readPrivateInput(args.values["prepared"], w.repo, 4*selectionLimit)
	if err != nil {
		return err
	}
	value, err := strictJSON(data)
	if err != nil {
		return err
	}
	pkg, err := fields(value, "repo auto receipt", "preparation")
	if err != nil || pkg["repo"] != w.repo {
		return errors.New("invalid preparation")
	}
	selection, err := parseSelection(pkg["receipt"], true)
	if err != nil {
		return err
	}
	_, w.bundle, err = preparationBundle(w.ctx, args, w.repo, w.config)
	if err != nil {
		return errors.New("prepared bundle refused")
	}
	head, err := w.sourceHead(false)
	if err != nil {
		return err
	}
	tree := w.openHeadTree(head.(string))
	receipt := pkg["receipt"].(object)
	if receipt["head"] != head || receipt["ready"] != true || selection.scenario == "" {
		return errors.New("preparation unavailable for this HEAD")
	}
	if pkg["auto"] == true {
		scenario, err := chooseScenario(tree, "")
		if err != nil || scenario != selection.scenario {
			return errors.New("automatic scenario unavailable")
		}
		if _, err = w.automaticReceipt(tree, scenario); err != nil {
			return err
		}
		w.autoTree = tree
		w.scenario = scenario
		return nil
	}
	if pkg["auto"] != false {
		return errors.New("invalid preparation mode")
	}
	if selected, err := chooseScenario(tree, selection.scenario); err != nil || selected != selection.scenario {
		return errors.New("selected scenario unavailable")
	}
	checked, files, err := prepareReceipt(tree, selection)
	if err != nil {
		return err
	}
	if checked["issue"] != "" {
		return fmt.Errorf("prepared paths failed validation: %s", checked["issue"])
	}
	w.config.frozen = &frozenSnapshot{head: head, files: files}
	return nil
}

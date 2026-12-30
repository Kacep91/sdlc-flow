package flow

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"sdlc-flow/internal/markdown"
	"sdlc-flow/internal/projectpath"
)

type automaticPolicy struct {
	roots, exclude                                       []string
	aliases                                              object
	secret                                               []*regexp.Regexp
	index, candidates, fileBytes, searchBytes, timeoutMS int
	maxRequests                                          int
}

func defaultAutomatic() automaticPolicy {
	return automaticPolicy{index: 20000, candidates: 64, fileBytes: 96 << 10, searchBytes: 2 << 20, timeoutMS: 15000, maxRequests: discoveryRequests}
}

func parseAutomatic(value any) (*automaticPolicy, error) {
	raw, err := optionalFields(value, "roots", "exclude aliases secret_patterns max_index max_candidates max_file_bytes max_search_bytes timeout_ms max_requests", "automatic")
	if err != nil {
		return nil, err
	}
	policy := defaultAutomatic()
	var ok bool
	if policy.roots, ok = stringList(raw["roots"]); !ok || len(policy.roots) == 0 || len(policy.roots) > 64 {
		return nil, errors.New("invalid automatic roots")
	}
	for _, name := range policy.roots {
		if name != "." && !validPath(name) {
			return nil, errors.New("invalid automatic root")
		}
	}
	if value, exists := raw["exclude"]; exists {
		if policy.exclude, ok = stringList(value); !ok || len(policy.exclude) > 256 || slices.ContainsFunc(policy.exclude, func(name string) bool { return !validPath(name) }) {
			return nil, errors.New("invalid automatic exclusions")
		}
	}
	if value, exists := raw["aliases"]; exists {
		aliases, ok := value.(object)
		if !ok || len(aliases) > 128 {
			return nil, errors.New("invalid automatic aliases")
		}
		policy.aliases = aliases
		for key, value := range aliases {
			alias := searchWords(key)
			values, ok := stringList(value)
			if !ok || len(alias) != 1 || len(values) == 0 || len(values) > 12 {
				return nil, errors.New("invalid automatic alias")
			}
			for _, value := range values {
				words := searchWords(value)
				if len(words) == 0 || len(words) > 4 {
					return nil, errors.New("invalid automatic alias target")
				}
			}
		}
	}
	if value, exists := raw["secret_patterns"]; exists {
		patterns, ok := stringList(value)
		if !ok || len(patterns) > 32 {
			return nil, errors.New("invalid automatic secret patterns")
		}
		for _, pattern := range patterns {
			rule, err := regexp.Compile(pattern)
			if err != nil || len(pattern) > 256 {
				return nil, errors.New("invalid automatic secret pattern")
			}
			policy.secret = append(policy.secret, rule)
		}
	}
	if value, exists := raw["max_requests"]; exists {
		if policy.maxRequests, ok = integer(value); !ok || policy.maxRequests < 0 || policy.maxRequests > discoveryRequests {
			return nil, errors.New("invalid automatic max_requests")
		}
	}
	for _, limit := range []struct {
		name   string
		target *int
		max    int
	}{
		{"max_index", &policy.index, 50000}, {"max_candidates", &policy.candidates, 256},
		{"max_file_bytes", &policy.fileBytes, 1 << 20}, {"max_search_bytes", &policy.searchBytes, 8 << 20}, {"timeout_ms", &policy.timeoutMS, 60000},
	} {
		if value, exists := raw[limit.name]; exists {
			n, ok := integer(value)
			if !ok || n < 1 || n > limit.max {
				return nil, errors.New("invalid automatic limit")
			}
			*limit.target = n
		}
	}
	return &policy, nil
}

var sensitiveText = regexp.MustCompile(`(?i)-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(?:AKIA|ASIA)[A-Z0-9]{16}\b|\b(?:ghp_|github_pat_|sk_live_)[a-zA-Z0-9_]{12,}|(?:api[_-]?key|secret[_-]?key|password|access[_-]?token)\b["']?\s*[:=]\s*(?:"(?:[^"\\\r\n]|\\[^\r\n]){16,}"|'(?:[^'\\\r\n]|\\[^\r\n]){16,}'|["']?[a-zA-Z0-9./_+@-]{16,})`)
var automaticSkipDirs = pathSet(strings.Fields(".git .hg .svn .pi .bb .ssh .aws .config .github .gitlab .circleci .terraform .devcontainer node_modules vendor dist build coverage __pycache__ target generated .next .cache .venv .idea .vscode"))
var automaticSkipNames = pathSet(strings.Fields("package-lock.json npm-shrinkwrap.json yarn.lock pnpm-lock.yaml cargo.lock composer.lock id_rsa id_ed25519 .npmrc .netrc .pypirc .git-credentials credentials secrets"))

func automaticPath(name string, policy *automaticPolicy, docs bool) bool {
	if !validPath(name) || docs && strings.ContainsFunc(name, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) {
		return false
	}
	key := projectpath.Fold(name)
	for _, prefix := range policy.exclude {
		prefix = projectpath.Fold(prefix)
		if key == prefix || strings.HasPrefix(key, prefix+"/") {
			return false
		}
	}
	for i, part := range strings.Split(key, "/") {
		if docs && strings.HasPrefix(part, ".") && (i != 0 || !strings.HasPrefix(name, ".memory-bank/") || !markdown.IsPage(name)) {
			return false
		}
		if automaticSkipDirs[part] || automaticSkipNames[part] || part == ".env" || strings.HasPrefix(part, ".env.") {
			return false
		}
	}
	base := path.Base(key)
	for _, suffix := range []string{".pem", ".key", ".p12", ".pfx", ".der", ".jks", ".kdbx", ".map", ".min.js", ".min.css", ".generated.ts", ".gen.go"} {
		if strings.HasSuffix(base, suffix) {
			return false
		}
	}
	return !strings.HasPrefix(base, "credentials.") && !strings.HasPrefix(base, "secrets.")
}

func safeAutomaticText(data []byte, policy *automaticPolicy) bool {
	return textBytes(data) && !containsSecret(data, policy)
}

func containsSecret(data []byte, policy *automaticPolicy) bool {
	return sensitiveText.Match(data) || slices.ContainsFunc(policy.secret, func(rule *regexp.Regexp) bool { return rule.Match(data) })
}

func automaticFilesSafe(c *config, files sourceFiles) bool {
	policy := c.automatic
	if policy == nil {
		defaults := defaultAutomatic()
		policy = &defaults
	}
	for _, file := range files {
		if len(file.data) > policy.fileBytes || !safeAutomaticText(file.data, policy) {
			return false
		}
	}
	return true
}

func searchWords(value string) []string {
	var name strings.Builder
	var previous rune
	for _, r := range value {
		if unicode.IsLower(previous) && unicode.IsUpper(r) {
			name.WriteByte(' ')
		}
		name.WriteRune(r)
		previous = r
	}
	var norm strings.Builder
	for _, r := range projectpath.Fold(name.String()) {
		if !unicode.Is(unicode.Mn, r) {
			norm.WriteRune(r)
		}
	}
	return strings.FieldsFunc(norm.String(), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

type discoveryEntry struct {
	path, oid string
	size      int
}

type discoveryScope struct {
	reads, code, tests stringSet
}

func configuredDiscoveryScope(c *config) discoveryScope {
	input, _ := stringList(c.raw["input_paths"])
	writes, _ := c.raw["write_paths"].(object)
	code, _ := stringList(writes["code"])
	tests, _ := stringList(writes["tests"])
	return discoveryScope{pathSet(slices.Concat(input, code, tests)), pathSet(code), pathSet(tests)}
}

func discoveryIndex(t *headTree, policy *automaticPolicy, scope discoveryScope) ([]discoveryEntry, error) {
	if t.folder != nil {
		entries := make([]discoveryEntry, 0, len(t.folder.files))
		for _, name := range slices.Sorted(maps.Keys(t.folder.files)) {
			entries = append(entries, discoveryEntry{path: name, size: int(t.folder.files[name].Size())})
		}
		return entries, nil
	}
	if len(policy.roots) == 0 {
		if len(scope.reads) > policy.index {
			return nil, errSnapshotLimit
		}
		entries := make([]discoveryEntry, 0, len(scope.reads))
		for _, name := range slices.Sorted(maps.Keys(scope.reads)) {
			if automaticPath(name, policy, t.w.config.docs) {
				entries = append(entries, discoveryEntry{path: name, size: -1})
			}
		}
		return entries, nil
	}
	args := []string{"ls-tree", "-r", "-z", "-l", "--full-tree", t.head}
	if !slices.Contains(policy.roots, ".") {
		args = append(append(args, "--"), policy.roots...)
	}
	result, err := runProcess(t.w.ctx, gitArgs(args...), t.w.repo, t.w.config.timeout, min(policy.index*512, 16<<20), nil, gitEnv(t.w.repo), false)
	if err != nil || result.code != 0 {
		return nil, errSnapshotLimit
	}
	var entries []discoveryEntry
	visited := 0
	for record := range bytes.SplitSeq(result.stdout, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		info, name, ok := bytes.Cut(record, []byte{'\t'})
		meta := bytes.Fields(info)
		if !ok || len(meta) != 4 {
			return nil, errors.New("invalid search index")
		}
		file := string(name)
		if !automaticPath(file, policy, t.w.config.docs) || (string(meta[0]) != "100644" && string(meta[0]) != "100755") {
			continue
		}
		visited++
		if visited > policy.index {
			return nil, errSnapshotLimit
		}
		size, err := strconv.Atoi(string(meta[3]))
		oid := string(meta[2])
		if err != nil || size < 0 || !headID.MatchString(oid) {
			return nil, errors.New("invalid search index blob")
		}
		entries = append(entries, discoveryEntry{file, oid, size})
	}
	return entries, nil
}

func readSearchBatch(t *headTree, batch []discoveryEntry, size int) ([][]byte, error) {
	if t.folder != nil {
		files := make([][]byte, 0, len(batch))
		for _, entry := range batch {
			file, err := t.readFolderFile(entry.path, entry.size)
			if err != nil {
				return nil, err
			}
			files = append(files, file.data)
		}
		return files, nil
	}
	var input strings.Builder
	for _, entry := range batch {
		input.WriteString(entry.oid)
		input.WriteByte('\n')
	}
	result, err := runProcess(t.w.ctx, gitArgs("cat-file", "--batch"), t.w.repo, t.w.config.timeout, size+len(batch)*128,
		[]byte(input.String()), gitEnv(t.w.repo), false)
	if err != nil || result.code != 0 {
		return nil, errors.New("cannot read permitted search blobs")
	}
	data := result.stdout
	files := make([][]byte, 0, len(batch))
	for _, entry := range batch {
		header, rest, ok := bytes.Cut(data, []byte{'\n'})
		if !ok || string(header) != entry.oid+" blob "+strconv.Itoa(entry.size) || len(rest) <= entry.size || rest[entry.size] != '\n' {
			return nil, errors.New("invalid search blob frame")
		}
		files = append(files, rest[:entry.size])
		data = rest[entry.size+1:]
	}
	if len(data) != 0 {
		return nil, errors.New("unexpected search blob bytes")
	}
	return files, nil
}

func withinAutomaticRoots(name string, policy *automaticPolicy) bool {
	return slices.ContainsFunc(policy.roots, func(root string) bool {
		return root == "." || name == root || strings.HasPrefix(name, root+"/")
	})
}

func parseDiscovery(raw object) (string, any, error) {
	keys := map[string]string{"search": "queries", "read": "paths", "ok": "findings read code tests"}[str(raw["status"])]
	if keys == "" {
		return "", nil, errors.New("invalid explorer action")
	}
	if _, err := fields(raw, "status "+keys, "explorer"); err != nil {
		return "", nil, err
	}
	out := object{"action": raw["status"]}
	for _, key := range strings.Fields(keys) {
		list, ok := stringList(raw[key])
		optional := key == "read" || key == "code" || key == "tests"
		if !ok || len(list) == 0 && !optional || len(pathSet(list)) != len(list) {
			return "", nil, errors.New("invalid explorer list")
		}
		if key == "queries" && (len(list) > 8 || slices.ContainsFunc(list, func(q string) bool { return len(q) > 160 })) {
			return "", nil, errors.New("invalid search")
		}
		out[key] = list
	}
	if raw["status"] == "ok" && len(out["code"].([]string))+len(out["tests"].([]string)) == 0 {
		return "", nil, errors.New("empty explorer write scope")
	}
	return "ok", out, nil
}

const discoveryRequests = 6

var documentationIndexes = []string{"docs/index.md", "ai-docs/index.md", ".memory-bank/index.md"}

func (t *headTree) newDiscoveryWrites(scope discoveryScope, allowed stringSet) ([]string, error) {
	c := t.w.config
	if t.folder != nil || c.docs || t.w.bundle != nil {
		return nil, nil
	}
	p := c.automatic
	if len(scope.code)+len(scope.tests) > p.index {
		return nil, errSnapshotLimit
	}
	var missing []string
	for _, group := range []stringSet{scope.code, scope.tests} {
		for name := range group {
			if allowed[name] || !automaticPath(name, p, false) || !safeAutomaticText([]byte(name), p) ||
				len(p.roots) > 0 && !withinAutomaticRoots(name, p) ||
				slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool { return strings.HasPrefix(part, ".") }) {
				continue
			}
			// Путь вне списка чтения не обязательно новый: это может быть ссылка или большой файл
			entry, err := t.lookup(name)
			if errors.Is(err, errSnapshotPaths) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if entry.mode == "" {
				missing = append(missing, name)
			}
		}
	}
	slices.Sort(missing)
	return missing, nil
}

func (w *workflow) firstDiscoveryPack() (object, []discoveryEntry, error) {
	t, c := w.autoTree, w.config
	p := c.automatic
	scope := configuredDiscoveryScope(c)
	budget := time.Duration(p.timeoutMS) * time.Millisecond
	ctx, cancel := context.WithTimeout(w.ctx, budget)
	defer cancel()
	local := *w
	local.ctx = ctx
	treeCopy := *t
	treeCopy.w = &local
	tree := &treeCopy
	entries, err := discoveryIndex(tree, p, scope)
	if err != nil {
		return nil, nil, err
	}
	allowed := stringSet{}
	w.available = allowed
	if c.docs {
		w.docTargets = stringSet{}
	}
	mentioned := stringSet{}
	for _, token := range strings.FieldsFunc(w.task, taskSeparator) {
		mentioned[taskName(token)] = true
	}
	hints, other := []string{}, []string{}
	for _, entry := range entries {
		if !c.docs && entry.size > p.fileBytes {
			continue
		}
		if len(p.roots) > 0 && !withinAutomaticRoots(entry.path, p) || !safeAutomaticText([]byte(entry.path), p) {
			continue
		}
		if c.docs && c.raw["input_paths"] != nil && !scope.reads[entry.path] {
			continue
		}
		// Профиль может разрешить создать файл, которого еще нет в снимке
		if entry.size < 0 {
			file, err := tree.lookup(entry.path)
			if err != nil {
				return nil, nil, err
			}
			if !file.regular() {
				continue
			}
		}
		if c.docs {
			w.docTargets[entry.path] = true
			if entry.size > p.fileBytes {
				continue
			}
		}
		allowed[entry.path] = true
		if mentioned[entry.path] || mentioned[path.Base(entry.path)] {
			hints = append(hints, entry.path)
		} else if len(other) < p.candidates && (!c.docs || !slices.Contains(documentationIndexes, entry.path)) {
			other = append(other, entry.path)
		}
	}
	if c.docs {
		for _, name := range documentationIndexes {
			if allowed[name] && !slices.Contains(hints, name) {
				hints = append(hints, name)
			}
		}
	}
	hints = append(hints, other...)
	hints = hints[:min(len(hints), p.candidates)]
	pack := object{"path_hints": hints, "all_hints_shown": len(hints) == len(allowed), "checks": checkCommands(c), "file_limit": c.fileLimit, "aliases": p.aliases}
	if c.docs && c.raw["write_paths"] != nil {
		pages := []string{}
		for name := range scope.code {
			if markdown.Writable(name) && automaticPath(name, p, true) && safeAutomaticText([]byte(name), p) &&
				(len(p.roots) == 0 || withinAutomaticRoots(name, p)) && (!w.docTargets[name] || allowed[name]) {
				pages = append(pages, name)
			}
		}
		slices.Sort(pages)
		pack["write_paths"] = object{"code": pages, "tests": []string{}}
	} else if len(p.roots) == 0 {
		pack["write_paths"] = c.raw["write_paths"]
	}
	if len(p.roots) > 0 {
		pack["roots"] = p.roots
	}
	newWrites, err := tree.newDiscoveryWrites(scope, allowed)
	if err != nil {
		return nil, nil, err
	}
	if len(newWrites) != 0 {
		pack["new_write_paths"] = newWrites
	}
	pack["history"] = []object{}
	pack["remaining_requests"] = p.maxRequests
	return pack, entries, nil
}

type discoveryStart struct {
	pack    object
	entries []discoveryEntry
	budget  time.Duration
	spec    step
	inv     invocation
}

func (w *workflow) prepareDiscovery() (*discoveryStart, error) {
	start := time.Now()
	pack, entries, err := w.firstDiscoveryPack()
	if err != nil {
		return nil, err
	}
	budget := time.Duration(w.config.automatic.timeoutMS)*time.Millisecond - time.Since(start)
	spec, inv, err := w.buildRoleInvocation("explore", pack, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	if spec.inputBytes > w.config.inputLimit {
		return nil, errSnapshotLimit
	}
	return &discoveryStart{pack, entries, budget, spec, inv}, nil
}

func (w *workflow) discover(first *discoveryStart) (object, error) {
	t, c := w.autoTree, w.config
	p := c.automatic
	pack, entries, budget := first.pack, first.entries, first.budget
	allowed := w.available
	newWrites, _ := pack["new_write_paths"].([]string)
	missingWrites := pathSet(newWrites)
	local := *w
	treeCopy := *t
	treeCopy.w = &local
	tree := &treeCopy
	seen := stringSet{}
	reportedMissing := stringSet{}
	remaining := min(c.inputLimit, p.searchBytes)
	var scanned map[string][]byte
	searched := stringSet{}
	requests := p.maxRequests
	s, result, err := w.runRoleAttempt(first.spec, first.inv, false)
	if err != nil {
		return nil, err
	}
	result, err = w.continueRole(s, result, pack, false, nil, nil)
	for {
		if err != nil {
			return nil, err
		}
		answer := result.parsed.(object)
		action := str(answer["action"])
		if action == "ok" {
			selection := pathSelection{input: answer["read"].([]string), code: answer["code"].([]string), tests: answer["tests"].([]string), scenario: w.scenario}
			if !w.selectionAllowed(selection) {
				return nil, w.stopFor("discovery_scope", "selection exceeds permitted project paths")
			}
			existing, err := t.existingHints(slices.Concat(selection.code, selection.tests))
			if err != nil {
				return nil, err
			}
			inputs := pathSet(selection.input)
			for _, name := range existing {
				inputs[name] = true
			}
			selection.input = slices.Sorted(maps.Keys(inputs))
			for _, name := range selection.input {
				if _, ok := allowed[name]; !ok {
					return nil, w.stopFor("discovery_scope", "unavailable project input")
				}
			}
			receipt, files, err := prepareReceipt(t, selection)
			if err != nil {
				return nil, err
			}
			if receipt["issue"] != "" || !automaticFilesSafe(c, files) {
				return nil, w.stopFor("discovery_scope", "project selection refused")
			}
			c.frozen = &frozenSnapshot{head: t.head, files: files}
			findings := object{"findings": answer["findings"]}
			if c.tiered() {
				w.sharedInputs = pathSet(answer["read"].([]string))
				findings["tier"] = answer["tier"]
			}
			return findings, nil
		}
		if requests == 0 || budget <= 0 || action == "" {
			break
		}
		requests--
		start := time.Now()
		ctx, cancel := context.WithTimeout(w.ctx, budget)
		local.ctx = ctx
		response := object{"request": answer}
		switch action {
		case "read":
			paths := answer["paths"].([]string)
			if len(paths) > c.fileLimit {
				cancel()
				return nil, w.stopFor("discovery_scope", "explorer read refused")
			}
			var missing []string
			if len(missingWrites) > 0 {
				paths = slices.DeleteFunc(slices.Clone(paths), func(name string) bool {
					if missingWrites[name] {
						missing = append(missing, name)
						return true
					}
					return false
				})
			}
			files, err := tree.readContext(paths, allowed, seen, &remaining)
			if err != nil {
				cancel()
				return nil, w.stopFor("discovery_scope", "explorer read refused")
			}
			response["files"] = files
			progress := len(files) > 0
			if len(missing) > 0 {
				response["missing_write_paths"] = missing
				for _, name := range missing {
					if !reportedMissing[name] {
						reportedMissing[name] = true
						progress = true
					}
				}
			}
			if !progress || len(seen) == len(allowed) {
				requests = 0
			}
		case "search":
			if scanned == nil {
				scanned, err = searchSources(tree, entries, allowed, p)
				if err != nil {
					cancel()
					return nil, err
				}
			}
			matches := []string{}
			queries := []string{}
			for _, q := range answer["queries"].([]string) {
				q = strings.ToLower(q)
				if !searched[q] {
					queries = append(queries, q)
					searched[q] = true
				}
			}
			if len(queries) == 0 {
				requests = 0
				response["already_searched"] = true
				break
			}
			excerpts := []object{}
			for _, entry := range entries {
				if ctx.Err() != nil {
					break
				}
				if _, ok := allowed[entry.path]; !ok {
					continue
				}
				data := scanned[entry.path]
				lower := bytes.ToLower(data)
				for _, q := range queries {
					if !strings.Contains(strings.ToLower(entry.path), q) && !bytes.Contains(lower, []byte(q)) {
						continue
					}
					matches = append(matches, entry.path)
					if len(excerpts) < min(c.fileLimit, 4) && !seen[entry.path] {
						for line := range bytes.SplitSeq(data, []byte{'\n'}) {
							if len(line) <= min(c.inputLimit/64, 320) && bytes.Contains(bytes.ToLower(line), []byte(q)) {
								excerpts = append(excerpts, object{"path": entry.path, "line": string(line)})
								break
							}
						}
					}
					break
				}
				if len(matches) >= p.candidates {
					break
				}
			}
			response["matches"] = matches
			response["matching_lines"] = excerpts
		}
		err = ctx.Err()
		cancel()
		budget -= time.Since(start)
		if err != nil {
			return nil, err
		}
		pack["history"] = append(pack["history"].([]object), response)
		pack["remaining_requests"] = requests
		result, err = w.role("explore", pack, false, nil, nil)
	}
	return nil, w.stopFor("discovery_scope", "explorer request budget exhausted or selection missing")
}

func (t *headTree) readContext(paths []string, allowed, seen stringSet, remaining *int) ([]object, error) {
	c := t.w.config
	if len(paths) > c.fileLimit {
		return nil, errSnapshotLimit
	}
	var pending []string
	for _, name := range paths {
		if !allowed[name] || (!seen[name] && len(seen) >= c.fileLimit) {
			return nil, stopped("explorer read refused")
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		pending = append(pending, name)
	}
	if t.folder == nil && len(pending) > 1 {
		if err := t.prefetchBlobs(pending, *remaining, min(c.automatic.fileBytes, c.outputLimit)); err != nil {
			return nil, err
		}
	}
	files := make([]object, 0, len(pending))
	for _, name := range pending {
		entry, err := t.lookupInput(name)
		if err != nil {
			return nil, errSnapshotPaths
		}
		file, err := t.readBlob(entry, min(c.automatic.fileBytes, *remaining))
		if err != nil || !safeAutomaticText(file.data, c.automatic) {
			return nil, stopped("explorer content refused")
		}
		*remaining -= len(file.data)
		files = append(files, object{"path": name, "text": string(file.data)})
	}
	return files, nil
}

func checkCommands(c *config) []object {
	out := []object{}
	for _, check := range c.candidateChecks() {
		out = append(out, check.raw)
	}
	return out
}

func searchSources(t *headTree, entries []discoveryEntry, allowed stringSet, p *automaticPolicy) (map[string][]byte, error) {
	data := map[string][]byte{}
	batch := []discoveryEntry{}
	size := 0
	for _, entry := range entries {
		if _, ok := allowed[entry.path]; !ok {
			continue
		}
		if entry.size < 0 {
			blob, err := t.lookup(entry.path)
			if err != nil {
				return nil, err
			}
			if !blob.regular() {
				continue
			}
			file, err := t.readBlob(blob, min(p.fileBytes, p.searchBytes-size))
			if errors.Is(err, errSnapshotLimit) {
				continue
			}
			if err != nil {
				return nil, err
			}
			size += len(file.data)
			if safeAutomaticText(file.data, p) {
				data[entry.path] = file.data
			}
			continue
		}
		if entry.size <= p.searchBytes-size {
			batch = append(batch, entry)
			size += entry.size
		}
	}
	if len(batch) > 0 {
		files, err := readSearchBatch(t, batch, size)
		if err != nil {
			return nil, err
		}
		for i, file := range files {
			if safeAutomaticText(file, p) {
				data[batch[i].path] = file
			}
		}
	}
	return data, nil
}

func (w *workflow) selectionAllowed(s pathSelection) bool {
	c := w.config
	if !automaticSelectionAllowed(c, s) || len(pathSet(slices.Concat(s.input, s.code, s.tests))) > c.fileLimit {
		return false
	}
	if c.docs {
		if w.autoTree == nil {
			return false
		}
		for _, name := range s.input {
			entry, err := w.autoTree.lookup(name)
			if err != nil || !entry.regular() {
				return false
			}
		}
	}
	return true
}

func automaticSelectionAllowed(c *config, selection pathSelection) bool {
	if !validWriterCounts(len(selection.code), len(selection.tests), c.allowSingleWriter) || validateScopePaths(false, selection.input, selection.code, selection.tests) != nil {
		return false
	}
	if c.docs {
		// Проверяем read до того, как discovery добавит в него существующие страницы
		if len(selection.input) == 0 || len(selection.tests) != 0 {
			return false
		}
		for _, name := range selection.code {
			if !markdown.Writable(name) {
				return false
			}
		}
	}
	policy := c.automatic
	if policy == nil {
		defaults := defaultAutomatic()
		policy = &defaults
	}
	scope := configuredDiscoveryScope(c)
	for _, group := range []struct {
		paths     []string
		permitted stringSet
		explicit  bool
	}{
		{selection.input, scope.reads, c.raw["input_paths"] != nil},
		{selection.code, scope.code, c.raw["write_paths"] != nil},
		{selection.tests, scope.tests, c.raw["write_paths"] != nil},
	} {
		for _, name := range group.paths {
			if !automaticPath(name, policy, c.docs) || !safeAutomaticText([]byte(name), policy) {
				return false
			}
			if (len(policy.roots) == 0 || c.docs && group.explicit) && !group.permitted[name] {
				return false
			}
			if len(policy.roots) > 0 && !withinAutomaticRoots(name, policy) {
				return false
			}
		}
	}
	return true
}

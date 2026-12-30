package flow

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDocsModeSelection(t *testing.T) {
	p := defaultAutomatic()
	p.roots = []string{"."}
	p.exclude = []string{"docs/private"}
	c := &config{automatic: &p, fileLimit: 2}
	c.enableDocs()
	w := &workflow{config: c}
	page := pathSelection{input: []string{"README.md"}, code: []string{"README.md"}}
	if w.selectionAllowed(page) {
		t.Fatal("Без дерева проекта нельзя подтвердить источник")
	}
	w.autoTree = w.openHeadTree("head")
	w.autoTree.trees["head"] = map[string][]treeEntry{"readme.md": {{name: "README.md", mode: "100644"}}}
	if !w.selectionAllowed(page) {
		t.Fatal("Явно указанный README подходит для сверки")
	}
	for _, selection := range []pathSelection{
		{code: page.code},
		{input: []string{"missing.md"}, code: page.code},
		{input: page.input, code: page.code, tests: []string{"tests.md"}},
		{input: page.input, code: []string{"docs/a.md", "docs/b.md"}},
		{input: page.input, code: []string{"readme.md"}},
		{input: []string{".hidden/source.md"}, code: page.code},
	} {
		if w.selectionAllowed(selection) {
			t.Error("Принят недопустимый набор файлов", selection)
		}
	}
	for _, name := range []string{"docs/start.mdx", "guide.MD", ".memory-bank/index.md"} {
		if !automaticSelectionAllowed(c, pathSelection{input: page.input, code: []string{name}}) {
			t.Error("Отклонена страница", name)
		}
	}
	for _, name := range []string{"main.go", "docs/a.md.txt", "AGENTS.md", "docs/CLAUDE.MD", "sKiLl.md",
		".memory-bank/AGENTS.md", ".memory-bank/.private/a.md", "docs/.memory-bank/a.md", ".MEMORY-BANK/a.md",
		".git/x.md", "docs/.draft.md", "vendor/a.md", "docs/PRIVATE/a.md", "secrets.md", "AGENT\u200dS.md"} {
		if automaticSelectionAllowed(c, pathSelection{input: page.input, code: []string{name}}) {
			t.Error("Разрешена запись в файл", name)
		}
	}
	c.raw = object{"input_paths": []any{"README.md"}, "write_paths": object{"code": []any{"docs/start.md"}, "tests": []any{}}}
	scoped := pathSelection{input: page.input, code: []string{"docs/start.md"}}
	for _, roots := range [][]string{nil, {"."}} {
		p.roots = roots
		if !w.selectionAllowed(scoped) || w.selectionAllowed(page) {
			t.Fatal("Не соблюдены явные ограничения профиля", roots)
		}
	}
	p.roots = []string{"docs"}
	if w.selectionAllowed(scoped) {
		t.Fatal("Разрешен источник вне корней проекта")
	}
}

func TestDocsModeFolderAndHints(t *testing.T) {
	if linuxPatchOnly {
		t.Skip("plain folder case rules are unsupported on Linux")
	}
	w := folderWorkflow(t)
	for _, name := range []string{"a.go", "z.md", "docs/index.md", "ai-docs/index.md", ".memory-bank/index.md",
		".memory-bank/excluded.md", ".memory-bank/ignored.md", ".memory-bank/config.json", ".private/notes.md"} {
		folderWrite(t, w.repo, name, "Текст")
	}
	folderWrite(t, w.repo, ".gitignore", ".memory-bank/ignored.md\n")
	if folderOpen(t, w).folder.files[".memory-bank/index.md"] != nil {
		t.Fatal("Скрытый каталог попал в обычный запуск")
	}
	w.config.enableDocs()
	w.config.automatic.exclude = []string{".memory-bank/excluded.md"}
	w.config.automatic.candidates = 2
	w.task = "Обновить z.md"
	tree := folderOpen(t, w)
	pack, _, err := w.firstDiscoveryPack()
	if err != nil || !slices.Equal(pack["path_hints"].([]string), []string{"z.md", "docs/index.md"}) || pack["all_hints_shown"] != false {
		t.Fatal("Явный путь и индекс должны поместиться в две подсказки", err)
	}
	if len(w.available) != 5 || !w.available[".memory-bank/index.md"] || !w.available["ai-docs/index.md"] {
		t.Fatal("Неверный список доступных источников", w.available)
	}
	remaining := 100
	if _, err := tree.readContext([]string{".memory-bank/index.md"}, w.available, stringSet{}, &remaining); err != nil {
		t.Fatal(err)
	}
	folderWrite(t, w.repo, ".gitignore", ".memory-bank/\n")
	tree = folderOpen(t, w)
	w.config.writePaths = map[string][]string{"code": {".memory-bank/new.md"}}
	if tree.folder.files[".memory-bank/index.md"] != nil || !errors.Is(tree.checkFolderPaths(), errSnapshotPaths) {
		t.Fatal("Игнорируемый каталог доступен для чтения или записи")
	}
}

func TestDocsModeLinkTargetsStayOutsideModelInput(t *testing.T) {
	w := folderWorkflow(t)
	const image = "assets/cover.png"
	folderWrite(t, w.repo, image, strings.Repeat("x", 256<<10))
	folderWrite(t, w.repo, "README.md", "Выгрузка")
	if folderOpen(t, w).folder.files[image] != nil {
		t.Fatal("Обычный запуск включил крупный файл в индекс")
	}
	w.config.enableDocs()
	tree := folderOpen(t, w)
	pack, entries, err := w.firstDiscoveryPack()
	if err != nil || !w.docTargets[image] || w.available[image] || strings.Contains(string(jsonBytes(pack)), image) {
		t.Fatal("Ссылка на крупный файл должна проверяться без передачи его имени модели", err)
	}
	if _, err := tree.readFolderFile(image, w.config.inputLimit); !errors.Is(err, errSnapshotLimit) {
		t.Fatal("Разрешено чтение крупного файла", err)
	}
	found, err := searchSources(tree, entries, w.available, w.config.automatic)
	if err != nil || len(found) != 1 || found["README.md"] == nil {
		t.Fatal("Поиск вышел за пределы доступных исходников", err)
	}
	w.config.frozen = &frozenSnapshot{files: sourceFiles{}}
	w.config.writePaths = map[string][]string{"code": {"README.md"}}
	files := sourceFiles{"README.md": {0644, []byte("![Выгрузка](assets/cover.png)")}}
	if result, err := w.checkDocumentation(files); err != nil || result.code != 0 {
		t.Fatal("Отклонена ссылка на существующую иллюстрацию", err)
	}
	w.config.automatic.index = 1
	if _, err := w.openFolderTree(); !errors.Is(err, errSnapshotLimit) {
		t.Fatal("Крупный файл не учтен в лимите индекса", err)
	}
}

func TestDocsModeExplicitHeadTargets(t *testing.T) {
	w := folderWorkflow(t)
	w.config.enableDocs()
	w.config.automatic.roots = nil
	w.config.raw = object{"input_paths": []any{"README.md", "missing.md", "link.md", ".private.md"},
		"write_paths": object{"code": []any{"new.md", "AGENTS.md", ".private.md", "lib.go"}, "tests": []any{"test.go"}}}
	w.autoTree = w.openHeadTree("head")
	w.autoTree.trees["head"] = map[string][]treeEntry{
		"readme.md":   {{name: "README.md", mode: "100644"}},
		"link.md":     {{name: "link.md", mode: "120000"}},
		".private.md": {{name: ".private.md", mode: "100644"}},
	}
	pack, _, err := w.firstDiscoveryPack()
	if err != nil || len(w.docTargets) != 1 || !w.docTargets["README.md"] {
		t.Fatal("В список целей попал неподтвержденный путь", w.docTargets, err)
	}
	if string(jsonBytes(pack["write_paths"])) != `{"code":["new.md"],"tests":[]}` {
		t.Fatal("В подсказки для записи попали недоступные пути")
	}
	w.config.frozen = &frozenSnapshot{files: sourceFiles{}}
	w.config.writePaths = map[string][]string{"code": {"new.md"}}
	files := sourceFiles{"new.md": {0644, []byte("[Подробнее](missing.md)")}}
	if result, err := w.checkDocumentation(files); err != nil || result.code != 1 {
		t.Fatal("Путь из профиля скрыл битую ссылку", err)
	}
}

func TestDocsModeAskContext(t *testing.T) {
	w := &workflow{directory: terminalJournal(t), profilePath: "profile", config: &config{}}
	ask := &workflow{config: &config{}}
	for _, docs := range []bool{false, true} {
		w.config.docs = docs
		for _, baseline := range []object{nil, {"head": "revision"}} {
			if err := w.storeActiveContext(baseline); err != nil {
				t.Fatal(err)
			}
			saved, err := w.directory.read(askContextName, 4096)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := saved["baseline"].(object)
			if baseline["mode"] != nil || got["head"] != baseline["head"] || (got["mode"] == "documentation") != docs {
				t.Fatal("При сохранении контекста изменился снимок или режим")
			}
			_, inv, err := ask.buildRoleInvocation("ask", object{"baseline": got}, nil, nil, nil)
			if err != nil || strings.Contains(string(inv.payload), "Documentation mode") != docs || len(inv.writePaths) != 0 {
				t.Fatal("Неверный режим или права записи при отдельном вопросе", err)
			}
		}
	}
}

func TestDocsModeRoleInstructions(t *testing.T) {
	w := &workflow{config: &config{allowSingleWriter: true}}
	w.autoTree = w.openHeadTree("head")
	normal, err := checkpointEngine(w.config)
	if err != nil {
		t.Fatal(err)
	}
	w.config.enableDocs()
	if docs, err := checkpointEngine(w.config); err != nil || docs == normal {
		t.Fatal("Контрольная точка не различает режимы", err)
	}
	w.analyzed = []analyzedAmendment{{effect: "contract", record: object{"id": "clarification"}}}
	answer := object{"id": "audience", "response": object{"text": "Новички"}}
	for role, expected := range map[string]string{
		"explore": "ai-docs/index.md", "plan": "navigation", "plan_review": "sources",
		"code": "command", "mini_review": "links", "review": "examples", "amend_analysis": "scope",
	} {
		pack := object{}
		if role == "code" {
			pack["repair"] = object{"status": "red"}
		}
		_, inv, err := w.buildRoleInvocation(role, pack, nil, []string{"README.md"}, answer)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := strictJSON(inv.payload)
		if err != nil {
			t.Fatal(err)
		}
		req := raw.(object)
		instruction := str(req["instruction"])
		if !strings.Contains(instruction, "Documentation mode") || !strings.Contains(instruction, expected) ||
			req["package"].(object)["question_response"].(object)["id"] != "audience" {
			t.Error("Потерялся режим или ответ на вопрос", role)
		}
	}
}

func TestDocsModeChecksAndRepair(t *testing.T) {
	profile := check{argv: []string{"sdlc", "structure"}}
	c := &config{checks: []check{profile}, inputLimit: 4096, outputLimit: 4096}
	if len(c.candidateChecks()) != 1 || !automaticPath(".memory-bank/index.md", &automaticPolicy{}, false) {
		t.Fatal("Изменились проверки или видимость файлов в обычном режиме HEAD")
	}
	c.enableDocs()
	w := &workflow{ctx: t.Context(), config: c}
	checks := c.candidateChecks()
	if len(c.checks) != 1 || len(checks) != 2 || !checks[1].documentation() || !checks[1].red[1] {
		t.Fatal("При восстановлении нужна проверка документации без изменения профиля")
	}
	raw, err := strictJSON(jsonBytes([]object{checks[1].raw}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseChecks(raw); err == nil {
		t.Fatal("Пользовательский профиль принял внутреннюю проверку")
	}
	selection := pathSelection{scenario: "default", code: []string{"README.md"}}
	c.applySelection(selection)
	c.applySelection(selection)
	if len(c.checks) != 2 || !c.checks[0].structural() || !c.checks[1].documentation() || len(c.raw["checks"].([]object)) != 2 {
		t.Fatal("Нарушен состав или порядок проверок")
	}
	author, paths, err := w.redRepairOwner("red", nil, false)
	if err != nil || author != "code" || !slices.Equal(paths, selection.code) {
		t.Fatal("Доработка после RED ушла другому автору", err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files := sourceFiles{"README.md": {mode: 0644, data: []byte("[Подробнее](missing.md)")}}
	c.frozen = &frozenSnapshot{files: sourceFiles{}}
	if err := materialize(filepath.Join(dir, "tree"), files); err != nil {
		t.Fatal(err)
	}
	w.directory, w.revision = terminalJournal(t), 1
	w.out = w.directory.dir.Name()
	lease, err := w.directory.lease()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := w.directory.journal("run", "started", object{"revision": 1, "attempt_id": "run"}); err != nil {
		t.Fatal(err)
	}
	reports, _, status, err := w.checks(dir, files, object{"candidate_attempt": 1})
	if err != nil || status != "red" || len(reports) != 2 || reports[0]["exit_code"] != 0 || reports[1]["exit_code"] != 1 ||
		!slices.Equal(reports[1]["argv"].([]string), []string{"sdlc", "docs"}) {
		t.Fatal("После проверки профиля ожидался RED из-за битой ссылки", status, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "artifacts-2")); err != nil || !info.IsDir() {
		t.Fatal("Нет папки для результатов проверки", err)
	}
	pending, err := strictJSON(jsonBytes(object{"status": "red", "stage": "code", "write_paths": paths,
		"candidate_sha256": deferredHash(nil), "check_id": "check:2", "exit_code": 1}))
	if err != nil || !validPendingRepair(pending.(object), nil, paths, checks) {
		t.Fatal("Встроенная проверка потерялась при восстановлении", err)
	}
	w.checkpoint = &roleCheckpoint{pendingRepair: pending.(object)}
	if owner, allowed, err := w.redRepairOwner(status, reports, false); err != nil || owner != author || !slices.Equal(allowed, paths) {
		t.Fatal("При восстановлении изменились автор или разрешенные пути", err)
	}
	c.checks[0] = check{oldCode: true}
	if reports, err := w.oldCodeChecks(dir, nil, files); err != nil || len(reports) != 0 {
		t.Fatal("Без тестов запустилась проверка старого кода", err)
	}
}

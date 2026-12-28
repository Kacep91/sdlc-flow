package flow

import (
	"bytes"
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
)

func docsCheckWorkflow(t *testing.T, names ...string) *workflow {
	return &workflow{ctx: t.Context(), config: &config{
		docs: true, automatic: &automaticPolicy{roots: []string{"."}, fileBytes: 1 << 20},
		writePaths: map[string][]string{"code": names}, frozen: &frozenSnapshot{files: sourceFiles{}},
	}}
}

func requireDocsCheck(t *testing.T, w *workflow, files sourceFiles, want int) string {
	t.Helper()
	r, err := w.checkDocumentation(files)
	if err != nil {
		t.Fatal(err)
	}
	if r.code != want {
		t.Fatalf("Проверка вернула код %d, ожидали %d", r.code, want)
	}
	if want == 1 && len(r.stderr) == 0 || want == 0 && len(r.stdout) == 0 {
		t.Fatal("Проверка не сообщила результат")
	}
	return string(r.stdout) + string(r.stderr)
}

func TestDocsCheckLinksAcrossPagesAndSnapshot(t *testing.T) {
	w := docsCheckWorkflow(t, "docs/start.md", "docs/new/guide.mdx")
	w.docTargets = pathSet([]string{"src-old/main.go", "src/main.go", "assets/a b(1).png", ".memory-bank/index.md"})
	files := sourceFiles{
		"docs/start.md": {0644, []byte("Заголовок\n=======" + `
[Дальше](new/guide.mdx?view=1#start "Описание") [Раздел](new/)
[Файл](../src/main.go) [Каталог](../src) [Корень](../)
![Рисунок](../assets/a%20b(1).png 'Подпись') [Вид](<../assets/a b(1).png>)
[Здесь](#часть) [Фильтр](?q=1) [Сайт](https://example.invalid)
[Позвонить](tel:+12025550123) [Написать](mailto:info@example.invalid)
[Индекс](../.memory-bank/index.md)
`)},
		"docs/new/guide.mdx": {0644, []byte("[Назад](../start.md) [Код](../../lib.go)")},
		"lib.go":             {0644, []byte("[Пример](unknown)")},
	}
	requireDocsCheck(t, w, files, 0)
	files["docs/new/guide.mdx"] = sourceFile{0644, []byte("# Страница\n![Схема](missing.png \"Описание\")")}
	report := requireDocsCheck(t, w, files, 1)
	if !strings.Contains(report, "docs/new/guide.mdx") || !strings.Contains(report, "Строка 2") ||
		strings.Contains(report, "missing") || strings.Contains(report, "Схема") {
		t.Fatal("В сообщении нужны имя страницы и номер строки без подписи и адреса")
	}
	files["docs/new/guide.mdx"] = sourceFile{0644, []byte("[Назад](../start.md)")}
	requireDocsCheck(t, w, files, 0)
}

func TestDocsCheckUsesTargetIndexOutsideReadLimit(t *testing.T) {
	const page = "docs/guide/user/start.md"
	w := docsCheckWorkflow(t, page)
	w.config.automatic.fileBytes = 96 << 10
	w.docTargets = pathSet([]string{"docs/assets/cover.png", "assets/first page.png", "src-old/lib/a.go"})
	w.available = stringSet{"assets/missing.png": true}
	files := sourceFiles{page: {0644, []byte(`![Выгрузка](../../assets/cover.png)
[Оглавление](<../../../assets/first page.png?view=1#top> "Начало")`)}}
	requireDocsCheck(t, w, files, 0)
	for _, target := range []string{"../../../assets/missing.png", "../../../../assets/first page.png", "%2Fassets/first page.png", "../../../src"} {
		files[page] = sourceFile{0644, []byte("[Страница](<" + target + ">)")}
		requireDocsCheck(t, w, files, 1)
	}
}

func TestDocsCheckSkipsExamplesAndOldLinks(t *testing.T) {
	w := docsCheckWorkflow(t, "README.md", "old.md")
	old := w.config.frozen.files
	old["README.md"] = sourceFile{0644, []byte("[Раздел](gone.md)")}
	old["old.md"] = sourceFile{0644, []byte(" ")}
	text := "[Архив](old.md)\n`[Код](bad)` и [Старый раздел](gone.md)\n```md\n[x](bad)\n```\n~~~\n[x](bad)\n~~~\n    [x](bad)\n\\[x](bad)"
	files := sourceFiles{"README.md": {0644, []byte(text)}, "old.md": old["old.md"]}
	requireDocsCheck(t, w, files, 0)
	files["README.md"] = sourceFile{0644, []byte(text + "\n`Код` [Копия](gone.md)")}
	requireDocsCheck(t, w, files, 1)
	files["README.md"] = sourceFile{0644, []byte("[Архив](old.md) [Раздел](new.md)")}
	requireDocsCheck(t, w, files, 1)
}

func TestDocsCheckRejectsUnavailableTargets(t *testing.T) {
	w := docsCheckWorkflow(t, "docs/a.md", "docs/later.md")
	w.config.automatic.roots = []string{"docs", "src"}
	w.docTargets = pathSet([]string{"src/main.go", "docs/link"})
	files := sourceFiles{"docs/link": {mode: os.ModeSymlink}, "docs/.env": {}, "other/x.md": {}}
	for _, target := range []string{
		"../../src/main.go", "%2e%2e/%2E%2E/src/main.go", "/src/main.go", "%2Fsrc/main.go",
		"C:/src/main.go", `C:\src\main.go`, "file:///src/main.go", "//host/src/main.go",
		"../", "../other/x.md", "later.md", "link", ".env", "../sr", "../src/main.go/", "bad%xx",
	} {
		t.Run(target, func(t *testing.T) {
			files["docs/a.md"] = sourceFile{0644, []byte("[Ссылка](" + target + ")")}
			requireDocsCheck(t, w, files, 1)
		})
	}
}

func TestDocsCheckTextLimitsAndCancellation(t *testing.T) {
	w := docsCheckWorkflow(t, "a.md")
	w.config.automatic.secret = []*regexp.Regexp{regexp.MustCompile("HIDDEN")}
	files := sourceFiles{"a.md": {0644, bytes.Repeat([]byte("a"), 256<<10)}}
	requireDocsCheck(t, w, files, 0)
	for _, text := range []string{"", " \t\n", "\xff", "a\x00b", "HIDDEN", "<<<<<<< a\nx\n=======\ny\n>>>>>>> b", strings.Repeat("a", 256<<10+1)} {
		files["a.md"] = sourceFile{0644, []byte(text)}
		if strings.Contains(requireDocsCheck(t, w, files, 1), "HIDDEN") {
			t.Fatal("В сообщение попал закрытый текст")
		}
	}
	files["a.md"] = sourceFile{0644, []byte("abc")}
	for _, limit := range []*int{&w.config.automatic.fileBytes, &w.config.inputLimit, &w.config.outputLimit} {
		*limit = 2
		requireDocsCheck(t, w, files, 1)
		*limit = 1 << 20
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w.ctx = ctx
	if _, err := w.checkDocumentation(files); !errors.Is(err, context.Canceled) {
		t.Fatal("Ожидалась отмена проверки", err)
	}
}

func TestDocsDraftsBeforeNextWave(t *testing.T) {
	w := docsCheckWorkflow(t, "a.md", "b.mdx")
	w.config.automatic.secret = []*regexp.Regexp{regexp.MustCompile("HIDDEN")}
	paths := w.config.writePaths["code"]
	files := sourceFiles{"a.md": {0644, []byte("[Дальше](b.mdx)")}}
	if err := w.validateDocsDrafts(files, paths[:1]); err != nil {
		t.Fatal("Ссылку на будущую страницу нужно проверить после сборки", err)
	}
	if err := w.validateDocsDrafts(files, paths); err == nil {
		t.Fatal("В волне не хватает страницы")
	}
	for _, file := range []sourceFile{
		{0644, nil}, {0644, []byte("\t \n")}, {0644, []byte("\xff")}, {os.ModeSymlink, []byte("a.md")},
		{0644, []byte("HIDDEN")}, {0644, []byte("<<<<<<< a\nx\n=======\ny\n>>>>>>> b")}, {0644, bytes.Repeat([]byte("x"), 256<<10+1)},
	} {
		files["b.mdx"] = file
		err := w.validateDocsDrafts(files, paths)
		if err == nil || strings.Contains(err.Error(), "b.mdx") || strings.Contains(err.Error(), "HIDDEN") {
			t.Fatal("Для непригодного черновика нужна ошибка без пути и содержимого")
		}
	}
	files["b.mdx"] = sourceFile{0644, []byte("Пример")}
	if err := w.validateDocsDrafts(files, paths); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w.ctx = ctx
	if !errors.Is(w.validateDocsDrafts(files, paths), context.Canceled) {
		t.Fatal("Проверка черновиков пропустила отмену")
	}
}

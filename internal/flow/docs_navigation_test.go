package flow

import (
	"slices"
	"strings"
	"testing"
)

func TestDocsNavigationThroughNestedPages(t *testing.T) {
	w := docsCheckWorkflow(t, "README.md", "docs/INDEX.mdx", "docs/first page.md", "docs/last.md")
	root := sourceFile{0644, []byte("[Старое](missing.md) [Раздел](docs/INDEX.mdx#start)")}
	w.config.frozen.files["README.md"] = root
	files := sourceFiles{
		"README.md":          root,
		"docs/INDEX.mdx":     {0644, []byte("[Начало](./first%20page.md?view=1#start)")},
		"docs/first page.md": {0644, []byte("[Дальше](last.md) [Назад](INDEX.mdx)")},
		"docs/last.md":       {0644, []byte("Конец")},
	}
	requireDocsCheck(t, w, files, 0)
	files["README.md"] = sourceFile{0644, append(slices.Clone(root.data), []byte("\nДополнение")...)}
	files["docs/first page.md"] = sourceFile{0644, []byte("[Назад](INDEX.mdx)")}
	report := requireDocsCheck(t, w, files, 1)
	if !strings.Contains(report, "docs/INDEX.mdx") || !strings.Contains(report, "docs/last.md") || strings.Contains(report, "missing") {
		t.Fatal("Для доработки нужны имена индекса и недоступной страницы")
	}
	files["docs/INDEX.mdx"] = sourceFile{0644, []byte("[Начало](<first page.md>) [Дальше](last.md)")}
	requireDocsCheck(t, w, files, 0)
}

func TestDocsNavigationRepairsClosestIndex(t *testing.T) {
	w := docsCheckWorkflow(t, "README.md", "docs/index.md", "docs/api.md")
	files := sourceFiles{
		"README.md":     {0644, []byte("[Справка](docs/index.md)")},
		"docs/index.md": {0644, []byte("# Справка")},
		"docs/api.md":   {0644, []byte("# API")},
	}
	// У корневой страницы уже есть переход в раздел. Достаточно исправить сам раздел
	result, err := w.checkDocumentation(files)
	if err != nil || result.code != 1 || result.failedPath != "docs/index.md" {
		t.Fatal("Нужно исправить вложенное оглавление", result.failedPath, err)
	}
	files["docs/index.md"] = sourceFile{0644, []byte("[API](api.md)")}
	requireDocsCheck(t, w, files, 0)

	// Прямая ссылка на API не должна скрывать потерянное оглавление
	files["README.md"] = sourceFile{0644, []byte("[API](docs/api.md)")}
	result, err = w.checkDocumentation(files)
	if err != nil || result.code != 1 || result.failedPath != "README.md" || !strings.Contains(string(result.stderr), "docs/index.md") {
		t.Fatal("Нужно вернуть переход из README в раздел", result.failedPath, err)
	}
}

func TestDocsNavigationThroughReadOnlyIndex(t *testing.T) {
	w := docsCheckWorkflow(t, "README.md", "docs/guide.md")
	w.docTargets = stringSet{"docs/index.md": true}
	files := sourceFiles{
		"README.md":     {0644, []byte("[Раздел](docs/index.md)")},
		"docs/index.md": {0644, []byte("[Руководство](guide.md) [Архив](old.md)")},
		"docs/guide.md": {0644, []byte("Текст")},
	}
	w.config.frozen.files["docs/index.md"] = files["docs/index.md"]
	requireDocsCheck(t, w, files, 0)
	delete(files, "docs/index.md")
	requireDocsCheck(t, w, files, 1)
}

func TestDocsNavigationStaysInSection(t *testing.T) {
	w := docsCheckWorkflow(t, "docs/README.md", "docs/SUMMARY.md", "docs/a.md", "docs-old/b.md")
	w.docTargets = stringSet{"docs/other.md": true}
	files := sourceFiles{
		"docs/README.md":  {0644, []byte("[Страница](a.md)")},
		"docs/SUMMARY.md": {0644, []byte("[Раздел](README.md)")},
		"docs/a.md":       {0644, []byte("Текст")},
		"docs-old/b.md":   {0644, []byte("[Страница](../docs/a.md)")},
	}
	requireDocsCheck(t, w, files, 0)
	for _, text := range []string{
		"![Пример](a.md)", "`[Пример](a.md)`", "[Сайт](https://example.invalid/docs/a.md) [Якорь](#a.md)",
		"[Каталог](./)", "[Источник](other.md)", "[Другая ветка](../docs-old/b.md)", "[Цикл](SUMMARY.md)",
	} {
		files["docs/SUMMARY.md"] = sourceFile{0644, []byte(text)}
		if !strings.Contains(requireDocsCheck(t, w, files, 1), "docs/SUMMARY.md") {
			t.Fatal("Проверка пропустила индекс без перехода к странице")
		}
	}
	files["docs/SUMMARY.md"] = sourceFile{0644, []byte("[Страница](a.md)")}
	requireDocsCheck(t, w, files, 0)
	w.docTargets["docs/a.md"] = true
	delete(files, "docs/a.md")
	requireDocsCheck(t, w, files, 1)
}

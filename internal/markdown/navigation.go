package markdown

import (
	"context"
	"path"
	"slices"
	"strings"

	"sdlc-flow/internal/projectpath"
)

// IsPage распознает страницы Markdown и MDX
func IsPage(name string) bool {
	switch projectpath.Fold(path.Ext(name)) {
	case ".md", ".mdx":
		return true
	}
	return false
}

// Writable исключает служебные инструкции из списка страниц для записи
func Writable(name string) bool {
	switch projectpath.Fold(path.Base(name)) {
	case "agents.md", "claude.md", "skill.md":
		return false
	}
	return IsPage(name)
}

// Navigation выбирает оглавления, у которых есть подчиненные страницы
func Navigation(paths []string) []string {
	indexes := []string{}
	sections := map[string]bool{}
	for _, name := range paths {
		if !Writable(name) {
			continue
		}
		dir := path.Dir(name)
		switch strings.ToLower(strings.TrimSuffix(path.Base(name), path.Ext(name))) {
		case "readme", "index", "summary":
			indexes = append(indexes, name)
			// Соседние индексы сами по себе не образуют раздел
			if dir == "." {
				continue
			}
			dir = path.Dir(dir)
		}
		for !sections[dir] {
			sections[dir] = true
			dir = path.Dir(dir)
		}
	}
	return slices.DeleteFunc(indexes, func(name string) bool { return !sections[path.Dir(name)] })
}

// NavigationGap возвращает ближайшее оглавление и недоступную из него страницу
func NavigationGap(ctx context.Context, pages, navigation []string, links map[string][]string) (index, missing string) {
	if len(navigation) == 0 {
		return "", ""
	}
	indexes := make(map[string]bool, len(navigation))
	for _, name := range navigation {
		indexes[name] = true
	}
	// Пропущенная ссылка в разделе ломает и путь из корневого README.
	// Сначала проверяем вложенные оглавления, чтобы одной правки хватило для обоих
	order := slices.Clone(navigation)
	slices.SortStableFunc(order, func(a, b string) int {
		return strings.Count(b, "/") - strings.Count(a, "/")
	})
	for _, index := range order {
		prefix, _ := path.Split(index)
		seen := map[string]bool{index: true}
		queue := []string{index}
		for i := 0; i < len(queue); i++ {
			if ctx.Err() != nil {
				return "", ""
			}
			for _, target := range links[queue[i]] {
				if !seen[target] && strings.HasPrefix(target, prefix) {
					seen[target] = true
					queue = append(queue, target)
				}
			}
		}
		for _, name := range pages {
			if seen[name] || !strings.HasPrefix(name, prefix) {
				continue
			}
			// Два оглавления одного раздела не обязаны ссылаться друг на друга
			if dir, _ := path.Split(name); dir == prefix && indexes[name] {
				continue
			}
			return index, name
		}
	}
	return "", ""
}

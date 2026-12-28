package flow

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	"sdlc-flow/internal/markdown"
)

func (c *config) documentationPolicy() *automaticPolicy {
	var p automaticPolicy
	if c.automatic != nil {
		p = *c.automatic
	}
	limit := 256 << 10
	for _, n := range []int{p.fileBytes, c.inputLimit, c.outputLimit} {
		if n > 0 {
			limit = min(limit, n)
		}
	}
	p.fileBytes = limit
	return &p
}

func documentationFileAllowed(name string, file sourceFile, p *automaticPolicy) bool {
	return file.mode.IsRegular() && (len(p.roots) == 0 || withinAutomaticRoots(name, p)) &&
		automaticPath(name, p, true) && safeAutomaticText([]byte(name), p)
}

func documentationTextIssue(data []byte, p *automaticPolicy) string {
	switch {
	case len(data) > p.fileBytes:
		return fmt.Sprintf("Сократите файл до %d байт", p.fileBytes)
	case len(bytes.TrimSpace(data)) == 0:
		return "Добавьте текст"
	case !textBytes(data):
		return "Сохраните текст в UTF-8 без управляющих символов"
	case containsSecret(data, p):
		return "Уберите конфиденциальные данные"
	}
	if line := conflictLine(data); line != 0 {
		return fmt.Sprintf("Строка %d. Разрешите конфликт слияния", line)
	}
	return ""
}

// Ссылки могут вести на страницы следующей волны. Их проверяем после сборки
func (w *workflow) validateDocsDrafts(files sourceFiles, paths []string) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	p := w.config.documentationPolicy()
	allowed := pathSet(w.config.writePaths["code"])
	for _, name := range paths {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		file, ok := files[name]
		if !ok || !allowed[name] || !markdown.Writable(name) || !documentationFileAllowed(name, file, p) ||
			documentationTextIssue(file.data, p) != "" {
			return errors.New("Черновик документации не прошел проверку")
		}
	}
	return w.ctx.Err()
}

func (w *workflow) checkDocumentation(files sourceFiles) (processResult, error) {
	if err := w.ctx.Err(); err != nil {
		return processResult{}, err
	}
	c := w.config
	if c.frozen == nil {
		return processResult{}, errors.New("нет исходного снимка для проверки документации")
	}
	p := c.documentationPolicy()
	paths := w.documentationPaths(files, p)
	pages := c.writePaths["code"]
	navigation := markdown.Navigation(pages)
	links := map[string][]string{}
	queue, queued := slices.Clip(pages), pathSet(pages)
	count := 0
	for i := 0; i < len(queue); i++ {
		if err := w.ctx.Err(); err != nil {
			return processResult{}, err
		}
		name := queue[i]
		file, present := files[name]
		old, existed := c.frozen.files[name]
		changed := i < len(pages) && present && (!existed || !bytes.Equal(file.data, old.data))
		if !changed && len(navigation) == 0 {
			continue
		}
		if _, ok := slices.BinarySearch(paths, name); !present || !ok {
			return processResult{code: 1, stderr: []byte("Выберите доступный файл документации\n")}, nil
		}
		issue := func(reason string) (processResult, error) {
			return processResult{code: 1, failedPath: name, stderr: fmt.Appendf(nil, "Документ %.120q. %s\n", name, reason)}, w.ctx.Err()
		}
		previous := map[string]int{}
		if changed {
			count++
			if reason := documentationTextIssue(file.data, p); reason != "" {
				return issue(reason)
			}
			// Старая битая ссылка не мешает правке текста. Новую копию проверяем
			for _, link := range markdown.Links(old.data) {
				previous[link.Target]++
			}
		}
		dir := path.Dir(name)
		for _, link := range markdown.Links(file.data) {
			target, valid := documentationTarget(dir, link.Target, paths, p)
			if !valid && changed {
				if previous[link.Target] == 0 {
					return issue(fmt.Sprintf("Строка %d. Укажите в ссылке относительный путь к доступному файлу или каталогу", link.Line))
				}
				previous[link.Target]--
			}
			// Промежуточный индекс может быть доступен только для чтения.
			// Продолжаем путь, только если текст уже есть в снимке
			if _, ok := files[target]; len(navigation) > 0 && !link.Image && ok && markdown.IsPage(target) {
				links[name] = append(links[name], target)
				if !queued[target] {
					queued[target] = true
					queue = append(queue, target)
				}
			}
		}
	}
	if index, missing := markdown.NavigationGap(w.ctx, pages, navigation, links); index != "" {
		message := fmt.Appendf(nil, "Из %.120q нельзя перейти к %.120q. Добавьте ссылку в этом разделе\n", index, missing)
		return processResult{code: 1, failedPath: index, stderr: message}, w.ctx.Err()
	}
	return processResult{stdout: fmt.Appendf(nil, "Документация прошла проверку (%d стр.)\n", count)}, w.ctx.Err()
}

// В docTargets есть и крупные файлы за пределами среза. Для проверки достаточно их имен
func (w *workflow) documentationPaths(files sourceFiles, p *automaticPolicy) []string {
	paths := make([]string, 0, len(w.docTargets)+len(files))
	for name, ok := range w.docTargets {
		if _, selected := files[name]; ok && !selected {
			paths = append(paths, name)
		}
	}
	for name, file := range files {
		if documentationFileAllowed(name, file, p) {
			paths = append(paths, name)
		}
	}
	slices.Sort(paths)
	return paths
}

// Для перехода между страницами нужен точный путь к файлу
func documentationTarget(dir, target string, paths []string, p *automaticPolicy) (string, bool) {
	u, err := url.Parse(target)
	if err != nil {
		return "", false
	}
	if u.Scheme != "" {
		return "", u.Scheme == "https" || u.Scheme == "http" || u.Scheme == "mailto" || u.Scheme == "tel"
	}
	if path.IsAbs(target) || path.IsAbs(u.Path) || drivePrefix.MatchString(u.Path) || strings.Contains(u.Path, `\`) {
		return "", false
	}
	if u.Path == "" {
		return "", true
	}
	resolved := path.Join(dir, u.Path)
	if resolved == ".." || strings.HasPrefix(resolved, "../") || len(p.roots) > 0 && !withinAutomaticRoots(resolved, p) {
		return "", false
	}
	if resolved == "." {
		return "", true
	}
	if _, ok := slices.BinarySearch(paths, resolved); ok && !strings.HasSuffix(u.Path, "/") {
		return resolved, true
	}
	// Каталог виден, если в нем есть хотя бы один доступный файл
	prefix := resolved + "/"
	i, _ := slices.BinarySearch(paths, prefix)
	return "", i < len(paths) && strings.HasPrefix(paths[i], prefix)
}

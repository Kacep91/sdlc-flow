// Package projectpath сравнивает пути при выборе файлов и проверке границ проекта
package projectpath

import (
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// Under проверяет, совпадает ли путь с корнем или лежит внутри него
func Under(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// UnderFold проверяет границы папки без учета регистра и формы записи Unicode
func UnderFold(name, root string) bool {
	return Under(Fold(name), Fold(root))
}

// Fold возвращает ключ для сравнения. Файлы открываем только по исходному пути
func Fold(path string) string {
	var runes []rune
	for len(path) > 0 {
		r, n := utf8.DecodeRuneInString(path)
		if r == utf8.RuneError && n == 1 {
			runes = append(runes, 0xdc00+rune(path[0]))
		} else if r >= 0xac00 && r <= 0xd7a3 {
			index := r - 0xac00
			runes = append(runes, 0x1100+index/588, 0x1161+index%588/28)
			if t := index % 28; t != 0 {
				runes = append(runes, 0x11a7+t)
			}
		} else if folded, ok := foldedRunes[r]; ok {
			runes = append(runes, []rune(folded)...)
		} else {
			runes = append(runes, r)
		}
		path = path[n:]
	}
	for i := 0; i < len(runes); {
		if combiningClass[runes[i]] == 0 {
			i++
			continue
		}
		j := i + 1
		for j < len(runes) && combiningClass[runes[j]] != 0 {
			j++
		}
		slices.SortStableFunc(runes[i:j], func(a, b rune) int { return int(combiningClass[a]) - int(combiningClass[b]) })
		i = j
	}
	var result strings.Builder
	for _, r := range runes {
		if r >= 0xdc80 && r <= 0xdcff {
			result.WriteByte(byte(r - 0xdc00))
		} else {
			result.WriteRune(r)
		}
	}
	return result.String()
}

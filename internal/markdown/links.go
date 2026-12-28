// Package markdown разбирает ссылки и проверяет навигацию по страницам проекта
package markdown

import (
	"regexp"
	"strings"
)

// Link хранит адрес и номер строки ссылки или изображения
type Link struct {
	Line   int
	Target string
	Image  bool
}

// Обратная косая черта экранирует первую кавычку только за пределами кода
var linkToken = regexp.MustCompile("\\\\?`+" + `|\\.|!?\[[^\[\]\r\n]*\]\([ \t]*` +
	`(<[^<>\r\n]+>|(?:[^()<>\s]|\([^()\s]*\))+)` +
	`(?:[ \t]+(?:"[^"\r\n]*"|'[^'\r\n]*'|\([^)\r\n]*\)))?[ \t]*\)`)

// Links находит однострочные ссылки за пределами примеров кода
func Links(data []byte) []Link {
	var links []Link
	fence := ""
	n := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		n++
		s := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(s, fence) && strings.Trim(s, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t") {
			continue
		}
		if strings.HasPrefix(s, "```") || strings.HasPrefix(s, "~~~") {
			fence = s[:len(s)-len(strings.TrimLeft(s, s[:1]))]
			continue
		}
		code := ""
		for _, token := range linkToken.FindAllStringSubmatch(s, -1) {
			if code != "" {
				if strings.TrimPrefix(token[0], `\`) == code {
					code = ""
				}
			} else if token[1] != "" {
				links = append(links, Link{n, strings.Trim(token[1], "<>"), token[0][0] == '!'})
			} else if ticks := strings.TrimPrefix(token[0], "\\`"); strings.HasPrefix(ticks, "`") {
				code = ticks
			}
		}
	}
	return links
}

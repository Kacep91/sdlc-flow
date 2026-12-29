package flow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
)

// Отдельный маркер может быть частью примера или подчеркиванием в Markdown.
// Конфликтом считаем только полный блок
func conflictLine(data []byte) int {
	start, width, n := 0, 0, 0
	separated := false
	for line := range bytes.Lines(data) {
		n++
		line = bytes.TrimRight(line, "\r\n")
		if len(line) < 7 {
			continue
		}
		switch line[0] {
		case '<':
			label := bytes.TrimLeft(line, "<")
			if size := len(line) - len(label); size >= 7 && (len(label) == 0 || label[0] == ' ') {
				start, width, separated = n, size, false
			}
		case '=':
			if len(line) == width && len(bytes.TrimLeft(line, "=")) == 0 {
				separated = true
			}
		case '>':
			label := bytes.TrimLeft(line, ">")
			if separated && len(line)-len(label) == width && (len(label) == 0 || label[0] == ' ') {
				return start
			}
		}
	}
	return 0
}

func jsoncConfig(path string) bool {
	name := filepath.Base(path)
	return strings.HasPrefix(name, "tsconfig.") || strings.HasPrefix(name, "jsconfig.") ||
		name == "devcontainer.json" || name == ".devcontainer.json" || name == ".eslintrc.json" ||
		name == "tslint.json" || filepath.Base(filepath.Dir(path)) == ".vscode"
}

func structureIssue(path string, data []byte) string {
	if !utf8.Valid(data) {
		return "invalid UTF-8"
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "NUL byte"
	}
	if line := conflictLine(data); line != 0 {
		return fmt.Sprintf("merge conflict markers at line %d", line)
	}
	switch filepath.Ext(path) {
	case ".go":
		if _, err := parser.ParseFile(token.NewFileSet(), "", data, parser.SkipObjectResolution); err != nil {
			// В ошибку парсера может попасть исходный код, а номер строки можно подменить через //line
			if list, ok := err.(scanner.ErrorList); ok && len(list) != 0 {
				line := 1 + bytes.Count(data[:list[0].Pos.Offset], []byte{'\n'})
				return fmt.Sprintf("invalid Go syntax at line %d", line)
			}
			return "invalid Go syntax"
		}
	case ".json":
		if !jsoncConfig(path) {
			if _, err := strictJSON(data); err != nil {
				return "invalid JSON"
			}
		}
	}
	return ""
}

func checkStructure(ctx context.Context, candidate string) (processResult, error) {
	var result processResult
	count := 0
	err := filepath.WalkDir(candidate, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if name == candidate || !entry.Type().IsRegular() {
			return errors.New("unexpected structure check entry")
		}
		path, err := filepath.Rel(candidate, name)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if info, err := f.Stat(); err != nil || !singleLink(info) {
			return errors.New("invalid structure check file")
		}
		data, err := readLimited(f, 8<<20, "structure check file")
		if err != nil {
			return err
		}
		count++
		if issue := structureIssue(path, data); issue != "" {
			result.code = 1
			result.failedPath = path
			result.stderr = fmt.Appendf(nil, "structure: %.120q: %s\n", path, issue)
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return processResult{}, err
	}
	if result.code == 0 {
		result.stdout = fmt.Appendf(nil, "Structure checked for %d text files. No project tests run.\n", count)
	}
	return result, ctx.Err()
}

package flow

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"
)

// В обычной папке нет индекса. Читаем правила каждого каталога до обхода
// его детей. Исключенный родитель закрывает и еще не созданные файлы.
type ignoreRule struct {
	pattern          *regexp.Regexp
	dirOnly, include bool
}

// В масках Git знак ? соответствует одному байту. Переносим не-ASCII байты
// во временный диапазон без регистра, чтобы regexp не объединил их в одну руну.
func ignoreBytes(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] < utf8.RuneSelf {
			continue
		}
		var b strings.Builder
		b.WriteString(s[:i])
		for ; i < len(s); i++ {
			r := rune(s[i])
			if r >= utf8.RuneSelf {
				r += 0xe000
			}
			b.WriteRune(r)
		}
		return b.String()
	}
	return s
}

// В классах Git допускает экранированные скобки и POSIX-классы, например [[:digit:]].
var ignoreClass = regexp.MustCompile(`^\[([!^]?)(\]?(?:\[:[a-z]+:\]|\\.|[^\]\\])*)\]`)
var ignoreEscape = regexp.MustCompile(`\\.`)

func ignorePattern(parent, pattern string, fold bool) (*regexp.Regexp, error) {
	var re strings.Builder
	if fold {
		re.WriteString("(?i)")
	}
	re.WriteString("^")
	parent, pattern = ignoreBytes(parent), ignoreBytes(pattern)
	if parent != "." {
		re.WriteString(regexp.QuoteMeta(parent) + "/")
	}
	if !strings.Contains(pattern, "/") {
		re.WriteString("(?:.*/)?")
	}
	pattern = strings.TrimPrefix(pattern, "/")
	for i := 0; i < len(pattern); {
		switch pattern[i] {
		case '*':
			if (i == 0 || pattern[i-1] == '/') && strings.HasPrefix(pattern[i:], "**/") {
				re.WriteString("(?:.*/)?")
				i += 3
			} else if pattern[i:] == "**" && (i == 0 || pattern[i-1] == '/') {
				re.WriteString(".*")
				i += 2
			} else {
				re.WriteString("[^/]*")
				i++
			}
		case '?':
			re.WriteString("[^/]")
			i++
		case '[':
			m := ignoreClass.FindStringSubmatch(pattern[i:])
			if m == nil || m[2] == "" {
				return nil, nil
			}
			// В gitignore обратная косая черта экранирует следующий символ.
			// Записываем его явно, чтобы regexp не принял [\w] за класс слов.
			class := ignoreEscape.ReplaceAllStringFunc(m[2], func(escaped string) string {
				r, _ := utf8.DecodeRuneInString(escaped[1:])
				return fmt.Sprintf(`\x{%x}`, r)
			})
			if m[1] != "" {
				if strings.HasPrefix(class, "]") {
					class = "\\" + class
				}
				class = "^/" + class
			}
			re.WriteString("[" + class + "]")
			i += len(m[0])
		default:
			if pattern[i] == '\\' && i+1 < len(pattern) {
				i++
			}
			_, n := utf8.DecodeRuneInString(pattern[i:])
			re.WriteString(regexp.QuoteMeta(pattern[i : i+n]))
			i += n
		}
	}
	return regexp.Compile(re.String() + "$")
}

func plainRules(dir *os.File, parent string, rules []ignoreRule) ([]ignoreRule, error) {
	f, err := openAt(dir, ".gitignore", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return rules, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !singleLink(info) {
		return nil, errSnapshotPaths
	}
	data, err := readLimited(f, 1<<20, ".gitignore")
	if err != nil || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errors.New("cannot read folder ignore rules")
	}
	sensitive, err := syscall.Fpathconf(int(dir.Fd()), caseSensitiveVolume)
	if err != nil {
		return nil, err
	}
	rules = slices.Clip(rules)
	for line := range strings.SplitSeq(strings.TrimPrefix(string(data), "\uFEFF"), "\n") {
		line = strings.TrimSuffix(line, "\r")
		for strings.HasSuffix(line, " ") {
			trimmed := strings.TrimSuffix(line, " ")
			if (len(trimmed)-len(strings.TrimRight(trimmed, "\\")))%2 != 0 {
				break
			}
			line = trimmed
		}
		if line == "" || line[0] == '#' {
			continue
		}
		line, include := strings.CutPrefix(line, "!")
		line, dirOnly := strings.CutSuffix(line, "/")
		if line == "" {
			continue
		}
		re, err := ignorePattern(parent, line, sensitive == 0)
		if err != nil {
			return nil, errors.New("invalid folder ignore rule")
		}
		if re != nil {
			rules = append(rules, ignoreRule{re, dirOnly, include})
		}
	}
	return rules, nil
}

func ignoredPath(rules []ignoreRule, name string, dir bool) bool {
	if len(rules) == 0 {
		return false
	}
	name = ignoreBytes(name)
	for _, rule := range slices.Backward(rules) {
		if (!rule.dirOnly || dir) && rule.pattern.MatchString(name) {
			return !rule.include
		}
	}
	return false
}

// В обычной папке исключаем как вложенные рабочие деревья, так и bare-репозитории.
func repositoryDirectory(dir *os.File) (bool, error) {
	d := runDirectory{dir: dir}
	if marker, err := d.exists(".git"); err != nil || marker {
		return marker, err
	}
	for _, name := range []string{"HEAD", "objects", "refs"} {
		if exists, err := d.exists(name); err != nil || !exists {
			return false, err
		}
	}
	return true, nil
}

func (t *headTree) indexPlainFolder(roots []string) error {
	var paths []string
	var count int
	var walk func(string, []ignoreRule) error
	walk = func(parent string, rules []ignoreRule) error {
		dir, err := openDirectory(filepath.Join(t.w.repo, parent))
		if err != nil {
			return err
		}
		defer dir.Close()
		if nested, err := repositoryDirectory(dir); err != nil || nested {
			if parent == "." || err != nil {
				return errSnapshotPaths
			}
			return nil
		}
		rules, err = plainRules(dir, parent, rules)
		if err != nil {
			return err
		}
		for {
			entries, err := dir.ReadDir(256)
			if err != nil && len(entries) == 0 {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			count += len(entries)
			if count > 200000 {
				return errSnapshotLimit
			}
			for _, entry := range entries {
				if err := t.w.ctx.Err(); err != nil {
					return err
				}
				name := filepath.Join(parent, entry.Name())
				if entry.IsDir() {
					if !slices.ContainsFunc(roots, func(root string) bool {
						return root == "." || root == name || strings.HasPrefix(root, name+"/") || strings.HasPrefix(name, root+"/")
					}) || !automaticPath(name, t.w.config.automatic, false) ||
						(strings.HasPrefix(entry.Name(), ".") && !(name == ".memory-bank" && t.w.config.docs)) ||
						entry.Name() == "cache" || ignoredPath(rules, name, true) {
						continue
					}
					if err := walk(name, rules); err != nil {
						return err
					}
				} else if entry.Type().IsRegular() && t.folderPath(name) && !ignoredPath(rules, name, false) {
					paths = append(paths, name)
				}
			}
		}
	}
	if err := walk(".", nil); err != nil {
		return err
	}
	slices.Sort(paths)
	return t.indexCandidates(paths, nil)
}

// Повторно читаем .gitignore при проверке снимка, включая новые пути.
func (t *headTree) checkPlainPaths(paths []string) error {
	parents := slices.Sorted(maps.Keys(directories(paths)))
	rules := map[string][]ignoreRule{}
	for _, parent := range append([]string{"."}, parents...) {
		inherited := rules[filepath.Dir(parent)]
		if parent != "." && ignoredPath(inherited, parent, true) {
			return errSnapshotPaths
		}
		dir, err := openDirectory(filepath.Join(t.w.repo, parent))
		if errors.Is(err, os.ErrNotExist) {
			rules[parent] = inherited
			continue
		}
		if err != nil {
			return errSnapshotPaths
		}
		nested, err := repositoryDirectory(dir)
		if err == nil && !nested {
			rules[parent], err = plainRules(dir, parent, inherited)
		}
		dir.Close()
		if err != nil || nested {
			return errSnapshotPaths
		}
	}
	for _, name := range paths {
		if ignoredPath(rules[filepath.Dir(name)], name, false) {
			return errSnapshotPaths
		}
	}
	return nil
}

// diff и patch входят в macOS. Передаем patch явный исходный файл, а результат
// читаем из stdout. Воспроизведенное дерево проверяет общий verifyTree.
func (w *workflow) plainPatch(attempt string, original, files sourceFiles) ([]byte, sourceFiles, error) {
	var patch bytes.Buffer
	replayed := maps.Clone(original)
	env := []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "TMPDIR=" + attempt}
	var empty string
	for _, name := range slices.Sorted(maps.Keys(files)) {
		old, exists := original[name]
		if exists && bytes.Equal(old.data, files[name].data) {
			continue
		}
		start := patch.Len()
		before, after := "baseline/"+name, "tree/"+name
		fmt.Fprintf(&patch, "diff --git %s %s\n", before, after)
		if !exists {
			patch.WriteString("new file mode 100644\n")
			before = "/dev/null"
		}
		if patch.Len() > w.config.outputLimit {
			return nil, nil, errSnapshotLimit
		}
		if !exists && len(files[name].data) == 0 {
			replayed[name] = sourceFile{mode: 0644}
			continue
		}
		// Табуляция отделяет имена с пробелами от необязательной метки времени.
		diff, err := runProcess(w.ctx, []string{"/usr/bin/diff", "-au", "-L", before + "\t", "-L", after + "\t", before, after},
			attempt, w.config.timeout, w.config.outputLimit-patch.Len(), nil, env, false)
		if err != nil || diff.code != 1 || len(diff.stderr) != 0 || !bytes.HasPrefix(diff.stdout, []byte("--- ")) {
			return nil, nil, errors.Join(err, errors.New("cannot create folder patch"))
		}
		patch.Write(diff.stdout)
		if !exists {
			if empty == "" {
				empty = "empty"
				if err := writeDurable(filepath.Join(attempt, empty), nil); err != nil {
					return nil, nil, err
				}
				defer os.Remove(filepath.Join(attempt, empty))
			}
			before, old.mode = empty, 0644
		}
		result, err := runProcess(w.ctx, []string{"/usr/bin/patch", "-u", "-s", "-f", "-F", "0", "-o", "-", before},
			attempt, w.config.timeout, w.config.inputLimit, patch.Bytes()[start:], env, false)
		if err != nil || result.code != 0 || len(result.stderr) != 0 {
			return nil, nil, errors.Join(err, errors.New("cannot replay folder patch"))
		}
		replayed[name] = sourceFile{mode: old.mode, data: result.stdout}
	}
	return patch.Bytes(), replayed, nil
}

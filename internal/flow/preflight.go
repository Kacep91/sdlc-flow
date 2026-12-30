package flow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
)

var pythonExecutableName = regexp.MustCompile(`^python(?:3(?:\.[0-9]+)?)?$`)

func builtinProbe(argv []string) *checkProbe {
	name := filepath.Base(argv[0])
	switch {
	case nodeTestArgs(argv):
		return &checkProbe{argv: argv, fixture: "empty"}
	case name == "true" || name == "false":
		code := 0
		if name == "false" {
			code = 1
		}
		return &checkProbe{argv: argv[:1], fixture: "empty", exitCode: code}
	case name == "npm" || name == "npm-cli.js":
		if len(argv) >= 3 && (argv[1] == "run" || argv[1] == "run-script") {
			return &checkProbe{argv: []string{argv[0], argv[1], "sdlc-probe"}, fixture: "npm-script"}
		}
		if len(argv) >= 2 && argv[1] == "test" {
			return &checkProbe{argv: []string{argv[0], "test"}, fixture: "npm-script"}
		}
	case pythonExecutableName.MatchString(name):
		i := pythonOptionsEnd(argv)
		if args := argv[i:]; len(args) >= 2 {
			prefix := slices.Clone(argv[:i])
			switch {
			case args[0] == "-c" && slices.Contains(prefix, "-I") && slices.Contains(prefix, "-B") && slices.Contains(prefix, "-S"):
				return &checkProbe{argv: append(prefix, "-c", "pass"), fixture: "empty"}
			case args[0] == "-m" && args[1] == "unittest":
				return &checkProbe{argv: append(prefix, "-m", "unittest", "discover", "-s", ".", "-p", "test_sdlc_probe.py"), fixture: "python-unittest"}
			}
		}
	}
	return nil
}

func pythonOptionsEnd(argv []string) int {
	i := 1
	for i < len(argv) && slices.Contains([]string{"-I", "-B", "-S", "-E", "-s", "-u", "-O", "-OO", "-q", "-v", "-b", "-bb"}, argv[i]) {
		i++
	}
	return i
}

func checkMode(argv []string) []string {
	name := filepath.Base(argv[0])
	if len(argv) < 2 || name == "true" || name == "false" {
		return nil
	}
	if pythonExecutableName.MatchString(name) {
		i := pythonOptionsEnd(argv)
		if i == len(argv) {
			return argv[1:i]
		}
		if argv[i] == "-m" && i+1 < len(argv) {
			return argv[1 : i+2]
		}
		return argv[1 : i+1]
	}
	return argv[1:2]
}

func probeFixture(checkArgv []string, probe *checkProbe) (sourceFiles, bool) {
	if probe == nil {
		return nil, false
	}
	isNpm := func(executable string) bool {
		base := filepath.Base(executable)
		return base == "npm" || base == "npm-cli.js"
	}
	npm := isNpm(checkArgv[0]) || isNpm(probe.argv[0])
	if npm && probe.fixture != "npm-script" {
		return nil, false
	}
	mode := checkMode(checkArgv)
	if !slices.Equal(mode, checkMode(probe.argv)) {
		return nil, false
	}
	pythonUnittest := pythonExecutableName.MatchString(filepath.Base(checkArgv[0])) && len(mode) >= 2 &&
		slices.Equal(mode[len(mode)-2:], []string{"-m", "unittest"})
	if pythonUnittest != (probe.fixture == "python-unittest") {
		return nil, false
	}
	switch probe.fixture {
	case "empty":
		return sourceFiles{}, true
	case "python-unittest":
		return sourceFiles{"test_sdlc_probe.py": {mode: 0644, data: []byte("import unittest\n\nclass Probe(unittest.TestCase):\n    def test_probe(self):\n        self.assertEqual(1, 1)\n")}}, true
	case "npm-script":
		if !npm || probe.exitCode != 0 || len(checkArgv) < 2 {
			return nil, false
		}
		switch checkArgv[1] {
		case "run", "run-script":
			if len(checkArgv) < 3 || !slices.Equal(probe.argv[1:], []string{checkArgv[1], "sdlc-probe"}) {
				return nil, false
			}
		case "test":
			if !slices.Equal(probe.argv[1:], []string{"test"}) {
				return nil, false
			}
		default:
			return nil, false
		}
		return sourceFiles{
			"package.json": {mode: 0644, data: []byte(`{"private":true,"scripts":{"sdlc-probe":"node probe.js","test":"node probe.js"}}`)},
			"probe.js":     {mode: 0644, data: []byte("process.exit(0)\n")},
		}, true
	}
	return nil, false
}

func (w *workflow) preflightChecks(parent string) (issue string, err error) {
	if linuxPatchOnly {
		return "", errors.Join(checkLinuxProfile(w.config), w.ctx.Err())
	}
	root, err := os.MkdirTemp(parent, ".sdlc-preflight-")
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(root)) }()
	// Параллельно запускаем проверки только на доверенных фикстурах, каждую в своей песочнице.
	// Если ошибок несколько, возвращаем первую по порядку проверок в конфиге
	for first := 0; first < len(w.config.checks); first += 2 {
		batch := w.config.checks[first:min(first+2, len(w.config.checks))]
		var results [2]struct {
			issue string
			err   error
		}
		var group sync.WaitGroup
		for i, entry := range batch {
			group.Go(func() {
				results[i].issue, results[i].err = w.probeCheck(root, first+i, entry)
			})
		}
		group.Wait()
		for _, result := range results {
			if result.err != nil || result.issue != "" {
				return result.issue, result.err
			}
		}
	}
	return "", nil
}

func (w *workflow) probeCheck(root string, i int, entry check) (string, error) {
	if err := w.ctx.Err(); err != nil {
		return "", err
	}
	if entry.structural() {
		if entry.probe != nil || entry.oldCode {
			return "incompatible", nil
		}
		return "", nil
	}
	if len(entry.argv) == 0 || filepath.Base(entry.argv[0]) == "sdlc" {
		return "incompatible", nil
	}
	executable, err := checkExecutable(entry.argv[0])
	if err != nil {
		return "check", nil
	}
	probe := entry.probe
	if probe == nil {
		probe = builtinProbe(entry.argv)
	}
	fixture, ok := probeFixture(entry.argv, probe)
	if !ok {
		return "incompatible", nil
	}
	probeExecutable, err := checkExecutable(probe.argv[0])
	if err != nil || probeExecutable != executable {
		return "incompatible", nil
	}
	probeCheck := check{argv: append([]string{probeExecutable}, probe.argv[1:]...)}
	if nodeTestArgs(entry.argv) || nodeTestArgs(probe.argv) || nodeTestArgs(probeCheck.argv) {
		if !nodeTestArgs(entry.argv) || !nodeTestArgs(probe.argv) || !nodeTestArgs(probeCheck.argv) || probe.fixture != "empty" || probe.exitCode != 0 {
			return "incompatible", nil
		}
	}
	candidate := filepath.Join(root, fmt.Sprintf("tree-%d", i))
	if err = materialize(candidate, fixture); err != nil {
		return "", err
	}
	scratch := filepath.Join(root, fmt.Sprintf("artifacts-%d", i))
	result, err := w.check(candidate, scratch, probeCheck)
	if ctxErr := w.ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if err != nil || result.code != probe.exitCode {
		return "incompatible", nil
	}
	return "", nil
}

package flow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"sdlc-flow/internal/projectpath"
)

type processResult struct {
	started        bool
	startAttempted bool
	startAgain     bool
	code           int
	stdout, stderr []byte
	failedPath     string // Точный путь от встроенной проверки. Не извлекаем его из вывода команд
}

type processOutput struct {
	name string
	data []byte
	err  error
}

var startProcess = (*exec.Cmd).Start

func runProcess(ctx context.Context, argv []string, cwd string, timeout time.Duration, limit int, data []byte, env []string, checkReceipt bool) (processResult, error) {
	var result processResult
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	processError := func() error {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errors.New("process timed out")
		}
		return ctx.Err()
	}
	if err := processError(); err != nil {
		return result, err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = cwd, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	pipes := map[string][2]*os.File{}
	add := func(name string) error {
		r, w, err := os.Pipe()
		if err == nil {
			pipes[name] = [2]*os.File{r, w}
		}
		return err
	}
	defer func() {
		for _, p := range pipes {
			p[0].Close()
			p[1].Close()
		}
	}()
	for _, name := range []string{"stdout", "stderr"} {
		if err := add(name); err != nil {
			return result, err
		}
	}
	cmd.Stdout, cmd.Stderr = pipes["stdout"][1], pipes["stderr"][1]
	if data != nil {
		if err := add("stdin"); err != nil {
			return result, err
		}
		cmd.Stdin = pipes["stdin"][0]
	}
	if checkReceipt {
		if err := add("receipt"); err != nil {
			return result, err
		}
		cmd.ExtraFiles = []*os.File{pipes["receipt"][1]}
		cmd.Env = append(slices.Clone(env), "SDLC_CHECK_RECEIPT_FD=3")
	}
	if err := processError(); err != nil {
		return result, err
	}
	result.startAttempted = true
	if err := startProcess(cmd); err != nil {
		result.startAgain = errors.Is(err, syscall.EAGAIN)
		return result, err
	}
	result.started = true
	kill := func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	defer kill()
	done := make(chan processOutput, len(pipes)+1)
	var count atomic.Int64
	for name, p := range pipes {
		if name == "stdin" {
			p[0].Close()
			go func() {
				_, err := p[1].Write(data)
				if errors.Is(err, syscall.EPIPE) {
					err = errors.New("process closed stdin before consuming its input")
				}
				_ = p[1].Close()
				done <- processOutput{name: name, err: err}
			}()
			continue
		}
		p[1].Close()
		go func() {
			var out []byte
			buf := make([]byte, 65536)
			for {
				n, err := p[0].Read(buf)
				if n > 0 {
					if count.Add(int64(n)) > int64(limit) {
						done <- processOutput{name: name, err: errors.New("process output limit exceeded")}
						return
					}
					out = append(out, buf[:n]...)
				}
				if err != nil {
					if errors.Is(err, io.EOF) {
						err = nil
					}
					done <- processOutput{name: name, data: out, err: err}
					return
				}
			}
		}()
	}
	go func() {
		err := cmd.Wait()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = nil
		}
		done <- processOutput{name: "wait", err: err}
	}()
	remaining := len(pipes) + 1
	var finalErr error
	var receipt []byte
	for remaining > 0 && finalErr == nil {
		select {
		case <-ctx.Done():
			finalErr = processError()
		case event := <-done:
			remaining--
			finalErr = event.err
			switch event.name {
			case "stdout":
				result.stdout = event.data
			case "stderr":
				result.stderr = event.data
			case "receipt":
				receipt = event.data
			}
		}
	}
	if finalErr == nil {
		finalErr = processError()
	}
	if finalErr != nil {
		kill()
		for _, p := range pipes {
			p[0].Close()
			p[1].Close()
		}
		for range remaining {
			<-done
		}
		return result, finalErr
	}
	if checkReceipt && string(receipt) != "exec\n" {
		return result, errors.New("sandbox did not confirm check execution")
	}
	status := cmd.ProcessState.Sys().(syscall.WaitStatus)
	result.code = status.ExitStatus()
	if status.Signaled() {
		result.code = -int(status.Signal())
	}
	return result, nil
}

const gitCommand = "/usr/bin/git"

func gitArgs(args ...string) []string {
	return append([]string{gitCommand, "--literal-pathspecs", "-c", "core.fsmonitor=false"}, args...)
}

func gitEnv(cwd string) []string {
	return []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_CEILING_DIRECTORIES=" + filepath.Dir(cwd)}
}

const replayHelper = "--sdlc-replay-apply"

func replayApply() error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return err
	}
	candidate := filepath.Dir(cwd)
	revision := filepath.Dir(candidate)
	if filepath.Base(cwd) != "replay" || !strings.HasPrefix(filepath.Base(candidate), "candidate-") || !strings.HasPrefix(filepath.Base(revision), "revision-") {
		return errors.New("git replay helper requires a private replay directory")
	}
	out, err := openPrivate(filepath.Dir(revision))
	if err != nil {
		return err
	}
	out.Close()
	dir, err := openDirectory(cwd)
	if err != nil {
		return err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return errors.New("git replay directory is not owned")
	}
	git, err := trustedExecutable(gitCommand, []string{"/usr/bin"})
	if err != nil {
		return err
	}
	syscall.Umask(0022)
	return syscall.Exec(git, gitArgs("apply", "--no-index", "--whitespace=nowarn", "-p1", "-"), gitEnv(cwd))
}

var runtimeBins = []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin"}
var runtimeRoots = []string{"/System/Library", "/usr/bin", "/bin", "/usr/lib", "/usr/libexec", "/Library/Developer/CommandLineTools", "/opt/homebrew/bin", "/opt/homebrew/opt", "/opt/homebrew/Cellar", "/usr/local/bin", "/usr/local/lib", "/usr/local/Cellar", "/Library/Frameworks/Python.framework"}

const checkExec = `
import os, sys
fd = int(os.environ.pop('SDLC_CHECK_RECEIPT_FD'))
os.set_inheritable(fd, False)
os.write(fd, b'exec\n')
try:
    os.execv(sys.argv[1], sys.argv[1:])
except BaseException:
    os.write(fd, b'failed\n')
    raise
`

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && syscall.Access(path, 1) == nil
}

func trustedExecutable(path string, roots []string) (string, error) {
	if !executable(path) {
		return "", fmt.Errorf("check executable is unavailable: %s", pythonRepr(path))
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(resolved) || !executable(resolved) {
		return "", fmt.Errorf("check executable is unavailable: %s", pythonRepr(path))
	}
	for _, root := range roots {
		if projectpath.Under(resolved, root) {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("check executable is outside sandbox runtime: %s", resolved)
}

func checkExecutable(name string) (string, error) {
	if name == "python" {
		name = "python3"
	}
	if filepath.IsAbs(name) {
		return trustedExecutable(name, runtimeRoots)
	}
	if filepath.Base(name) == name {
		for _, dir := range runtimeBins {
			path := filepath.Join(dir, name)
			if executable(path) {
				return trustedExecutable(path, runtimeRoots)
			}
		}
	}
	return "", fmt.Errorf("check executable is unavailable: %s", pythonRepr(name))
}

func checkProfile(repo, agent, pi, candidate, scratch string) (string, error) {
	clauses := func(kind string, paths ...string) string {
		var result []string
		for _, p := range paths {
			result = append(result, "("+kind+" "+string(appendString(nil, p))+")")
		}
		return strings.Join(result, " ")
	}
	for _, path := range []string{repo, agent, pi, candidate, scratch} {
		if !filepath.IsAbs(path) || !utf8.ValidString(path) {
			return "", errors.New("invalid sandbox path")
		}
	}
	access := append(slices.Clone(runtimeRoots), candidate, scratch)
	return strings.Join([]string{
		`(version 1) (deny default) (import "dyld-support.sb")`,
		"(allow process-exec file-map-executable " + clauses("subpath", runtimeRoots...) + ")",
		"(deny process-fork)",
		"(allow file-read* file-test-existence " + clauses("subpath", access...) + ")",
		"(allow file-read-metadata file-test-existence " + clauses("path-ancestors", access...) + ")",
		"(allow file-read* file-test-existence " + clauses("literal", "/dev/null", "/dev/random", "/dev/urandom") + ")",
		"(allow file-write* " + clauses("subpath", scratch) + ")",
		"(deny file-read* file-test-existence file-map-executable " + clauses("subpath", repo, agent, pi) + ")",
		"(deny network*)",
	}, "\n"), nil
}

var nodeTestSummary = regexp.MustCompile(`(?m)^(?:ℹ|#) tests ([0-9]+)\n(?:ℹ|#) suites [0-9]+\n(?:ℹ|#) pass ([0-9]+)\n(?:ℹ|#) fail ([0-9]+)\n(?:ℹ|#) cancelled ([0-9]+)\n(?:ℹ|#) skipped [0-9]+\n(?:ℹ|#) todo [0-9]+\n(?:ℹ|#) duration_ms [0-9]+(?:\.[0-9]+)?$`)

func nodeTestsPassed(stdout []byte) bool {
	summaries := nodeTestSummary.FindAllSubmatch(stdout, -1)
	if len(summaries) == 0 {
		return false
	}
	last := summaries[len(summaries)-1]
	return last[1][0] != '0' && last[2][0] != '0' && string(last[3]) == "0" && string(last[4]) == "0"
}

func nodeTestArgs(argv []string) bool {
	return len(argv) == 3 && filepath.Base(argv[0]) == "node" && argv[1] == "--test" && argv[2] == "--test-isolation=none"
}

func runCheck(ctx context.Context, candidate, scratch, profile string, argv []string, timeout time.Duration, limit int) (processResult, error) {
	if linuxPatchOnly {
		return processResult{}, errLinuxCheck
	}
	sandbox := "/usr/bin/sandbox-exec"
	if !executable(sandbox) {
		return processResult{}, errors.New("sandbox-exec is required; checks never run without it")
	}
	python, err := checkExecutable("python")
	if err != nil {
		return processResult{}, fmt.Errorf("check launcher Python unavailable: %w", err)
	}
	target, err := checkExecutable(argv[0])
	if err != nil {
		return processResult{}, err
	}
	env := []string{"PATH=" + strings.Join(runtimeBins, ":"), "HOME=/var/empty", "LC_ALL=C", "PYTHONDONTWRITEBYTECODE=1",
		"PYTHONNOUSERSITE=1", "TMPDIR=" + scratch, "SDLC_ARTIFACTS=" + scratch}
	if nodeTestArgs(argv) {
		node, err := checkExecutable("node")
		if err != nil || target != node || filepath.Base(target) != "node" {
			return processResult{}, errors.New("untrusted Node test executable")
		}
		env = append(env, "OPENSSL_CONF=/dev/null")
		for _, name := range []string{"hw.pagesize_compat", "hw.machine", "kern.ostype", "kern.osrelease", "kern.version", "kern.hostname"} {
			profile += "\n(allow sysctl-read (sysctl-name \"" + name + "\"))"
		}
	}
	command := append([]string{sandbox, "-p", profile, python, "-I", "-B", "-S", "-c", checkExec, target}, argv[1:]...)
	return runProcess(ctx, command, candidate, timeout, limit, nil, env, true)
}

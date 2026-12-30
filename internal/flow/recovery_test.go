package flow

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestRecoveryParallelAuthors(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	fd, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	journal := &runJournal{runDirectory: &runDirectory{dir: fd}}
	lease, err := journal.lease()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := journal.journal("run", "started", object{"revision": 1, "attempt_id": "run"}); err != nil {
		t.Fatal(err)
	}
	w := workflow{
		ctx: context.Background(), directory: journal, out: dir, revision: 1,
		activeAuthors: map[string]step{}, current: sourceFiles{}, piUsage: &piUsage{models: map[string]piTotals{}},
		config: &config{timeout: 5 * time.Second, inputLimit: 65536, outputLimit: 65536, roles: map[string]object{}, writePaths: map[string][]string{}}}
	for _, role := range []string{"code", "tests"} {
		w.config.roles[role] = object{"provider": "fixture", "model": role}
		w.config.writePaths[role] = []string{role + ".py"}
	}
	var code, tests atomic.Int32
	original := startProcess
	defer func() { startProcess = original }()
	startProcess = func(cmd *exec.Cmd) error {
		role := cmd.Args[slices.Index(cmd.Args, "--model")+1]
		if role == "code" && code.Add(1) == 1 {
			return &os.PathError{Op: "fork", Path: "fixture", Err: syscall.EAGAIN}
		}
		if role == "tests" {
			tests.Add(1)
		}
		answer := object{"status": "ok", "files": []object{{"path": role + ".py", "text": role + " result"}}}
		message := object{"role": "assistant", "provider": "fixture", "model": role, "stopReason": "stop", "content": []object{{"type": "text", "text": string(jsonBytes(answer))}}}
		stream := ""
		for _, event := range []object{{"type": "session"},
			{"type": "agent_start"},
			{"type": "message_end", "message": message},
			{"type": "agent_end", "willRetry": false},
			{"type": "agent_settled", "aborted": false}} {
			stream += string(jsonBytes(event)) + "\n"
		}
		cmd.Path, cmd.Err = "/bin/sh", nil
		cmd.Args = []string{cmd.Path, "-c", `/bin/cat >/dev/null; printf '%s' "$1"`, "fixture", stream}
		return cmd.Start()
	}
	if err := w.authors(object{}, false); err != nil {
		t.Fatal(err)
	}
	if code.Load() != 2 || tests.Load() != 1 || w.piUsage.total.calls != 2 || string(w.current["tests.py"].data) != "tests result" ||
		string(w.current["code.py"].data) != "code result" {
		t.Fatalf("starts %d/%d, calls %d, files %v", code.Load(), tests.Load(), w.piUsage.total.calls, w.current)
	}
	file, err := os.Open(filepath.Join(dir, journalName))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	var retried []string
	for {
		var row object
		if err := decoder.Decode(&row); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if row["start_retry"] == true {
			retried = append(retried, str(row["stage"])+":"+str(row["event"]))
		}
	}
	if !slices.Equal(retried, []string{"code:finished"}) {
		t.Fatalf("unexpected retry records: %v", retried)
	}
}

func TestRecoveryStartLimits(t *testing.T) {
	for _, tc := range []struct {
		name, role      string
		attempts, calls int
	}{
		{"again", "code", 2, 0},
		{"cancel", "code", 1, 0},
		{"deadline", "code", 1, 0},
		{"denied", "code", 1, 0},
		{"review", "review", 1, 0},
		{"started", "code", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := workflow{config: &config{timeout: time.Second, outputLimit: 1024}, piUsage: &piUsage{}}
			if tc.name == "deadline" {
				w.config.timeout = 10 * time.Millisecond
			}
			original := startProcess
			defer func() { startProcess = original }()
			attempts := 0
			startProcess = func(cmd *exec.Cmd) error {
				attempts++
				switch tc.name {
				case "started":
					return cmd.Start()
				case "denied":
					return syscall.EACCES
				case "cancel":
					cancel()
				case "deadline":
					time.Sleep(30 * time.Millisecond)
				}
				return syscall.EAGAIN
			}
			result, err := w.invokeRole(ctx, step{stage: tc.role}, invocation{argv: []string{"/usr/bin/false"}})
			if err == nil || attempts != tc.attempts || w.piUsage.total.calls != tc.calls || (result.process["start_retry"] == true) != (tc.attempts == 2) {
				t.Fatalf("attempts %d, calls %d, result %+v, error %v", attempts, w.piUsage.total.calls, result, err)
			}
			if tc.name == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}

package flow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestApplyJournal(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason, content string
	}{
		{"default", "ok", "", "updated"},
		{"patch only", "ok", "", "old"},
		{"cancel after publish", "unknown", "", "old"},
		{"cancel during apply", "ok", "", "updated"},
		{"conflict", "stopped", "apply_conflict", "concurrent"},
		{"commit failure", "stopped", "apply_conflict", "old"},
		{"partial rollback", "unknown", "apply_partial", "concurrent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name != "patch only" && tc.name != "cancel after publish" {
				requireProjectApply(t)
			}
			w, files := applyFixture(t)
			w.patchOnly = tc.name == "patch only"
			w.piUsage, w.revision = &piUsage{}, 1
			d := terminalJournal(t)
			w.directory, w.out = d, d.dir.Name()
			lease, err := d.lease()
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			if err = d.setPhase("open"); err != nil {
				t.Fatal(err)
			}
			if err = d.journal("run", "started", object{"revision": 1, "attempt_id": "run", "apply_changes": !w.patchOnly}); err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{"tree", "replay"} {
				if err = materialize(filepath.Join(w.out, dir), files); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w.ctx = ctx
			d.progress = func(e stageEvent) {
				if e.stage == "publish" && !e.start && tc.name == "cancel after publish" {
					cancel()
				}
				if e.stage == "apply" && e.start {
					if tc.name == "conflict" {
						folderWrite(t, w.repo, "a", "concurrent")
					}
					if tc.name != "default" {
						cancel()
					}
				}
			}
			// Имитируем сбой при последней проверке HEAD, когда файлы уже заменены
			path := filepath.Join(w.repo, "a")
			if tc.name == "commit failure" || tc.name == "partial rollback" {
				start := startProcess
				defer func() { startProcess = start }()
				startProcess = func(cmd *exec.Cmd) error {
					if data, _ := os.ReadFile(path); string(data) == "updated" {
						if tc.name == "partial rollback" {
							folderWrite(t, w.repo, "a", "concurrent")
							return errors.New("private error")
						}
						// Неверная фаза нужна, чтобы commit вернул ошибку при завершении запуска
						if err := d.setPhase("invalid"); err != nil {
							t.Fatal(err)
						}
					}
					return start(cmd)
				}
			}
			err = w.publish(w.out, files, []byte("patch"), nil, object{"candidate_attempt": 2, "artifact_dir": "private"})
			if tc.name != "default" && !w.patchOnly && ctx.Err() == nil {
				t.Fatal("cancellation was not triggered")
			}
			if tc.name == "commit failure" {
				if restoreErr := d.setPhase("closed"); restoreErr != nil {
					t.Fatal(restoreErr)
				}
			}
			var stopped *stoppedError
			if (err == nil) != (tc.status == "ok") || errors.As(err, &stopped) != (tc.status == "stopped") ||
				errors.Is(err, errApplyPartial) != (tc.reason == "apply_partial") || errors.Is(err, context.Canceled) != (tc.name == "cancel after publish") {
				t.Fatalf("unexpected publication result: %v", err)
			}
			summary := ""
			if err != nil {
				summary = err.Error()
			}
			if status, err := w.finishRun(tc.status, summary); err != nil || status != tc.status {
				t.Fatalf("terminal: %s %v", status, err)
			}
			for file, want := range map[string]string{path: tc.content, filepath.Join(w.out, "result.patch"): "patch"} {
				if data, err := os.ReadFile(file); err != nil || string(data) != want {
					t.Fatalf("%s: %q %v", file, data, err)
				}
			}
			data, err := os.ReadFile(filepath.Join(w.out, journalName))
			if err != nil {
				t.Fatal(err)
			}
			lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
			if w.patchOnly || tc.name == "cancel after publish" {
				if len(lines) != 4 {
					t.Fatalf("unexpected apply: %s", data)
				}
			} else {
				ref := object{"revision": 1, "attempt_id": "r1:2", "candidate_attempt": 2, "publish_attempt_id": "r1:1"}
				finished := merge(ref, object{"status": tc.status})
				if tc.reason != "" {
					finished["reason_code"] = tc.reason
				}
				if len(lines) != 6 || !bytes.Equal(lines[3], jsonBytes(journalRow("apply", "started", ref))) ||
					!bytes.Equal(lines[4], jsonBytes(journalRow("apply", "finished", finished))) {
					t.Fatalf("apply records: %s", data)
				}
			}
			var last object
			if err = json.Unmarshal(lines[len(lines)-1], &last); err != nil || last["stage"] != "run" || last["event"] != "finished" ||
				last["status"] != tc.status || last["publish_attempt_id"] != "r1:1" || str(last["reason_code"]) != tc.reason ||
				bytes.Contains(lines[len(lines)-1], []byte("private")) {
				t.Fatalf("terminal record: %s", data)
			}
		})
	}
}

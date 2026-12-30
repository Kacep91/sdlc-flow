package flow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func prepareDeferredRetry(t *testing.T, w *workflow) *os.File {
	t.Helper()
	d := terminalJournal(t)
	if err := d.dir.Chmod(0700); err != nil {
		t.Fatal(err)
	}
	out, err := filepath.EvalSymlinks(d.dir.Name())
	if err != nil {
		t.Fatal(err)
	}
	lease, err := d.lease()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if w.deferred.claim != nil {
			w.deferred.claim.dir.Close()
		}
		lease.Close()
	})
	w.out, w.directory, w.piUsage = out, d, &piUsage{}
	if err = d.setPhase("open"); err != nil {
		t.Fatal(err)
	}
	if err = d.journal("run", "started", object{"revision": 1, "attempt_id": "run", "apply_changes": false, "retry_sha256": w.deferred.retryHash}); err != nil {
		t.Fatal(err)
	}
	return lease
}

func answeredRun(t *testing.T) *workflow {
	t.Helper()
	old, lease := deferredFixture(t)
	if _, err := old.finishRun("stopped", ""); err != nil {
		t.Fatal(err)
	}
	lease.Close()
	startOutput(t, 0, "1", "ci", "answer", "--out", old.out, "--id", old.question.id)
	return old
}

func deferredRetry(t *testing.T, old *workflow) *workflow {
	t.Helper()
	params := *old.deferred
	params.retryFrom = old.out
	next := &workflow{ctx: t.Context(), revision: 1, deferred: &params}
	next.autoTree = next.openHeadTree(old.autoTree.head)
	return next
}

func claimRetry(t *testing.T, old *workflow) (*workflow, *os.File) {
	t.Helper()
	w := deferredRetry(t, old)
	if err := w.retryDeferred(false); err != nil {
		t.Fatal(err)
	}
	lease := prepareDeferredRetry(t, w)
	if err := w.retryDeferred(true); err != nil {
		t.Fatal(err)
	}
	return w, lease
}

func TestDeferredRetryReleasesAnswerAfterFailure(t *testing.T) {
	old := answeredRun(t)
	for _, outcome := range []string{"unknown", "cancel", "review_reject"} {
		w, lease := claimRetry(t, old)
		wantBusy := busyDeferred
		if linuxPatchOnly {
			wantBusy = unclearDeferred
		}
		if _, diag := startOutput(t, 3, "", "ci", "collect", "--out", old.out); !strings.Contains(diag, string(wantBusy)) {
			t.Fatal("не видно, что ответ занят")
		}
		status := "stopped"
		switch outcome {
		case "unknown":
			status = "unknown"
		case "cancel":
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			w.ctx = ctx
		default:
			w.reasonCode = outcome
		}
		if _, err := w.finishRun(status, ""); err != nil {
			t.Fatal(err)
		}
		lease.Close()
		if outcome != "review_reject" {
			startOutput(t, 0, "", "ci", "collect", "--out", old.out)
		}
	}
	if err := deferredRetry(t, old).retryDeferred(false); err != usedDeferred {
		t.Fatal("после отказа ревью ответ остался доступен", err)
	}
	info, err := os.Stat(filepath.Join(old.out, deferredUsedName))
	if err != nil || info.Mode() != 0600 || info.Size() != 0 {
		t.Fatal(info, err)
	}
}

func TestDeferredRetryRequiresLiveLeaseAndRecoversWithoutCollect(t *testing.T) {
	old := answeredRun(t)
	next := deferredRetry(t, old)
	if err := next.retryDeferred(false); err != nil {
		t.Fatal(err)
	}
	prepareDeferredRetry(t, next).Close()
	if err := next.retryDeferred(true); err != unclearDeferred {
		t.Fatal("ответ выдан без блокировки новой папки", err)
	}
	w, lease := claimRetry(t, old)
	info, err := os.Stat(filepath.Join(old.out, deferredClaimName))
	if err != nil || info.Mode() != 0600 {
		t.Fatal(info, err)
	}
	w.deferred.claim.dir.Close()
	lease.Close()
	claimRetry(t, old)
}

func TestDeferredCollectAfterInterruptedRetry(t *testing.T) {
	if linuxPatchOnly {
		t.Skip("local collect does not resolve interrupted retries on Linux")
	}
	for _, outcome := range []string{"interrupted", "unknown", "before_question", "result.patch", deferredName, "stopped", "ok", "missing", "replaced", "lease", "broken"} {
		t.Run(outcome, func(t *testing.T) {
			old := answeredRun(t)
			w, lease := claimRetry(t, old)
			want := usedDeferred
			var err error
			switch outcome {
			case "result.patch", deferredName:
				err = w.directory.writeNew(outcome, 0600, []byte("result"))
			case "interrupted":
				want = ""
			case "before_question":
				want = ""
				err = w.directory.journal("run", "finished", object{"status": "stopped", "reason_code": "question_wait_disabled",
					"deferred_sha256": deferredHash([]byte("question"))})
			case "lease":
				want = unclearDeferred
				if err = w.directory.rename(leaseName, "old-lease"); err == nil {
					err = w.directory.writeNew(leaseName, 0600, nil)
				}
			case "broken":
				want = unclearDeferred
				err = os.WriteFile(filepath.Join(w.out, journalName), []byte("{"), 0600)
			case "missing", "replaced":
				want = unclearDeferred
				err = os.Rename(w.out, w.out+"-old")
				if err == nil && outcome == "replaced" {
					err = os.Mkdir(w.out, 0700)
				}
			default:
				err = w.directory.journal("run", "finished", object{"status": outcome})
				if outcome == "unknown" {
					want = ""
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			// При гибели процесса обе блокировки снимаются без вызова finishRun
			w.deferred.claim.dir.Close()
			lease.Close()
			if want == "" {
				startOutput(t, 0, "", "ci", "collect", "--out", old.out)
				claimRetry(t, old)
				return
			}
			_, diag := startOutput(t, 3, "", "ci", "collect", "--out", old.out)
			if err := deferredRetry(t, old).retryDeferred(false); err != want || !strings.Contains(diag, string(want)) {
				t.Fatal(err, diag)
			}
		})
	}
}

func TestDeferredPendingNoticeDoesNotReopenSending(t *testing.T) {
	if linuxPatchOnly {
		t.Skip("external CI notice channels are disabled on Linux")
	}
	w, lease := deferredFixture(t)
	if _, err := w.finishRun("stopped", ""); err != nil {
		t.Fatal(err)
	}
	lease.Close()
	d := w.directory
	if err := d.gate(func() error {
		q, err := d.deferred()
		if err != nil {
			return err
		}
		sending := object{"id": q.ID, "deferred_sha256": q.binding, "channel": "webhook", "status": "sending", "receipt": object{}}
		if err := d.replace(ciNoticeName, sending); err != nil {
			return err
		}
		return d.writeNew(ciNoticeName+".pending", 0600, []byte("{"))
	}); err != nil {
		t.Fatal(err)
	}
	_, diag := startOutput(t, 3, "", "ci", "notify", "--out", w.out, "--channel=file")
	if !strings.Contains(diag, string(ciUnconfirmed)) {
		t.Fatal("потеряна отметка о попытке отправки")
	}
}

func TestDeferredRetryChecksOriginalDecisionsBeforeClaim(t *testing.T) {
	old := answeredRun(t)
	next := deferredRetry(t, old)
	if err := next.retryDeferred(false); err != nil {
		t.Fatal(err)
	}
	prepareDeferredRetry(t, next)
	d := old.directory
	record, err := d.read(deferredAnswerName, answerFileLimit)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.replace(deferredAnswerName, merge(record, object{"response": object{"text": "другое решение"}})); err != nil {
		t.Fatal(err)
	}
	if err := next.retryDeferred(true); err != invalidDeferred {
		t.Fatal("принята подмена решения", err)
	}
	if err := d.replace(deferredAnswerName, record); err != nil {
		t.Fatal(err)
	}
	next.decisions = nil
	if err := next.retryDeferred(true); err != nil {
		t.Fatal("роль еще не получила решение", err)
	}
}

func TestDeferredReplaceRecoversOnlyPrivatePendingFiles(t *testing.T) {
	for _, name := range []string{deferredAnswerName, ciNoticeName} {
		if name == ciNoticeName && linuxPatchOnly {
			continue
		}
		for _, kind := range []string{"private", "public", "symlink", "hardlink"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				w, lease := deferredFixture(t)
				if _, err := w.finishRun("stopped", ""); err != nil {
					t.Fatal(err)
				}
				lease.Close()
				pending := filepath.Join(w.out, name+".pending")
				target := filepath.Join(w.out, "other")
				if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
				var err error
				switch kind {
				case "symlink":
					err = os.Symlink(target, pending)
				case "hardlink":
					err = os.Link(target, pending)
				default:
					err = os.WriteFile(pending, []byte("{"), 0600)
					if err == nil && kind == "public" {
						err = os.Chmod(pending, 0644)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				want := 3
				if kind == "private" {
					want = 0
				}
				if name == ciNoticeName {
					startOutput(t, want, "", "ci", "notify", "--out", w.out, "--channel=file")
				} else {
					startOutput(t, want, "1", "ci", "answer", "--out", w.out, "--id", w.question.id)
				}
				if _, err := os.Lstat(pending); errors.Is(err, os.ErrNotExist) != (want == 0) {
					t.Fatal("неверно обработан временный файл", err)
				}
				if data, err := os.ReadFile(target); err != nil || string(data) != "keep" {
					t.Fatal("изменился соседний файл", err)
				}
			})
		}
	}
}

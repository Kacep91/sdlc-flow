package flow

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	deferredName       = "needs-input.json"
	deferredAnswerName = ".deferred-answer.json"
	deferredUsedName   = ".deferred-used"
	deferredTTL        = 24 * time.Hour
	deferredLimit      = 3
)

type deferredError string

func (e deferredError) Error() string { return string(e) }

const (
	invalidDeferred = deferredError("Не удалось подтвердить остановку с вопросом. Проверьте папку прошлого запуска и журнал")
	expiredDeferred = deferredError("Срок ответа истек. Запустите задачу заново")
	usedDeferred    = deferredError("Ответ уже использован для нового запуска")
	invalidResponse = deferredError("Укажите текст ответа или один из вариантов вопроса")
)

type deferredRun struct {
	retryFrom, taskHash, profileHash string
	restart                          bool
	retryHash                        string
	claim                            *runDirectory
}

type deferredQuestion struct {
	ID, Head, Stage       string
	Question              roleQuestion
	taskHash, profileHash string
	checkpointHash        string
	deadline              int
	binding               string
	decisions             []object
}

func isFlowRole(role string) bool { return role == "extra_review" || slices.Contains(roles, role) }

func deferredHash(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func deferredBinding(record object, decisions []object) string {
	return deferredHash(jsonBytes(object{"record": record, "decisions": decisions}))
}

func (w *workflow) writeRunFinish(row object) error {
	d, q := w.directory, w.question
	if w.deferred == nil || row["status"] != "stopped" || row["reason_code"] != "question_wait_disabled" ||
		q == nil || !hasText(q.question.text) || !q.opened.IsZero() || q.revision != 1 || w.revision != 1 || q.amendmentID != "" ||
		!isFlowRole(q.stage) || len(w.decisions) >= deferredLimit {
		return d.durableRow(row, nil)
	}
	// Уточнения не переносятся в новый запуск, даже если на момент остановки их еще разбирали
	amended, err := d.exists(inboxName)
	if err != nil {
		return invalidDeferred
	}
	if amended {
		return d.durableRow(row, nil)
	}
	q.deadline = time.Now().Add(deferredTTL)
	record := merge(q.record(), object{"stage": q.stage, "head": w.autoTree.head,
		"task_sha256": w.deferred.taskHash, "profile_sha256": w.deferred.profileHash})
	checkpoint, err := w.saveCheckpoint(d.runDirectory)
	if err != nil {
		return err
	}
	if checkpoint != "" {
		record["checkpoint_sha256"] = checkpoint
	}
	row["deferred_sha256"] = deferredBinding(record, w.decisions)
	return d.durableRow(row, func() error {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if exists, err := d.exists(deferredName); err != nil || exists {
			return invalidDeferred
		}
		if err := d.replace(deferredName, record); err != nil {
			// Если после переименования не удалось синхронизировать папку, журнал тоже откатится
			d.unlink(deferredName)
			d.sync()
			return deferredError("Не удалось сохранить вопрос. Проверьте права на папку запуска и свободное место")
		}
		return nil
	})
}

func (d *runDirectory) deferredHistory() ([]object, error) {
	raw, err := d.readWithMode(askDecisionsName, deferredLimit*(questionFileLimit+answerFileLimit+512), 0600)
	if err != nil || raw == nil {
		return nil, err
	}
	items, ok := raw["decisions"].([]any)
	if !ok || len(raw) != 1 || len(items) >= deferredLimit {
		return nil, invalidDeferred
	}
	var decisions []object
	for _, item := range items {
		entry, err := fields(item, "id stage revision question choices response", "decision")
		revision, _ := integer(entry["revision"])
		if err != nil || revision != 1 || !amendmentID.MatchString(str(entry["id"])) || !isFlowRole(str(entry["stage"])) {
			return nil, invalidDeferred
		}
		question, err := parseQuestion(object{"status": "question", "question": entry["question"], "choices": entry["choices"]})
		response, _ := entry["response"].(object)
		if err != nil || !question.accepts(response) {
			return nil, invalidDeferred
		}
		// Для проверки повтора нужны те же типы, что и у ответа в терминале
		entry["choices"], entry["revision"] = question.choices, revision
		decisions = append(decisions, entry)
	}
	return decisions, nil
}

func (d *runDirectory) deferredStop(binding string) bool {
	f, err := d.file(journalName, os.O_RDONLY)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return false
	}
	tail := make([]byte, min(info.Size(), 64<<10))
	if _, err := f.ReadAt(tail, info.Size()-int64(len(tail))); err != nil || tail[len(tail)-1] != '\n' {
		return false
	}
	tail = tail[:len(tail)-1]
	raw, err := strictJSON(tail[bytes.LastIndexByte(tail, '\n')+1:])
	row, _ := raw.(object)
	revision, _ := integer(row["revision"])
	return err == nil && row["stage"] == "run" && row["event"] == "finished" && row["attempt_id"] == "run" &&
		revision == 1 && row["status"] == "stopped" && row["reason_code"] == "question_wait_disabled" &&
		row["deferred_sha256"] == binding
}

func (d *runDirectory) deferred() (deferredQuestion, error) {
	var q deferredQuestion
	live, err := d.live()
	if err != nil {
		return q, invalidDeferred
	}
	if live {
		return q, deferredError("Дождитесь завершения прошлого запуска")
	}
	if phase, revision, err := d.currentPhase(); err != nil || phase != "closed" || revision != 1 {
		return q, invalidDeferred
	}
	if err := d.recoverDeferred(); err != nil {
		return q, err
	}
	if used, err := d.exists(deferredUsedName); err != nil || used {
		return q, usedDeferred
	}
	for _, name := range []string{questionName, answerName, inboxName} {
		if exists, err := d.exists(name); err != nil || exists {
			return q, invalidDeferred
		}
	}
	record, err := d.readWithMode(deferredName, questionFileLimit+1024, 0600)
	if err != nil || record == nil {
		return q, deferredError("Проверьте, что в папке запуска есть needs-input.json с правами 0600")
	}
	if _, err := optionalFields(record, "id stage attempt_id revision head task_sha256 profile_sha256 deadline_ms question choices", "checkpoint_sha256", "deferred"); err != nil {
		return q, invalidDeferred
	}
	if hash, ok := record["checkpoint_sha256"]; ok {
		q.checkpointHash = str(hash)
		if len(q.checkpointHash) != 64 || !headID.MatchString(q.checkpointHash) {
			return q, invalidDeferred
		}
	}
	q.ID, q.Head, q.Stage = str(record["id"]), str(record["head"]), str(record["stage"])
	q.taskHash, q.profileHash = str(record["task_sha256"]), str(record["profile_sha256"])
	q.deadline, _ = integer(record["deadline_ms"])
	revision, _ := integer(record["revision"])
	attempt := str(record["attempt_id"])
	if !amendmentID.MatchString(q.ID) || !headID.MatchString(q.Head) || !isFlowRole(q.Stage) ||
		revision != 1 || !strings.HasPrefix(attempt, "r1:") || len(attempt) <= 3 || len(q.taskHash) != 64 || len(q.profileHash) != 64 {
		return q, invalidDeferred
	}
	q.Question, err = parseQuestion(object{"status": "question", "question": record["question"], "choices": record["choices"]})
	if err != nil {
		return q, invalidDeferred
	}
	q.decisions, err = d.deferredHistory()
	if err != nil {
		return q, deferredError("Проверьте историю решений в .ask-decisions.json и права 0600")
	}
	q.binding = deferredBinding(record, q.decisions)
	pending := pendingQuestion{id: q.ID, stage: q.Stage, attemptID: attempt, revision: revision}
	if amend, found, err := d.questionAmendment(pending); err != nil || !found || amend != "" || !d.deferredStop(q.binding) {
		return q, invalidDeferred
	}
	now := int(time.Now().UnixMilli())
	if now >= q.deadline {
		return q, expiredDeferred
	}
	if q.deadline-now > int(deferredTTL.Milliseconds()) {
		return q, invalidDeferred
	}
	return q, nil
}

func (q deferredQuestion) accepts(response object) bool {
	return q.Question.accepts(response) && utf8.ValidString(str(response["text"])) && len(jsonBytes(response)) <= answerFileLimit
}

func (d *runDirectory) deferredAnswer(q deferredQuestion) (object, error) {
	now := int(time.Now().UnixMilli())
	if now >= q.deadline {
		return nil, expiredDeferred
	}
	record, err := d.readWithMode(deferredAnswerName, answerFileLimit+512, 0600)
	if err != nil {
		return nil, deferredError("Не удалось прочитать ответ. Проверьте .deferred-answer.json и права 0600")
	}
	if record == nil {
		return nil, nil
	}
	received, ok := integer(record["received_ms"])
	response, _ := record["response"].(object)
	if len(record) != 4 || record["id"] != q.ID || record["deferred_sha256"] != q.binding || !ok ||
		received < q.deadline-int(deferredTTL.Milliseconds()) || received > now || !q.accepts(response) {
		return nil, deferredError("Сохраненный ответ не подходит к вопросу")
	}
	return response, nil
}

func (d *runDirectory) saveDeferredAnswer(q deferredQuestion, response object) error {
	current, err := d.deferred()
	if err != nil {
		return err
	}
	if q.ID != current.ID || q.binding != current.binding || !current.accepts(response) {
		return invalidResponse
	}
	if exists, err := d.exists(deferredAnswerName); err != nil || exists {
		return deferredError("Ответ на этот вопрос уже сохранен")
	}
	now := int(time.Now().UnixMilli())
	if now >= current.deadline {
		return expiredDeferred
	}
	record := object{"id": q.ID, "deferred_sha256": q.binding, "received_ms": now, "response": response}
	if err := d.replace(deferredAnswerName, record); err != nil {
		return deferredError("Не удалось сохранить ответ в папке запуска")
	}
	return nil
}

func (w *workflow) retryDeferred(claim bool) error {
	fd, err := openPrivate(w.deferred.retryFrom)
	if err != nil {
		return deferredError("Проверьте --retry-from. Папка должна принадлежать вам и иметь права 0700")
	}
	d := runDirectory{dir: fd}
	if err := flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fd.Close()
		if err == syscall.EWOULDBLOCK {
			return busyDeferred
		}
		return unclearDeferred
	}
	err = d.gate(func() error {
		q, err := d.deferred()
		if err != nil {
			return err
		}
		if q.Head != w.autoTree.head {
			return deferredError("HEAD изменился. Для --retry-from нужен коммит прошлого запуска")
		}
		if q.taskHash != w.deferred.taskHash || q.profileHash != w.deferred.profileHash {
			return deferredError("Задача или профиль изменились. Передайте те же файлы, что и в прошлом запуске")
		}
		response, err := d.deferredAnswer(q)
		if err != nil {
			return err
		}
		if response == nil {
			return deferredError("Ответ пока не сохранен. Используйте sdlc ci answer или sdlc ci collect")
		}
		decision := merge(q.Question.values(), object{"id": q.ID, "stage": q.Stage, "revision": 1, "response": response})
		decisions := append(q.decisions, decision)
		// При восстановлении роли часть решений временно убирается из w.decisions
		hash := deferredHash(jsonBytes(object{"binding": q.binding, "decisions": decisions}))
		if !claim {
			w.deferred.retryHash = hash
			w.decisions = decisions
			if q.checkpointHash != "" && !w.deferred.restart {
				return w.loadCheckpoint(&d, q)
			}
			return nil
		}
		if hash != w.deferred.retryHash {
			return invalidDeferred
		}
		if err := w.ctx.Err(); err != nil {
			return err
		}
		return w.claimDeferred(&d)
	})
	if err != nil || !claim {
		fd.Close()
	}
	if _, ok := err.(*os.PathError); ok {
		return invalidDeferred
	}
	return err
}

package flow

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	questionName      = "question.json"
	answerName        = ".question-answer.json"
	askDecisionsName  = ".ask-decisions.json"
	questionFileLimit = 16 * 1024
	answerFileLimit   = 4096
)

type roleQuestion struct {
	text    string
	choices []object
}

func parseQuestion(raw object) (roleQuestion, error) {
	q := roleQuestion{text: str(raw["question"]), choices: []object{}}
	invalid := errors.New("invalid question")
	if !hasText(q.text) || len(q.text) > 4096 {
		return q, invalid
	}
	if choices, exists := raw["choices"]; exists {
		if _, err := fields(raw, "status question choices", "question"); err != nil {
			return q, invalid
		}
		items, ok := choices.([]any)
		if !ok || len(items) > 8 {
			return q, invalid
		}
		seen := stringSet{}
		for _, item := range items {
			choice, err := fields(item, "id label", "choice")
			id, label := str(choice["id"]), str(choice["label"])
			if err != nil || !amendmentID.MatchString(id) || seen[id] || !hasText(label) || len(label) > 256 {
				return q, invalid
			}
			seen[id] = true
			q.choices = append(q.choices, choice)
		}
	} else if _, err := fields(raw, "status question", "question"); err != nil {
		return q, invalid
	}
	if len(jsonBytes(q.values())) > questionFileLimit-256 {
		return q, invalid
	}
	return q, nil
}

func (q roleQuestion) values() object {
	return object{"question": q.text, "choices": q.choices}
}

type pendingQuestion struct {
	question             roleQuestion
	id, attemptID, stage string
	amendmentID          string
	revision             int
	opened, deadline     time.Time
}

func (q pendingQuestion) identity() object {
	return object{"id": q.id, "attempt_id": q.attemptID, "revision": q.revision, "deadline_ms": int(q.deadline.UnixMilli())}
}

func (q pendingQuestion) record() object {
	return merge(q.identity(), q.question.values())
}

func (w *workflow) openQuestion(s step, result roleResult) (*pendingQuestion, error) {
	details := result.measurements(s)
	q := &pendingQuestion{question: result.parsed.(roleQuestion), id: rand.Text(),
		attemptID: str(s.ref["attempt_id"]), revision: w.revision, stage: s.stage}
	if s.stage == "amend_analysis" {
		q.amendmentID = str(s.ref["amendment_id"])
	}
	w.question = q
	details["question_id"] = q.id
	if w.questionTimeout == 0 {
		details["reason_code"] = "question_wait_disabled"
		return q, w.finish(s, "question", details)
	}
	err := w.directory.gate(func() error {
		q.opened = time.Now()
		q.deadline = q.opened.Add(w.questionTimeout)
		row := journalRow(s.stage, "finished", s.finishedDetails("question", details))
		return w.directory.durableRow(row, func() error { return w.directory.replace(questionName, q.record()) })
	})
	return q, err
}

func readQuestionAnswer(path string) (object, bool, error) {
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return nil, false, nil
	}
	parent, err := openDirectory(filepath.Dir(path))
	if err != nil {
		return nil, false, err
	}
	defer parent.Close()
	file, err := openAt(parent, filepath.Base(path), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false, err
	}
	if !singleLink(info) || info.Mode().Perm() != 0600 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() || info.Size() > answerFileLimit {
		return nil, false, nil
	}
	data, err := readLimited(file, answerFileLimit, "answer input")
	if len(data) > answerFileLimit {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	value, err := strictJSON(data)
	answer, ok := value.(object)
	if err != nil || !ok || len(answer) != 1 || !(amendmentID.MatchString(str(answer["choiceId"])) || hasText(answer["text"])) {
		return nil, false, nil
	}
	return answer, true, nil
}

func answerCLI(ctx context.Context, args cliArgs) int {
	id := args.values["id"]
	if !amendmentID.MatchString(id) {
		return 2
	}
	answer, valid, err := readQuestionAnswer(args.values["file"])
	if err != nil {
		return 3
	}
	if !valid {
		return 2
	}
	out, err := absolute(args.values["out"])
	if err != nil {
		return 2
	}
	fd, err := openPrivate(out)
	if err != nil {
		return 3
	}
	defer fd.Close()
	d := runDirectory{dir: fd}
	accepted, err := d.receiveAnswer(ctx, id, answer)
	if err != nil {
		return 3
	}
	if !accepted {
		return 2
	}
	return 0
}

func (d *runDirectory) receiveAnswer(ctx context.Context, id string, answer object) (bool, error) {
	accepted := false
	err := d.withGate(func(gate *os.File) error { return waitAmendGate(ctx, gate) }, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		phase, currentRevision, err := d.currentPhase()
		if err != nil || phase != "open" {
			return err
		}
		live, err := d.live()
		if err != nil || !live {
			return err
		}
		record, err := d.read(questionName, questionFileLimit)
		if err != nil || record == nil || str(record["id"]) != id {
			return err
		}
		if _, err = fields(record, "id revision attempt_id deadline_ms question choices", "pending question"); err != nil {
			return err
		}
		revision, revisionOK := integer(record["revision"])
		attemptID := str(record["attempt_id"])
		prefix := fmt.Sprintf("r%d:", revision)
		if !revisionOK || revision != currentRevision || !strings.HasPrefix(attemptID, prefix) || attemptID == prefix {
			return errors.New("invalid question binding")
		}
		q, err := parseQuestion(object{"status": "question", "question": record["question"], "choices": record["choices"]})
		if err != nil || !q.accepts(answer) {
			return err
		}
		exists, err := d.exists(answerName)
		if err != nil || exists {
			return err
		}
		binding := pendingQuestion{id: id, attemptID: attemptID, revision: revision}
		_, confirmed, err := d.questionAmendment(binding)
		if err != nil || !confirmed {
			return err
		}
		deadline, ok := integer(record["deadline_ms"])
		now := int(time.Now().UnixMilli())
		if !ok || now >= deadline {
			return nil
		}
		value := object{"id": id, "revision": revision, "attempt_id": attemptID, "deadline_ms": deadline, "received_ms": now, "response": answer}
		if err = d.replace(answerName, value); err != nil {
			return err
		}
		accepted = true
		return nil
	})
	return accepted, err
}

func (d *runDirectory) questionAmendment(q pendingQuestion) (string, bool, error) {
	var amendID string
	found, err := d.hasJournalRow(func(line []byte) bool {
		value, err := strictJSON(line)
		row, _ := value.(object)
		rev, _ := integer(row["revision"])
		if err != nil || rev != q.revision || row["attempt_id"] != q.attemptID || row["event"] != "finished" ||
			row["status"] != "question" || row["question_id"] != q.id {
			return false
		}
		if q.stage != "" && (row["stage"] != q.stage || row["reason_code"] != "question_wait_disabled") {
			return false
		}
		if row["stage"] == "amend_analysis" {
			amendID = str(row["amendment_id"])
			if !amendmentID.MatchString(amendID) {
				return false
			}
		}
		return true
	})
	return amendID, found, err
}

func amendmentDecisionName(id string) string { return ".amendment-decision-" + id + ".json" }

func (q roleQuestion) accepts(answer object) bool {
	if len(answer) != 1 {
		return false
	}
	if hasText(answer["text"]) {
		return true
	}
	for _, choice := range q.choices {
		if answer["choiceId"] == choice["id"] {
			return true
		}
	}
	return false
}

func (q pendingQuestion) readAnswer(d *runDirectory) (object, int, error) {
	value, err := d.read(answerName, answerFileLimit+512)
	if err != nil {
		return nil, 0, errors.New("cannot read question answer receipt")
	}
	if value == nil {
		return nil, 0, nil
	}
	if _, err = fields(value, "id revision attempt_id deadline_ms received_ms response", "question answer"); err != nil {
		return nil, 0, err
	}
	for key, expected := range q.identity() {
		if !bytes.Equal(jsonBytes(value[key]), jsonBytes(expected)) {
			return nil, 0, errors.New("invalid answer binding")
		}
	}
	received, ok := integer(value["received_ms"])
	response, responseOK := value["response"].(object)
	if !ok || received >= int(q.deadline.UnixMilli()) || !responseOK || !q.question.accepts(response) {
		return nil, 0, errors.New("invalid answer receipt")
	}
	return response, received, nil
}

func (d *runDirectory) askDecisions(revision, limit int) ([]any, error) {
	history, err := d.read(askDecisionsName, limit)
	if err != nil {
		return nil, err
	}
	decisions, ok := history["decisions"].([]any)
	if history != nil && !ok {
		return nil, errors.New("invalid decision history")
	}
	record, err := d.read(questionName, questionFileLimit)
	if err != nil || record == nil {
		return decisions, err
	}
	rev, valid := integer(record["revision"])
	deadline, hasDeadline := integer(record["deadline_ms"])
	if !valid || rev != revision || !hasDeadline {
		return nil, errors.New("invalid pending decision")
	}
	question, err := parseQuestion(object{"status": "question", "question": record["question"], "choices": record["choices"]})
	if err != nil {
		return nil, err
	}
	q := pendingQuestion{question: question, id: str(record["id"]), attemptID: str(record["attempt_id"]), revision: rev, deadline: time.UnixMilli(int64(deadline))}
	amendID, confirmed, err := d.questionAmendment(q)
	if err != nil || !confirmed || amendID != "" {
		return decisions, err
	}
	answer, _, err := q.readAnswer(d)
	if err != nil || answer == nil {
		return decisions, err
	}
	return append(decisions, merge(q.question.values(), object{"id": q.id, "revision": rev, "response": answer})), nil
}

func (w *workflow) awaitQuestion(q *pendingQuestion, stage string) (object, error) {
	if q.opened.IsZero() {
		return nil, w.stopFor("question_wait_disabled", "question needs a decision; start a new run with private question handling enabled")
	}
	if w.directory.prompt != nil {
		w.directory.prompt(q, false)
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		var answer object
		var expired bool
		err := w.directory.gate(func() error {
			var err error
			var received int
			answer, received, err = q.readAnswer(w.directory.runDirectory)
			expired = !time.Now().Before(q.deadline)
			if err == nil && answer != nil {
				answer = merge(q.question.values(), object{"id": q.id, "response": answer})
				if q.amendmentID != "" {
					receipt := object{"amendment_id": q.amendmentID, "revision": q.revision, "attempt_id": q.attemptID, "decision": answer}
					if err = w.directory.replace(amendmentDecisionName(q.amendmentID), receipt); err != nil {
						return err
					}
				} else {
					w.decisions = append(w.decisions, merge(answer, object{"stage": stage, "revision": q.revision}))
					if w.profilePath != "" {
						if err = w.directory.replace(askDecisionsName, object{"decisions": w.decisions}); err != nil {
							return err
						}
					}
				}
				w.answers++
				w.waitMS += max(0, received-int(q.opened.UnixMilli()))
				w.question = nil
				if err = w.directory.unlink(questionName); err != nil {
					return err
				}
				if err = w.directory.unlink(answerName); err != nil {
					return err
				}
			}
			return err
		})
		if err != nil {
			return nil, err
		}
		if err = w.ctx.Err(); err != nil {
			return nil, err
		}
		if answer != nil {
			return answer, nil
		}
		if expired {
			return nil, w.stopFor("question_expired", "question expired; start a new run with the missing decision")
		}
		if w.directory.prompt != nil {
			if err := w.pollTerminalAnswer(q); err != nil {
				return nil, err
			}
		}
		select {
		case <-w.ctx.Done():
			return nil, w.ctx.Err()
		case <-ticker.C:
		}
	}
}

func (w *workflow) questionMetrics() (object, error) {
	wait, answers := w.waitMS, w.answers
	if q := w.question; q != nil && !q.opened.IsZero() {
		end := int(min(time.Now().UnixMilli(), q.deadline.UnixMilli()))
		answer, received, err := q.readAnswer(w.directory.runDirectory)
		if err != nil {
			return nil, err
		}
		if answer != nil {
			answers++
			end = received
		}
		wait += max(0, end-int(q.opened.UnixMilli()))
	}
	return object{"wait_ms": wait, "answers": answers}, nil
}

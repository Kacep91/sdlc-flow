package flow

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	leaseName   = ".amend.lease"
	gateName    = ".amend.gate"
	amendState  = "amend-state.json"
	journalName = "journal.jsonl"
	createFile  = os.O_WRONLY | os.O_CREATE | os.O_EXCL

	timingName    = "timing.jsonl"
	timingMaxRows = 4096
	timingMaxSize = 1 << 20
)

type runJournal struct {
	*runDirectory
	timing   *timingLog
	progress func(stageEvent)
	prompt   func(*pendingQuestion, bool)
}

type timingLog struct {
	file *os.File
	base time.Time
	rows int
	size int
}

func (d *runDirectory) openTiming(base time.Time) *timingLog {
	if base.IsZero() {
		return nil
	}
	f, err := d.file(timingName, createFile|os.O_APPEND)
	if err != nil {
		return nil
	}
	return &timingLog{file: f, base: base}
}

func (t *timingLog) close() {
	if t != nil && t.file != nil {
		_ = t.file.Close()
		t.file = nil
	}
}

func (t *timingLog) sample() int64 {
	if t == nil || t.file == nil {
		return -1
	}
	return max(0, time.Since(t.base).Milliseconds())
}

func (t *timingLog) mark(row object, ms int64) {
	if t == nil || t.file == nil || ms < 0 {
		return
	}
	revision, ok := row["revision"].(int)
	stage, attempt, event := str(row["stage"]), str(row["attempt_id"]), str(row["event"])
	if !ok || revision < 1 || stage == "" || attempt == "" || (event != "started" && event != "finished") {
		return
	}
	// служебные строки не образуют интервал и могут содержать пользовательский ID
	if stage == "amendment" || stage == "revision" {
		return
	}
	line := jsonLine(object{"revision": revision, "stage": stage, "attempt_id": attempt, "event": event, "mono_ms": int(ms)})
	if t.rows >= timingMaxRows || len(line) > timingMaxSize-t.size {
		t.close()
		return
	}
	if _, err := t.file.Write(line); err != nil {
		t.close()
		return
	}
	t.rows++
	t.size += len(line)
}

var amendmentID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func watchSignals() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

func amendmentBytes(id, text string) ([]byte, error) {
	if !amendmentID.MatchString(id) {
		return nil, errors.New("invalid amendment id")
	}
	if !utf8.ValidString(text) {
		return nil, errors.New("amendment text must be UTF-8")
	}
	if len(text) > 4096 {
		return nil, errors.New("amendment text exceeds 4096 UTF-8 bytes")
	}
	return []byte(text), nil
}

func flock(fd *os.File, operation int) error {
	for {
		err := syscall.Flock(int(fd.Fd()), operation)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func (d *runDirectory) lease() (*os.File, error) {
	lease, err := d.file(leaseName, createFile)
	if err != nil {
		return nil, err
	}
	gate, err := d.file(gateName, createFile)
	if err == nil {
		err = gate.Close()
	}
	if err == nil {
		err = flock(lease, syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err == nil {
		err = d.sync()
	}
	if err != nil {
		lease.Close()
		return nil, err
	}
	return lease, nil
}

func (d *runDirectory) gate(transaction func() error) error {
	return d.withGate(func(gate *os.File) error {
		return flock(gate, syscall.LOCK_EX)
	}, transaction)
}

func (d *runDirectory) withGate(lock func(*os.File) error, transaction func() error) error {
	gate, err := d.file(gateName, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer gate.Close()
	if err = lock(gate); err != nil {
		return err
	}
	return transaction()
}

func waitAmendGate(ctx context.Context, gate *os.File) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := flock(gate, syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (d *runDirectory) live() (bool, error) {
	lease, err := d.file(leaseName, os.O_RDONLY)
	if err != nil {
		return false, err
	}
	defer lease.Close()
	return leaseLive(lease)
}

func leaseLive(lease *os.File) (bool, error) {
	err := flock(lease, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}

func (d *runDirectory) read(name string, limit int) (object, error) {
	return d.readWithMode(name, limit, 0)
}

func (d *runDirectory) readWithMode(name string, limit int, mode os.FileMode) (object, error) {
	f, err := d.file(name, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if mode != 0 {
		if info, err := f.Stat(); err != nil || info.Mode() != mode {
			return nil, os.ErrPermission
		}
	}
	data, err := readLimited(f, limit, name)
	if len(data) > limit {
		return nil, fmt.Errorf("run file limit exceeded: %s", name)
	}
	if err != nil {
		return nil, err
	}
	value, err := strictJSON(data)
	if err != nil {
		return nil, err
	}
	obj, ok := value.(object)
	if !ok {
		return nil, fmt.Errorf("invalid run file: %s", name)
	}
	return obj, nil
}

// Под блокировкой никто не пишет в .pending. Перед удалением проверяем, что файл не подменили
func (d *runDirectory) discardPending(name string) error {
	f, err := d.file(name, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode() != 0600 {
		return os.ErrPermission
	}
	temp := name + "." + rand.Text()
	if err = d.renameGuarded(name, temp, false); err != nil {
		return err
	}
	moved, err := d.file(temp, os.O_RDONLY)
	if err == nil {
		defer moved.Close()
		if got, err := moved.Stat(); err == nil && got.Mode() == 0600 && os.SameFile(info, got) {
			return d.unlink(temp)
		}
	}
	return errors.Join(os.ErrPermission, d.renameGuarded(temp, name, false))
}

func (d *runDirectory) replace(name string, value object) error {
	pending := name + ".pending"
	f, err := d.file(pending, createFile)
	if errors.Is(err, os.ErrExist) && (name == deferredAnswerName || name == ciNoticeName) {
		if err = d.discardPending(pending); err != nil {
			return err
		}
		f, err = d.file(pending, createFile)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	defer d.unlink(pending)
	if err = syncWrite(f, jsonLine(value)); err != nil {
		return err
	}
	if err = d.rename(pending, name); err != nil {
		return err
	}
	return d.sync()
}

func (d *runDirectory) currentPhase() (string, int, error) {
	value, err := d.read(amendState, 128)
	if value == nil || err != nil {
		return "", 0, err
	}
	if _, err = optionalFields(value, "phase", "revision", "amend state"); err != nil {
		return "", 0, err
	}
	phase := str(value["phase"])
	if phase != "open" && phase != "closed" {
		return "", 0, errors.New("invalid amend phase")
	}
	revision := 1
	if raw, exists := value["revision"]; exists {
		var ok bool
		if revision, ok = integer(raw); !ok || revision < 1 {
			return "", 0, errors.New("invalid published revision")
		}
	}
	return phase, revision, nil
}

func (d *runDirectory) phase() (string, error) {
	phase, _, err := d.currentPhase()
	return phase, err
}

func (d *runDirectory) setPhase(phase string) error {
	return d.replace(amendState, object{"phase": phase})
}
func journalRow(stage, event string, details object) object {
	return merge(object{"stage": stage, "event": event}, details)
}

func (d *runDirectory) durableRow(row object, commit func() error) error {
	return (&runJournal{runDirectory: d}).durableRow(row, commit)
}

func (d *runJournal) durableRow(row object, commit func() error) error {
	return d.durableRows(commit, row)
}

func (d *runJournal) durableRows(commit func() error, rows ...object) error {
	if d.journalIncomplete {
		return errors.New("incomplete journal record")
	}
	f, err := d.file(journalName, os.O_RDWR|os.O_APPEND|os.O_CREATE)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size > 0 {
		var tail [1]byte
		if _, err = f.ReadAt(tail[:], size-1); err != nil {
			return err
		}
		if tail[0] != '\n' {
			return errors.New("incomplete journal record")
		}
	}
	var lines []byte
	for _, row := range rows {
		lines = append(appendJSON(lines, row), '\n')
	}
	ms := d.timing.sample()
	err = syncWrite(f, lines)
	if err == nil {
		err = d.sync()
	}
	if err == nil && commit != nil {
		err = commit()
	}
	if err != nil {
		d.journalIncomplete = true
		if rollback := f.Truncate(size); rollback != nil {
			return errors.Join(err, rollback)
		}
		if rollback := f.Sync(); rollback != nil {
			return errors.Join(err, rollback)
		}
		d.journalIncomplete = false
		return err
	}
	for _, row := range rows {
		d.timing.mark(row, ms)
		if d.progress != nil {
			d.progress(publicStage(row))
		}
	}
	return nil
}

func (d *runJournal) journal(stage, event string, details object) error {
	return d.durableRow(journalRow(stage, event, details), nil)
}

func (d *runDirectory) hasJournalRow(matches func([]byte) bool) (bool, error) {
	f, err := d.file(journalName, os.O_RDONLY)
	if err != nil {
		return false, err
	}
	defer f.Close()
	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadSlice('\n')
		if err == nil && matches(line[:len(line)-1]) {
			return true, nil
		}
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = reader.ReadSlice('\n')
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func (w *workflow) runFinished(status, summary string, details object) object {
	row := merge(object{"status": status, "revision": w.revision, "attempt_id": "run"}, details)
	row["pi_usage"] = w.piUsage.snapshot(status != "ok")
	if summary != "" {
		row["summary"] = summary
	}
	if w.publication != nil {
		row["publish_attempt_id"] = w.publication["attempt_id"]
	}
	if status == "stopped" && w.reasonCode != "" || status == "unknown" && w.reasonCode == "apply_partial" {
		row["reason_code"] = w.reasonCode
	}
	return journalRow("run", "finished", row)
}

func (w *workflow) finishRun(status, summary string) (string, error) {
	if w.applied {
		return "ok", nil
	}
	terminal := ""
	err := w.directory.gate(func() error {
		if w.ctx.Err() != nil {
			status, summary = "unknown", "interrupted"
		}
		details, proofErr := w.runDetails(status)
		if proofErr == nil && status != "unknown" && w.ctx.Err() != nil {
			status, summary = "unknown", "interrupted"
			details, proofErr = w.runDetails(status)
		}
		if proofErr != nil {
			details, status, summary = nil, "unknown", proofErr.Error()
		}
		if len(w.activeAuthors) != 0 {
			return proofErr
		}
		if err := w.writeRunFinish(w.runFinished(status, summary, details)); err != nil {
			return err
		}
		terminal = status
		return proofErr
	})
	if w.deferred != nil && w.deferred.claim != nil {
		if claimErr := w.finishDeferred(terminal); claimErr != nil {
			return "", claimErr
		}
	}
	return terminal, err
}

package flow

import (
	"bufio"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"syscall"
)

const (
	deferredClaimName = ".deferred-claim.json"
	busyDeferred      = deferredError("Ответ уже занят другим запуском. Дождитесь его завершения")
	unclearDeferred   = deferredError("Не удалось подтвердить результат повторного запуска. Проверьте его журнал и файлы")
)

// Проверяем тот же файл, чей номер сохраняем. Блокировку новой папки берем без ожидания
func (d *runDirectory) retryDirectory() (string, bool) {
	lease, err := d.file(leaseName, os.O_RDONLY)
	if err != nil {
		return "", false
	}
	defer lease.Close()
	var dir, lock syscall.Stat_t
	live, err := leaseLive(lease)
	if err != nil || syscall.Fstat(int(d.dir.Fd()), &dir) != nil || syscall.Fstat(int(lease.Fd()), &lock) != nil {
		return "", false
	}
	return fmt.Sprintf("%d:%d:%d", dir.Dev, dir.Ino, lock.Ino), live
}

func (w *workflow) claimDeferred(old *runDirectory) error {
	id, live := w.directory.retryDirectory()
	if !live || w.out == "" {
		return unclearDeferred
	}
	record := object{"out": w.out, "directory": id, "retry_sha256": w.deferred.retryHash}
	// Если запись прервется до вызова модели, временный файл не помешает повтору
	temp := deferredClaimName + "." + rand.Text()
	if err := old.writeNew(temp, 0600, jsonLine(record)); err != nil {
		return unclearDeferred
	}
	if err := old.renameGuarded(temp, deferredClaimName, false); err != nil {
		old.unlink(temp)
		return unclearDeferred
	}
	if err := old.sync(); err != nil {
		return unclearDeferred
	}
	w.deferred.claim = old
	return nil
}

func (w *workflow) finishDeferred(status string) error {
	old := w.deferred.claim
	defer old.dir.Close()
	w.deferred.claim = nil
	return old.gate(func() error {
		return old.settleDeferred(w.directory.runDirectory, status)
	})
}

func (d *runDirectory) settleDeferred(next *runDirectory, status string) error {
	// Патч мог сохраниться до отмены или ошибки записи последней строки журнала
	used := status == "ok" || status == "stopped"
	for _, name := range []string{"result.patch", deferredName} {
		exists, err := next.exists(name)
		if err != nil {
			return unclearDeferred
		}
		used = used || exists
	}
	if used && (d.writeNew(deferredUsedName, 0600, nil) != nil || d.sync() != nil) {
		return unclearDeferred
	}
	if d.unlink(deferredClaimName) != nil || d.sync() != nil {
		return unclearDeferred
	}
	return nil
}

// Процесс мог завершиться между публикацией результата и отметкой об использовании ответа
func (d *runDirectory) recoverDeferred() error {
	record, err := d.readWithMode(deferredClaimName, 16<<10, 0600)
	if err != nil {
		return unclearDeferred
	}
	if record == nil {
		return nil
	}
	if used, err := d.exists(deferredUsedName); err != nil || used {
		return usedDeferred
	}
	hash := str(record["retry_sha256"])
	if len(record) != 3 || len(hash) != 64 || !headID.MatchString(hash) || str(record["directory"]) == "" {
		return unclearDeferred
	}
	dir, err := openPrivate(str(record["out"]))
	if err != nil {
		return unclearDeferred
	}
	defer dir.Close()
	next := runDirectory{dir: dir}
	id, live := next.retryDirectory()
	if id != record["directory"] {
		return unclearDeferred
	}
	if live {
		return busyDeferred
	}
	status, err := next.retryStatus(hash)
	if err != nil {
		return err
	}
	return d.settleDeferred(&next, status)
}

func (d *runDirectory) retryStatus(hash string) (string, error) {
	f, err := d.file(journalName, os.O_RDONLY)
	if err != nil {
		return "", unclearDeferred
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 1<<20)
	started, status := false, ""
	for {
		line, err := reader.ReadSlice('\n')
		if err == io.EOF && len(line) == 0 && started {
			return status, nil
		}
		if err != nil || status != "" {
			return "", unclearDeferred
		}
		value, err := strictJSON(line)
		row, _ := value.(object)
		if err != nil || !hasText(row["stage"]) || !hasText(row["event"]) {
			return "", unclearDeferred
		}
		if !started {
			if row["stage"] != "run" || row["event"] != "started" || row["retry_sha256"] != hash {
				return "", unclearDeferred
			}
			started = true
		} else if row["stage"] == "run" {
			status = str(row["status"])
			if row["event"] != "finished" || (status != "ok" && status != "stopped" && status != "unknown") {
				return "", unclearDeferred
			}
			// Запись в журнале появляется раньше файла вопроса. Его наличие проверит settleDeferred
			if status == "stopped" && row["reason_code"] == "question_wait_disabled" && row["deferred_sha256"] != nil {
				status = "unknown"
			}
		}
	}
}

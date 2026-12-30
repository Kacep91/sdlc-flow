package flow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const ciHelp = `Отложенные вопросы в CI

  sdlc start --task TASK --committed --patch-only --out OUT --defer-questions
  sdlc ci notify --out OUT --channel file|bb|github|telegram|webhook
  sdlc ci answer --out OUT [--id ID]
  sdlc ci collect --out OUT
  sdlc start --task TASK --committed --patch-only --out NEW --retry-from OUT

Если нужен ответ, запуск вернет код 2 и сохранит вопрос в OUT/needs-input.json.
Для OUT и NEW укажите абсолютные пути к новым папкам вне проекта.
Между заданиями сохраняйте папку OUT с правами 0700. На ответ есть 24 часа.

Только notify отправляет уведомление. Выберите один канал для вопроса.
Передавайте секреты через окружение только в шагах notify и collect.

  file      Одна строка JSON в stdout без текста вопроса. Убирайте повторы по id
  bb        Нужен bb в PATH. Можно указать тред в SDLC_BB_THREAD
  github    SDLC_GITHUB_TOKEN, SDLC_GITHUB_REPO (owner/name приватного репозитория)
            и SDLC_GITHUB_ASSIGNEE (логин исполнителя)
  telegram  SDLC_TELEGRAM_BOT_TOKEN и SDLC_TELEGRAM_USER_ID (числовой ID владельца)
  webhook   SDLC_WEBHOOK_URL (HTTPS) и SDLC_WEBHOOK_TOKEN. Событие как у file

В событиях file и webhook поле deadline_ms задает срок ответа в миллисекундах
с начала эпохи Unix.

В GitHub оставьте комментарий /sdlc ID текст. В Telegram ответьте на сообщение бота.
Для любого канала владелец может сохранить ответ локально через sdlc ci answer.
Если stdin и stderr открыты в одном приватном терминале, вы увидите вопрос и варианты.
Введите текст или номер варианта. При перенаправлении укажите --id из needs-input.json
и передайте ответ в stdin до EOF. Сохраняется только первый ответ.

collect проверяет сохраненный ответ и при необходимости один раз запрашивает
его в GitHub или Telegram. Код 0 означает, что ответ сохранен, 2 - пока нет, 3 - ошибка.
Для повтора возьмите тот же коммит, текст задачи и профиль.`

type ciOptions struct {
	command, out, channel, id string
}

func knownCIChannel(channel string) bool {
	return slices.Contains([]string{"file", "bb", "github", "telegram", "webhook"}, channel)
}

func parseCI(args []string) (ciOptions, bool) {
	var opts ciOptions
	if len(args) == 0 {
		return opts, false
	}
	opts.command = args[0]
	flags := map[string]*string{"--out": &opts.out}
	switch opts.command {
	case "notify":
		flags["--channel"] = &opts.channel
	case "answer":
		flags["--id"] = &opts.id
	case "collect":
	default:
		return opts, false
	}
	for i := 1; i < len(args); i++ {
		name, value, attached := strings.Cut(args[i], "=")
		dst := flags[name]
		if dst == nil || *dst != "" {
			return opts, false
		}
		if !attached {
			i++
			if i == len(args) || strings.HasPrefix(args[i], "-") {
				return opts, false
			}
			value = args[i]
		}
		if value == "" {
			return opts, false
		}
		*dst = value
	}
	return opts, filepath.IsAbs(opts.out) && (opts.command != "notify" || knownCIChannel(opts.channel)) &&
		(opts.id == "" || amendmentID.MatchString(opts.id))
}

type ciError string
type ciNotSent string

func (e ciError) Error() string   { return string(e) }
func (e ciNotSent) Error() string { return string(e) }

const (
	ciNoticeName    = ".ci-notice.json"
	ciUnconfirmed   = ciError("Не удалось подтвердить отправку. Проверьте канал вручную. Ответ можно сохранить через sdlc ci answer")
	ciInvalidNotice = ciError("Проверьте квитанцию OUT/" + ciNoticeName + ". У файла должны быть права 0600")
	ciAnswered      = ciError("Ответ уже сохранен")
)

func ciCLI(ctx context.Context, args []string) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Println(ciHelp)
		return 0
	}
	fail := func(message string) int {
		fmt.Fprintln(os.Stderr, message)
		return 3
	}
	opts, ok := parseCI(args)
	if !ok {
		return fail("Проверьте параметры команды в sdlc ci --help")
	}
	if linuxPatchOnly && opts.command == "notify" {
		return fail("На Linux ответ сохраняется локально через sdlc ci answer")
	}
	localCollect := linuxPatchOnly && opts.command == "collect"
	out, err := startPath(opts.out)
	if err != nil {
		return fail("Проверьте путь в --out")
	}
	dir, err := openPrivate(out)
	if err != nil {
		return fail("Не удалось открыть OUT. Укажите свою папку с правами 0700")
	}
	defer dir.Close()
	d := runDirectory{dir: dir}
	var q deferredQuestion
	var answered bool
	err = d.gate(func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if localCollect {
			// Проверка статуса не должна восстанавливать состояние прерванного повтора
			if exists, err := d.exists(deferredClaimName); err != nil || exists {
				return unclearDeferred
			}
		}
		var err error
		q, err = d.deferred()
		if err != nil {
			return err
		}
		answer, err := d.deferredAnswer(q)
		if err != nil {
			return err
		}
		answered = answer != nil
		switch {
		case localCollect:
			if exists, err := d.exists(ciNoticeName); err != nil || exists {
				return ciError("На Linux sdlc ci collect проверяет только локальные ответы в OUT без .ci-notice.json")
			}
		case opts.command == "notify":
			return d.notifyCI(ctx, q, opts.channel, answered)
		case opts.command == "collect" && !answered:
			answered, err = d.collectCI(ctx, q)
		case opts.command == "answer" && answered:
			return ciAnswered
		}
		return err
	})
	if err == nil && opts.command == "answer" {
		err = d.answerCI(ctx, q, opts.id)
	}
	if err != nil {
		switch err.(type) {
		case ciError, deferredError:
			return fail(err.Error())
		}
		return fail("Не удалось прочитать или обновить файлы запуска в OUT")
	}
	if opts.command == "collect" && !answered {
		return 2
	}
	if opts.channel == "file" && !answered {
		if _, err := os.Stdout.Write(jsonLine(ciEvent(q))); err != nil {
			return fail("Не удалось записать событие в stdout. Повторите команду")
		}
	}
	return 0
}

func ciEvent(q deferredQuestion) object {
	return object{"event": "needs_input", "id": q.ID, "head": q.Head, "stage": q.Stage, "deadline_ms": q.deadline}
}

func (d *runDirectory) ciNotice(q deferredQuestion) (object, error) {
	record, err := d.readWithMode(ciNoticeName, questionFileLimit, 0600)
	if err != nil {
		return nil, ciInvalidNotice
	}
	if record == nil {
		return nil, nil
	}
	channel := str(record["channel"])
	receipt, ok := record["receipt"].(object)
	if len(record) != 5 || record["id"] != q.ID || record["deferred_sha256"] != q.binding ||
		!knownCIChannel(channel) || !ok {
		return nil, ciInvalidNotice
	}
	if record["status"] == "sending" {
		return nil, ciUnconfirmed
	}
	needsReceipt := channel == "github" || channel == "telegram"
	if record["status"] != "sent" || needsReceipt != (len(receipt) > 0) {
		return nil, ciInvalidNotice
	}
	return record, nil
}

func (d *runDirectory) notifyCI(ctx context.Context, q deferredQuestion, channel string, answered bool) error {
	record, err := d.ciNotice(q)
	if err != nil {
		return err
	}
	if record != nil {
		if record["channel"] != channel {
			return ciError("Для этого вопроса уже выбран другой канал")
		}
		return nil
	}
	if answered {
		return ciAnswered
	}
	record = object{"id": q.ID, "deferred_sha256": q.binding, "channel": channel, "status": "sent", "receipt": object{}}
	if channel == "file" {
		return d.replace(ciNoticeName, record)
	}
	// при обрыве связи канал мог принять сообщение, поэтому отмечаем попытку до отправки
	record["status"] = "sending"
	if err = d.replace(ciNoticeName, record); err != nil {
		return ciInvalidNotice
	}
	receipt, err := sendCINotice(ctx, channel, q)
	if reason, ok := err.(ciNotSent); ok {
		if d.unlink(ciNoticeName) != nil || d.sync() != nil {
			return ciInvalidNotice
		}
		return ciError(reason)
	}
	if err != nil || receipt == nil {
		return ciUnconfirmed
	}
	record["status"], record["receipt"] = "sent", receipt
	if err = d.replace(ciNoticeName, record); err != nil {
		return ciUnconfirmed
	}
	return nil
}

func (d *runDirectory) collectCI(ctx context.Context, q deferredQuestion) (bool, error) {
	record, err := d.ciNotice(q)
	if err != nil || record == nil {
		return false, err
	}
	channel := str(record["channel"])
	if channel != "github" && channel != "telegram" {
		return false, nil
	}
	text, err := collectCIReply(ctx, channel, q, record["receipt"].(object))
	if message, ok := err.(ciError); ok {
		return false, message
	}
	if err != nil || ctx.Err() != nil {
		return false, ciError("Не удалось проверить ответы в канале")
	}
	if text == "" {
		return false, nil
	}
	response, err := ciResponse(q, text)
	if err != nil {
		return false, err
	}
	return true, d.saveDeferredAnswer(q, response)
}

func ciResponse(q deferredQuestion, input string) (object, error) {
	text := strings.TrimSpace(input)
	response := object{"text": text}
	choices := q.Question.choices
	if n, err := strconv.Atoi(text); len(choices) > 0 && (err == nil || errors.Is(err, strconv.ErrRange)) {
		if err != nil || n < 1 || n > len(choices) {
			return nil, ciError("Укажите номер из списка или ответьте текстом")
		}
		response = object{"choiceId": choices[n-1]["id"]}
	}
	if len(input) > answerFileLimit || !q.accepts(response) {
		return nil, ciError("Передайте непустой ответ в UTF-8. Лимит с учетом JSON составляет 4096 байт")
	}
	return response, nil
}

func (d *runDirectory) answerCI(ctx context.Context, q deferredQuestion, id string) error {
	ui := newTerminal(startOptions{})
	if ui.interactive {
		info, err := os.Stdin.Stat()
		ui.interactive = err == nil && info.Mode()&0044 == 0 && int(info.Sys().(*syscall.Stat_t).Uid) == os.Geteuid()
	}
	if id == "" && !ui.interactive || id != "" && id != q.ID {
		return ciError("Укажите --id вопроса из OUT/needs-input.json")
	}
	if ui.interactive {
		if _, err := fmt.Fprintf(ui.out, "%s\nОтвет › ", ciQuestionText(q.Question)); err != nil {
			return ciError("Не удалось показать вопрос в терминале")
		}
	}
	data, err := readStartInput(ctx, os.Stdin, answerFileLimit, ui.stdinTTY)
	if err != nil {
		return ciError("Не удалось прочитать ответ из stdin")
	}
	response, err := ciResponse(q, string(data))
	if err != nil {
		return err
	}
	// пока ждали ввода без блокировки, ответ мог прийти из канала
	return d.gate(func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return d.saveDeferredAnswer(q, response)
	})
}

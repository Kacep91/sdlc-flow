package flow

import (
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func ciStoppedRun(t *testing.T) (*runDirectory, deferredQuestion) {
	t.Helper()
	w, lease := deferredFixture(t)
	d := w.directory
	w.question.question = roleQuestion{text: "Какой режим?\x1b[2J", choices: []object{{"id": "test", "label": "Тестовый\nрежим"}}}
	if _, err := w.finishRun("stopped", "Строка журнала"); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	var q deferredQuestion
	if err := d.gate(func() error {
		var err error
		q, err = d.deferred()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return d.runDirectory, q
}

func checkCIAnswer(t *testing.T, d *runDirectory, q deferredQuestion, want object) {
	t.Helper()
	if err := d.gate(func() error {
		saved, err := d.deferredAnswer(q)
		if err == nil && !maps.Equal(saved, want) {
			t.Fatal("Сохраненный ответ отличается от первого принятого ответа")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCICLIRejectsExtraArgumentsWithoutPrintingThem(t *testing.T) {
	out, diag := startOutput(t, 0, "", "ci", "--help")
	if diag != "" || !strings.Contains(out, "sdlc ci collect") ||
		(!linuxPatchOnly && !strings.Contains(out, "SDLC_TELEGRAM_USER_ID")) {
		t.Fatal("В справке нет команды сбора или настроек Telegram")
	}
	for _, args := range [][]string{
		{"notify", "--out", "/личное"}, {"notify", "--out=/личное", "--channel", "личное"},
		{"notify", "--out=/личное", "--channel=file", "--channel=bb"}, {"collect", "--out=/личное", "--id=x"},
		{"answer", "--out=/личное", "--id="}, {"answer", "--out=/личное", "--text", "личное"},
		{"answer", "--out=/личное", "личное"}, {"answer", "--out", "--id=личное"},
	} {
		if _, ok := parseCI(args); ok {
			t.Fatal("Команда приняла неверные параметры")
		}
		out, diag := startOutput(t, 3, "", append([]string{"ci"}, args...)...)
		if out != "" || diag == "" || strings.Contains(diag, "личное") {
			t.Fatal("Проверьте вывод при ошибке в параметрах")
		}
	}
}

func TestCIFileRepeatsOnlyEventAndKeepsFirstAnswer(t *testing.T) {
	d, q := ciStoppedRun(t)
	path := d.dir.Name()
	want := string(jsonLine(object{"event": "needs_input", "head": q.Head, "id": q.ID, "stage": "plan", "deadline_ms": q.deadline}))
	if !linuxPatchOnly {
		for range 2 {
			out, diag := startOutput(t, 0, "", "ci", "notify", "--channel=file", "--out", path)
			if diag != "" || out != want {
				t.Fatal("В stdout должна быть одна строка события")
			}
		}
	}
	startOutput(t, 2, "", "ci", "collect", "--out", path)
	for _, id := range [][]string{nil, {"--id", "other"}} {
		out, diag := startOutput(t, 3, "личное", append([]string{"ci", "answer", "--out", path}, id...)...)
		if out != "" || strings.Contains(diag, "режим") || strings.Contains(diag, "личное") {
			t.Fatal("При перенаправлении виден вопрос или ответ")
		}
	}
	answer := []string{"ci", "answer", "--out", path, "--id", q.ID}
	for _, bad := range []string{" \n", "\xff", "0", "2", "-1", strings.Repeat("9", 80),
		strings.Repeat(" ", answerFileLimit) + "1", strings.Repeat("\\", answerFileLimit/2)} {
		startOutput(t, 3, bad, answer...)
	}
	out, diag := startOutput(t, 0, " 1\n", answer...)
	if out+diag != "" {
		t.Fatal("При сохранении ответа появился лишний вывод")
	}
	startOutput(t, 3, "второй", answer...)
	startOutput(t, 0, "", "ci", "collect", "--out", path)
	checkCIAnswer(t, d, q, object{"choiceId": "test"})
}

func requireChannelCI(t *testing.T) {
	t.Helper()
	if linuxPatchOnly {
		t.Skip("external CI channels are disabled on Linux")
	}
}

func TestCINotifySendsOnceAfterAddingWebhookToken(t *testing.T) {
	requireChannelCI(t)
	d, q := ciStoppedRun(t)
	path := d.dir.Name()
	t.Setenv("SDLC_WEBHOOK_URL", "https://hooks.invalid/input")
	t.Setenv("SDLC_WEBHOOK_TOKEN", "")
	calls := 0
	fakeCIHTTP(t, func(_ *http.Request, payload object) any {
		calls++
		if string(jsonBytes(payload)) != string(jsonBytes(ciEvent(q))) {
			t.Fatal("Событие вебхука отличается от события file")
		}
		info, err := os.Stat(filepath.Join(path, ciNoticeName))
		if err != nil || info.Mode() != 0600 {
			t.Fatal("До отправки нужна квитанция с правами 0600")
		}
		record, err := d.read(ciNoticeName, questionFileLimit)
		if err != nil || record["id"] != q.ID || record["channel"] != "webhook" || record["status"] != "sending" {
			t.Fatal("Попытка отправки не привязана к вопросу и каналу")
		}
		return object{}
	})
	notify := []string{"ci", "notify", "--out", path, "--channel=webhook"}
	_, diag := startOutput(t, 3, "", notify...)
	if !strings.Contains(diag, "SDLC_WEBHOOK_TOKEN") || calls != 0 {
		t.Fatal("Нет подсказки, какой токен проверить, или запрос уже ушел")
	}
	t.Setenv("SDLC_WEBHOOK_TOKEN", "test-token")
	for range 2 {
		startOutput(t, 0, "", notify...)
	}
	startOutput(t, 3, "", "ci", "notify", "--out", path, "--channel=file")
	startOutput(t, 2, "", "ci", "collect", "--out", path)
	if calls != 1 {
		t.Fatal("Ожидали одну отправку, получили", calls)
	}
}

func TestCINotifyRetriesAfterHTTP401Or403(t *testing.T) {
	requireChannelCI(t)
	t.Setenv("SDLC_WEBHOOK_URL", "https://hooks.invalid/private-path")
	t.Setenv("SDLC_GITHUB_REPO", "owner/private-project")
	t.Setenv("SDLC_GITHUB_ASSIGNEE", "private-user")
	t.Setenv("SDLC_TELEGRAM_USER_ID", "45")
	for _, tc := range []struct {
		channel, token, prefix string
		success                object
	}{
		{"webhook", "SDLC_WEBHOOK_TOKEN", "", object{}},
		{"github", "SDLC_GITHUB_TOKEN", "", object{"id": 17, "number": 7, "assignees": []object{{"id": 13, "login": "private-user"}}}},
		{"telegram", "SDLC_TELEGRAM_BOT_TOKEN", "123:", object{"ok": true, "result": object{
			"message_id": 9, "chat": object{"type": "private", "id": 45}, "from": object{"id": 123, "is_bot": true},
		}}},
	} {
		for _, status := range []int{401, 403} {
			code := strconv.Itoa(status)
			t.Run(tc.channel+"/"+code, func(t *testing.T) {
				d, q := ciStoppedRun(t)
				notify := []string{"ci", "notify", "--out", d.dir.Name(), "--channel", tc.channel}
				posts := 0
				fakeCIHTTP(t, func(req *http.Request, _ object) any {
					if tc.channel == "github" && req.Method == "GET" && req.URL.Path == "/repos/owner/private-project" {
						return object{"id": 12, "full_name": "owner/private-project", "private": true, "visibility": "private"}
					}
					if req.Method != "POST" {
						t.Fatal("Лишний запрос при отправке")
					}
					posts++
					auth := req.Header.Get("Authorization")
					if tc.channel == "telegram" {
						auth = req.URL.Path
					}
					if strings.Contains(auth, "private-old") {
						return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("private-body"))}
					}
					if !strings.Contains(auth, "private-new") {
						t.Fatal("Запрос ушел без исправленного токена")
					}
					return tc.success
				})
				t.Setenv(tc.token, tc.prefix+"private-old")
				out, diag := startOutput(t, 3, "", notify...)
				if posts != 1 || out != "" || !strings.Contains(diag, "HTTP "+code) || strings.Contains(diag, "private-") ||
					strings.Contains(diag, "режим") || strings.Contains(diag, q.ID) || strings.Contains(diag, d.dir.Name()) {
					t.Fatal("При отказе нужен код HTTP без данных запроса и ответа")
				}
				if exists, err := d.exists(ciNoticeName); err != nil || exists {
					t.Fatal("Квитанция осталась после отказа", err)
				}
				t.Setenv(tc.token, tc.prefix+"private-new")
				for range 2 {
					if out, diag := startOutput(t, 0, "", notify...); out+diag != "" {
						t.Fatal("При успешной отправке появился лишний вывод")
					}
				}
				if posts != 2 {
					t.Fatal("После замены токена нужна одна отправка")
				}
			})
		}
	}
}

func TestCIUnconfirmedNoticeAllowsOnlyManualAnswer(t *testing.T) {
	requireChannelCI(t)
	d, q := ciStoppedRun(t)
	path := d.dir.Name()
	t.Setenv("SDLC_WEBHOOK_URL", "https://hooks.invalid/input")
	t.Setenv("SDLC_WEBHOOK_TOKEN", "test-token")
	calls := 0
	fakeCIHTTP(t, func(*http.Request, object) any {
		calls++
		return errors.New("адрес сервиса")
	})
	for range 2 {
		_, diag := startOutput(t, 3, "", "ci", "notify", "--out", path, "--channel=webhook")
		if calls != 1 || !strings.Contains(diag, "sdlc ci answer") || strings.Contains(diag, "адрес") {
			t.Fatal("При обрыве связи нужна ручная проверка без повторной отправки")
		}
	}
	startOutput(t, 3, "", "ci", "collect", "--out", path)
	out, diag := startOutput(t, 0, "личное\nрешение", "ci", "answer", "--out", path, "--id", q.ID)
	if out+diag != "" {
		t.Fatal("Текст ответа попал в вывод")
	}
	startOutput(t, 0, "", "ci", "collect", "--out", path)
	checkCIAnswer(t, d, q, object{"text": "личное\nрешение"})
}

func TestCICollectSkipsEditedReplyAndStopsAfterNewMessage(t *testing.T) {
	requireChannelCI(t)
	d, q := ciStoppedRun(t)
	path := d.dir.Name()
	t.Setenv("SDLC_TELEGRAM_BOT_TOKEN", "123:test-token")
	t.Setenv("SDLC_TELEGRAM_USER_ID", "45")
	chat := object{"type": "private", "id": 45}
	sent := object{"message_id": 9, "chat": chat, "from": object{"id": 123, "is_bot": true}}
	var updates []object
	calls := 0
	fakeCIHTTP(t, func(req *http.Request, payload object) any {
		if strings.HasSuffix(req.URL.Path, "/sendMessage") {
			return object{"ok": true, "result": sent}
		}
		allowed, ok := stringList(payload["allowed_updates"])
		if !ok || !slices.Contains(allowed, "message") || !slices.Contains(allowed, "edited_message") {
			t.Fatal("Для проверки ответа нужны сообщения и их правки")
		}
		calls++
		return object{"ok": true, "result": updates}
	})
	startOutput(t, 0, "", "ci", "notify", "--out", path, "--channel=telegram")
	collect := []string{"ci", "collect", "--out", path}
	t.Setenv("SDLC_TELEGRAM_USER_ID", "0")
	_, diag := startOutput(t, 3, "", collect...)
	if !strings.Contains(diag, "SDLC_TELEGRAM_USER_ID") || calls != 0 {
		t.Fatal("При ошибке в настройках нужна подсказка без запроса в канал")
	}
	t.Setenv("SDLC_TELEGRAM_USER_ID", "45")
	startOutput(t, 2, "", collect...)
	message := object{"message_id": 10, "chat": chat, "from": object{"id": 45, "is_bot": false}, "reply_to_message": sent, "text": "2"}
	updates = []object{{"message": message}}
	startOutput(t, 3, "", collect...)
	original := merge(message, object{"message_id": 11, "text": "до правки"})
	edited := merge(original, object{"edit_date": 7, "text": "после правки"})
	updates = []object{{"message": original}, {"edited_message": edited}}
	out, diag := startOutput(t, 3, "", collect...)
	if out != "" || !strings.Contains(diag, "новый ответ") || strings.Contains(diag, "правки") {
		t.Fatal("После правки нужна подсказка о новом ответе без текста сообщения")
	}
	checkCIAnswer(t, d, q, nil)
	updates = append(updates, object{"message": merge(message, object{"message_id": 12, "text": "1"})})
	for range 2 {
		startOutput(t, 0, "", collect...)
	}
	if calls != 4 {
		t.Fatal("Ожидали по одному запросу до сохранения ответа, получили", calls)
	}
	checkCIAnswer(t, d, q, object{"choiceId": "test"})
}

func TestCICollectRejectsDamagedFiles(t *testing.T) {
	requireChannelCI(t)
	d, q := ciStoppedRun(t)
	path := d.dir.Name()
	check := func() { startOutput(t, 3, "", "ci", "collect", "--out", path) }
	startOutput(t, 2, "", "ci", "collect", "--out", path)
	startOutput(t, 0, "", "ci", "notify", "--out", path, "--channel=file")
	notice := filepath.Join(path, ciNoticeName)
	if err := os.Chmod(notice, 0644); err != nil {
		t.Fatal(err)
	}
	check()
	record, err := d.read(ciNoticeName, questionFileLimit)
	if err != nil || record["id"] != q.ID {
		t.Fatal("Нет квитанции")
	}
	for _, field := range []string{"id", "deferred_sha256", "channel", "status", "receipt"} {
		if err := d.replace(ciNoticeName, merge(record, object{field: "other"})); err != nil {
			t.Fatal(err)
		}
		check()
	}
	if err := os.WriteFile(notice, []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	check()
	if err := os.Remove(notice); err != nil {
		t.Fatal(err)
	}
	if err := d.replace(deferredAnswerName, object{}); err != nil {
		t.Fatal(err)
	}
	check()
}

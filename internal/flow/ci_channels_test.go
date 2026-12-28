package flow

import (
	"encoding/json"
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
	"time"
)

type ciTestTransport func(*http.Request) (*http.Response, error)

func (f ciTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func fakeCIHTTP(t *testing.T, handle func(*http.Request, object) any) {
	t.Helper()
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = ciTestTransport(func(req *http.Request) (*http.Response, error) {
		if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > 15*time.Second || req.URL.Scheme != "https" {
			t.Fatal("Запрос без HTTPS или общего таймаута")
		}
		var payload object
		if req.Method == "POST" {
			defer req.Body.Close()
			data, err := io.ReadAll(req.Body)
			value, parseErr := strictJSON(data)
			payload = ciObject(value)
			if err != nil || parseErr != nil || payload == nil || req.Header.Get("Content-Type") != "application/json" {
				t.Fatal("В POST нет корректного JSON")
			}
		}
		switch reply := handle(req, payload).(type) {
		case error:
			return nil, reply
		case *http.Response:
			return reply, nil
		default:
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(jsonBytes(reply))))}, nil
		}
	})
}

const ciTestDeadline = "До 2026-12-29 10:14:15 UTC нужно ответить и начать новый запуск."

func ciChannelQuestion() deferredQuestion {
	return deferredQuestion{
		ID: "Q123456789012345", Head: strings.Repeat("a", 40), Stage: "plan",
		deadline: int(time.Date(2026, 12, 29, 10, 14, 15, 123000000, time.UTC).UnixMilli()),
		Question: roleQuestion{
			text:    "Какой режим?\n```\r@team #2 [ссылка](https://example.invalid)\u202e",
			choices: []object{{"id": "one", "label": "Первый"}, {"id": "two", "label": "Второй\n@user"}},
		},
	}
}

func checkCISendFailure(t *testing.T, channel string, q deferredQuestion, retry bool) error {
	t.Helper()
	receipt, err := sendCINotice(t.Context(), channel, q)
	_, notSent := err.(ciNotSent)
	if receipt != nil || err == nil || notSent != retry || strings.Contains(err.Error(), "private-test") {
		t.Fatalf("Канал %s, ожидали возможность повтора %t, получили %T", channel, retry, err)
	}
	return err
}

func TestCIChannelsGitHub(t *testing.T) {
	t.Setenv("SDLC_GITHUB_TOKEN", "private-test")
	t.Setenv("SDLC_GITHUB_REPO", "owner/project")
	t.Setenv("SDLC_GITHUB_ASSIGNEE", "alice")
	q := ciChannelQuestion()
	const repoURL = "https://api.github.com/repos/owner/project"
	repo := object{"id": json.Number("9007199254740993"), "full_name": "Owner/Project", "private": true, "visibility": "private"}
	assignee := object{"id": 13, "login": "Alice"}
	issue := object{"id": 17, "number": 7, "state": "open", "assignees": []object{assignee}, "extra": object{"nested": true}}
	var repoResult, issueResult, comments any = repo, issue, []object{}
	var deadline time.Time
	posts, lists := 0, 0
	fakeCIHTTP(t, func(req *http.Request, payload object) any {
		if req.Header.Get("Authorization") != "Bearer private-test" {
			t.Fatal("Неверная авторизация GitHub")
		}
		end, _ := req.Context().Deadline()
		if req.Method == "GET" && req.URL.String() == repoURL {
			deadline = end
			return repoResult
		}
		if deadline != end {
			t.Fatal("На каждый запрос GitHub дали новый таймаут")
		}
		switch req.Method + " " + req.URL.String() {
		case "POST " + repoURL + "/issues":
			posts++
			body := str(payload["body"])
			_, lines, _ := strings.Cut(body, "\n\n")
			if !strings.HasPrefix(body, ciTestDeadline+" ") || !strings.Contains(body, "/sdlc "+q.ID+" текст") ||
				strings.ContainsAny(body, "@#\r\u202e") || strings.Contains(body, "://") || !strings.Contains(lines, "Какой режим?") ||
				!strings.Contains(lines, "1. \"Первый\"") || !strings.Contains(lines, "2. \"Второй") ||
				payload["title"] != "SDLC Flow - вопрос "+q.ID[:12] || string(jsonBytes(payload["assignees"])) != `["alice"]` {
				t.Fatal("Проверьте текст вопроса, варианты и исполнителя")
			}
			for line := range strings.SplitSeq(lines, "\n") {
				if !strings.HasPrefix(line, "    ") {
					t.Fatal("Строка вопроса вышла из блока кода")
				}
			}
			issue["body"] = body
			return issueResult
		case "GET " + repoURL + "/issues/7":
			return issueResult
		case "GET " + repoURL + "/issues/7/comments?per_page=100":
			lists++
			return comments
		default:
			t.Fatal("Лишний запрос в GitHub")
			return nil
		}
	})
	for _, repoResult = range []any{
		merge(repo, object{"visibility": "internal"}), merge(repo, object{"private": false}),
		merge(repo, object{"full_name": "owner/other"}), errors.New("private-test"),
	} {
		checkCISendFailure(t, "github", q, true)
	}
	if posts != 0 {
		t.Fatal("Вопрос ушел до проверки репозитория")
	}
	repoResult = repo
	issueResult = merge(issue, object{"assignees": []object{}})
	checkCISendFailure(t, "github", q, false)
	issueResult = issue
	receipt, err := sendCINotice(t.Context(), "github", q)
	legacy := object{"repo_id": "9007199254740993", "issue_id": "17", "number": "7", "assignee_id": "13"}
	if err != nil || !maps.Equal(receipt, merge(legacy, object{"with_deadline": true})) {
		t.Fatal("В квитанции GitHub неверные ID")
	}
	collect := func() (string, error) { return collectCIReply(t.Context(), "github", q, receipt) }
	for _, repoResult = range []any{merge(repo, object{"id": 9}), merge(repo, object{"visibility": "public"})} {
		if text, err := collect(); err == nil || text != "" {
			t.Fatal("Приняли ответ после смены репозитория или видимости")
		}
	}
	repoResult = repo
	withoutDeadline := strings.TrimPrefix(str(issue["body"]), ciTestDeadline+" ")
	for _, change := range []object{
		{"id": 10}, {"number": 8}, {"state": "closed"}, {"body": "Другой вопрос"}, {"body": withoutDeadline},
		{"assignees": []object{{"login": "alice", "id": 99}}},
	} {
		issueResult = merge(issue, change)
		if text, err := collect(); err == nil || text != "" {
			t.Fatal("Приняли ответ после изменения вопроса или исполнителя")
		}
	}
	if lists != 0 {
		t.Fatal("Читаем комментарии до проверки вопроса")
	}
	issueResult = issue
	prefix := "/sdlc " + q.ID
	comment := object{"user": assignee, "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z", "body": prefix + " 1"}
	ignored := []object{
		merge(comment, object{"user": object{"id": 90, "login": "alice"}}),
		merge(comment, object{"updated_at": "2026-01-02T00:00:00Z"}),
		merge(comment, object{"body": prefix + "X 1"}), merge(comment, object{"body": " " + prefix + " 1"}),
		merge(comment, object{"issue_url": repoURL + "/issues/8"}),
	}
	comments = ignored
	if text, err := collect(); err != nil || text != "" {
		t.Fatal("Приняли чужой, измененный или неверно адресованный комментарий")
	}
	withMistake := append(ignored, merge(comment, object{"body": prefix + " 9"}))
	comments = withMistake
	text, err := collect()
	if msg, ok := err.(ciError); !ok || text != "" || !strings.Contains(string(msg), "новый комментарий") {
		t.Fatal("Если номера нет в списке, нужна подсказка про новый комментарий")
	}
	comments = append(withMistake, merge(comment, object{"body": prefix + " 2\n"}), comment)
	if text, err := collect(); err != nil || text != "2" {
		t.Fatal("После неверного номера пропустили первый подходящий комментарий")
	}
	old := q
	old.Question = roleQuestion{text: "Какой режим?"}
	legacyBody := "Оставьте комментарий в формате `/sdlc " + old.ID + " текст`.\n\n    \"Какой режим?\""
	issueResult = merge(issue, object{"body": legacyBody})
	comments = []object{comment}
	if text, err := collectCIReply(t.Context(), "github", old, legacy); err != nil || text != "1" {
		t.Fatal("Не прочитали ответ на вопрос, отправленный до добавления срока")
	}
	issueResult = merge(issue, object{"body": legacyBody + "!"})
	if text, err := collectCIReply(t.Context(), "github", old, legacy); err == nil || text != "" {
		t.Fatal("Приняли ответ после правки старого вопроса")
	}
	issueResult = issue
	comments = append([]object{comment}, make([]object, 99)...)
	if text, err := collect(); err == nil || text != "" || !strings.Contains(err.Error(), "100") {
		t.Fatal("Приняли ответ из полного списка комментариев")
	}
}

func TestCIChannelsTelegram(t *testing.T) {
	t.Setenv("SDLC_TELEGRAM_BOT_TOKEN", "123:private-test")
	t.Setenv("SDLC_TELEGRAM_USER_ID", "45")
	q := ciChannelQuestion()
	chat := object{"type": "private", "id": 45}
	bot := object{"id": 123, "is_bot": true}
	sent := object{"message_id": 9, "chat": chat, "from": bot}
	var result any = sent
	requests := 0
	fakeCIHTTP(t, func(req *http.Request, payload object) any {
		requests++
		if req.Method != "POST" || req.Header.Get("Authorization") != "" {
			t.Fatal("Проверьте метод и авторизацию Telegram")
		}
		switch req.URL.String() {
		case "https://api.telegram.org/bot123:private-test/sendMessage":
			text := str(payload["text"])
			if len(payload) != 4 || payload["chat_id"] != json.Number("45") ||
				!strings.Contains(text, ciTestDeadline) || !strings.Contains(text, "Какой режим?") ||
				!strings.Contains(text, "1. \"Первый\"") || !strings.Contains(text, "2. \"Второй") ||
				ciObject(payload["reply_markup"])["force_reply"] != true || ciObject(payload["link_preview_options"])["is_disabled"] != true {
				t.Fatal("Проверьте чат, текст, варианты, ответ на сообщение и отключение превью")
			}
		case "https://api.telegram.org/bot123:private-test/getUpdates":
			if string(jsonBytes(payload)) != `{"allowed_updates":["message","edited_message"],"limit":100,"timeout":0}` {
				t.Fatal("Нужны сообщения и правки без ожидания и подтверждения обновлений")
			}
		default:
			t.Fatal("Лишний запрос в Telegram")
		}
		return object{"ok": true, "result": result, "extra": []any{"private-test"}}
	})
	long := q
	// Без строки со сроком такой вопрос помещается в одно сообщение
	long.Question = roleQuestion{text: strings.Repeat("x", 4000)}
	checkCISendFailure(t, "telegram", long, true)
	t.Setenv("SDLC_TELEGRAM_USER_ID", "-45")
	checkCISendFailure(t, "telegram", q, true)
	if requests != 0 {
		t.Fatal("Отправили длинный текст или сообщение в группу")
	}
	t.Setenv("SDLC_TELEGRAM_USER_ID", "45")
	result = merge(sent, object{"chat": object{"id": 45, "type": "group"}})
	checkCISendFailure(t, "telegram", q, false)
	result = sent
	receipt, err := sendCINotice(t.Context(), "telegram", q)
	if err != nil || !maps.Equal(receipt, object{"bot_id": "123", "chat_id": "45", "message_id": "9"}) {
		t.Fatal("В квитанции Telegram неверные ID")
	}
	for _, field := range []string{"chat_id", "bot_id", "message_id"} {
		bad := merge(receipt, object{field: "0"})
		if text, err := collectCIReply(t.Context(), "telegram", q, bad); err == nil || text != "" || requests != 2 {
			t.Fatal("По неверной квитанции запросили обновления")
		}
	}
	collect := func() (string, error) { return collectCIReply(t.Context(), "telegram", q, receipt) }
	message := object{"message_id": 10, "chat": chat, "from": object{"id": 45, "is_bot": false}, "reply_to_message": sent, "text": "1"}
	updates := []object{{"edited_message": merge(message, object{"message_id": 30})}}
	for _, change := range []object{
		{"chat": object{"type": "group", "id": 45}}, {"chat": object{"type": "private", "id": 46}},
		{"message_id": nil}, {"message_id": 0}, {"message_id": -1}, {"message_id": "10"},
		{"from": object{"id": 46}}, {"forward_origin": object{}}, {"forward_date": 8},
		{"reply_to_message": merge(sent, object{"message_id": 10})},
		{"reply_to_message": merge(sent, object{"from": object{"id": 124, "is_bot": true}})},
		{"reply_to_message": nil}, {"text": "/sdlc other 1"},
	} {
		updates = append(updates, object{"message": merge(message, change)})
	}
	result = updates
	if text, err := collect(); err != nil || text != "" {
		t.Fatal("Приняли чужой, измененный или пересланный ответ")
	}
	result = append(updates, object{"message": merge(message, object{"message_id": 11, "text": " Второй "})}, object{"message": message})
	if text, err := collect(); err != nil || text != "Второй" {
		t.Fatal("Не выбрали первый ответ в личном чате")
	}
	withMistake := []object{{"message": merge(message, object{"text": "9"})}}
	result = withMistake
	text, err := collect()
	if msg, ok := err.(ciError); !ok || text != "" || !strings.Contains(string(msg), "новый ответ") {
		t.Fatal("Если номера нет в списке, нужна подсказка про новый ответ боту")
	}
	result = append(withMistake, object{"message": merge(message, object{"message_id": 11, "text": "2"})},
		object{"message": merge(message, object{"message_id": 12})})
	if text, err := collect(); err != nil || text != "2" {
		t.Fatal("После неверного номера пропустили первый подходящий ответ боту")
	}
	result = []object{{"message": merge(message, object{"text": "/sdlc " + q.ID + " 2"})}}
	if text, err := collect(); err != nil || text != "2" {
		t.Fatal("В ответ попала команда")
	}
	original := object{"message": message}
	edit := merge(message, object{"text": "после правки", "edit_date": 7})
	edited := object{"edited_message": edit}
	next := object{"message": merge(message, object{"message_id": 11, "text": "2"})}
	for _, batch := range [][]object{{original, edited}, {edited, original}, {{"message": edit}}} {
		result = batch
		text, err := collect()
		if msg, ok := err.(ciError); !ok || text != "" || !strings.Contains(string(msg), "новый ответ") || strings.Contains(string(msg), "после правки") {
			t.Fatal("После правки нужно запросить новый ответ без вывода текста сообщения")
		}
		result = append(batch, next)
		if text, err := collect(); err != nil || text != "2" {
			t.Fatal("Правка помешала принять новый ответ")
		}
	}
	for _, change := range []object{{"message_id": 11}, {"chat": object{"id": 46, "type": "private"}}} {
		result = []object{original, {"edited_message": merge(edit, change)}}
		if text, err := collect(); err != nil || text != "1" {
			t.Fatal("Правка с другим ID сообщения или чата помешала принять ответ")
		}
	}
	result = append([]object{{"message": message}}, make([]object, 99)...)
	if text, err := collect(); err == nil || text != "" || !strings.Contains(err.Error(), "100") {
		t.Fatal("Приняли ответ из полного списка обновлений")
	}
}

func TestCIChannelsWebhook(t *testing.T) {
	q := ciChannelQuestion()
	const endpoint = "https://hooks.invalid/input"
	t.Setenv("SDLC_WEBHOOK_TOKEN", "private-test")
	requests := 0
	var response any = &http.Response{StatusCode: 204}
	fakeCIHTTP(t, func(req *http.Request, payload object) any {
		requests++
		deadline, ok := integer(payload["deadline_ms"])
		if req.Method != "POST" || req.URL.String() != endpoint || req.Header.Get("Authorization") != "Bearer private-test" ||
			req.Header.Get("Idempotency-Key") != q.ID || string(jsonBytes(payload)) != string(jsonBytes(ciEvent(q))) ||
			len(payload) != 5 || !ok || deadline != q.deadline {
			t.Fatal("Проверьте адрес, заголовки и состав события вебхука")
		}
		return response
	})
	for _, address := range []string{"", "http://hooks.invalid", "https:///input", "https://u:p@example.invalid"} {
		t.Setenv("SDLC_WEBHOOK_URL", address)
		checkCISendFailure(t, "webhook", q, true)
	}
	t.Setenv("SDLC_WEBHOOK_URL", endpoint)
	t.Setenv("SDLC_WEBHOOK_TOKEN", "")
	checkCISendFailure(t, "webhook", q, true)
	t.Setenv("SDLC_WEBHOOK_TOKEN", "private-test")
	if receipt, err := sendCINotice(t.Context(), "webhook", q); err != nil || receipt == nil || len(receipt) != 0 || requests != 1 {
		t.Fatal("Не подтвердили отправку вебхука по коду 204")
	}
	for _, response = range []any{
		&http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://other.invalid"}}},
		&http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("private-test"))},
		errors.New("private-test"),
	} {
		checkCISendFailure(t, "webhook", q, false)
	}
	if requests != 4 {
		t.Fatal("Вебхук перешел по редиректу или повторил отправку")
	}
}

func TestCIChannelsBB(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("SDLC_BB_THREAD", "")
	t.Setenv("SDLC_WEBHOOK_TOKEN", "private-test")
	q := ciChannelQuestion()
	checkCISendFailure(t, "bb", q, true)
	bb := filepath.Join(dir, "bb")
	script := `#!/bin/sh
test -z "$SDLC_WEBHOOK_TOKEN" || exit 1
printf '%s\n' "$@" > "$0.args"
`
	if err := os.WriteFile(bb, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, thread := range []string{"", "thr_123"} {
		t.Setenv("SDLC_BB_THREAD", thread)
		receipt, err := sendCINotice(t.Context(), "bb", q)
		if err != nil || receipt == nil || len(receipt) != 0 {
			t.Fatal("Не подтвердили отправку через bb")
		}
		want := "push-notifications\nsend\n--title\nSDLC Flow\n--body\nВопрос " + q.ID + ". " + ciTestDeadline + " Ответьте через sdlc ci answer --out OUT\n"
		if thread != "" {
			want += "--thread\n" + thread + "\n"
		}
		got, err := os.ReadFile(bb + ".args")
		if err != nil || string(got) != want {
			t.Fatal("В bb ушли неверные аргументы или лишние данные")
		}
	}
	if err := os.WriteFile(bb, []byte("#!/bin/sh\necho private-test >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	checkCISendFailure(t, "bb", q, false)
}

func TestCIChannelsRetryOnlyAfterExplicitRefusal(t *testing.T) {
	t.Setenv("SDLC_GITHUB_TOKEN", "private-test")
	t.Setenv("SDLC_GITHUB_REPO", "owner/project")
	t.Setenv("SDLC_GITHUB_ASSIGNEE", "alice")
	t.Setenv("SDLC_TELEGRAM_BOT_TOKEN", "123:private-test")
	t.Setenv("SDLC_TELEGRAM_USER_ID", "45")
	t.Setenv("SDLC_WEBHOOK_URL", "https://hooks.invalid/input")
	t.Setenv("SDLC_WEBHOOK_TOKEN", "private-test")
	q := ciChannelQuestion()
	var status int
	fakeCIHTTP(t, func(req *http.Request, _ object) any {
		if req.Method == "GET" && req.URL.Path == "/repos/owner/project" {
			return object{"id": 12, "full_name": "owner/project", "private": true, "visibility": "private"}
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("private-test"))}
	})
	for channel, retryCodes := range map[string][]int{
		"github":   {400, 401, 403, 404, 410, 422},
		"telegram": {400, 401, 403},
		"webhook":  {401, 403},
	} {
		for _, status = range []int{307, 400, 401, 403, 404, 408, 409, 410, 422, 429, 503} {
			retry := slices.Contains(retryCodes, status)
			err := checkCISendFailure(t, channel, q, retry)
			if retry && !strings.Contains(err.Error(), "HTTP "+strconv.Itoa(status)) {
				t.Fatalf("Для %s нет кода отказа HTTP %d", channel, status)
			}
		}
	}
	for channel, receipt := range map[string]object{
		"github":   {"repo_id": "12", "number": "7"},
		"telegram": {"bot_id": "123", "chat_id": "45", "message_id": "9"},
	} {
		for _, status = range []int{400, 401, 403, 404, 410, 422} {
			text, err := collectCIReply(t.Context(), channel, q, receipt)
			if _, ok := err.(ciError); !ok || text != "" || strings.Contains(err.Error(), "private-test") {
				t.Fatalf("Для %s при HTTP %d нужна безопасная ошибка сбора", channel, status)
			}
		}
	}
}

func TestCIChannelsRejectUnsafeResponses(t *testing.T) {
	t.Setenv("SDLC_TELEGRAM_BOT_TOKEN", "123:private-test")
	t.Setenv("SDLC_TELEGRAM_USER_ID", "45")
	var response any
	fakeCIHTTP(t, func(*http.Request, object) any { return response })
	q := ciChannelQuestion()
	for _, response = range []any{
		errors.New("private-test"), object{"ok": false, "description": "private-test"},
		object{"ok": true, "result": object{"from": []any{}, "chat": nil, "message_id": "9"}},
		&http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"ok":false}`))},
		&http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(strings.Repeat(" ", 2<<20) + "{}"))},
	} {
		checkCISendFailure(t, "telegram", q, false)
	}
}

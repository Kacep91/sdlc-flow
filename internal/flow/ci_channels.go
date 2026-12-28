package flow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const ciNoticeTimeout = 12 * time.Second

func sendCINotice(ctx context.Context, channel string, q deferredQuestion) (object, error) {
	ctx, cancel := context.WithTimeout(ctx, ciNoticeTimeout)
	defer cancel()
	if !amendmentID.MatchString(q.ID) {
		return nil, ciNotSent("Неверный ID вопроса")
	}
	if ctx.Err() != nil {
		return nil, ciNotSent("Отправка отменена")
	}
	switch channel {
	case "github":
		return sendGitHubQuestion(ctx, q)
	case "telegram":
		return sendTelegramQuestion(ctx, q)
	case "bb":
		body := "Вопрос " + q.ID + ". " + ciDeadlineText(q) + " Ответьте через sdlc ci answer --out OUT"
		args := []string{"push-notifications", "send", "--title", "SDLC Flow", "--body", body}
		if thread := os.Getenv("SDLC_BB_THREAD"); thread != "" {
			if strings.HasPrefix(thread, "-") {
				return nil, ciNotSent("Проверьте ID треда в SDLC_BB_THREAD")
			}
			args = append(args, "--thread", thread)
		}
		cmd := exec.CommandContext(ctx, "bb", args...)
		if cmd.Err != nil {
			return nil, ciNotSent("Не удалось найти bb в PATH")
		}
		for _, key := range []string{"PATH", "HOME", "USER", "TMPDIR", "BB_CLI", "BB_THREAD_ID"} {
			if value, ok := os.LookupEnv(key); ok {
				cmd.Env = append(cmd.Env, key+"="+value)
			}
		}
		if cmd.Run() != nil {
			return nil, errors.New("Не удалось подтвердить отправку через bb")
		}
	case "webhook":
		endpoint, token := os.Getenv("SDLC_WEBHOOK_URL"), os.Getenv("SDLC_WEBHOOK_TOKEN")
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return nil, ciNotSent("В SDLC_WEBHOOK_URL укажите HTTPS-адрес без логина, пароля и фрагмента")
		}
		if !ciBearerToken(token) {
			return nil, ciNotSent("Проверьте токен в SDLC_WEBHOOK_TOKEN")
		}
		if _, err := ciRequest(ctx, endpoint, token, ciEvent(q), "webhook"); err != nil {
			return nil, err
		}
	default:
		return nil, ciNotSent("Неизвестный канал уведомлений")
	}
	return object{}, nil
}

func collectCIReply(ctx context.Context, channel string, q deferredQuestion, receipt object) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, ciNoticeTimeout)
	defer cancel()
	switch channel {
	case "github":
		return collectGitHubReply(ctx, q, receipt)
	case "telegram":
		return collectTelegramReply(ctx, q, receipt)
	case "file", "bb", "webhook":
		return "", nil
	default:
		return "", ciError("Неизвестный канал уведомлений")
	}
}

func ciDeadlineText(q deferredQuestion) string {
	deadline := time.UnixMilli(int64(q.deadline)).UTC().Format("2006-01-02 15:04:05 UTC")
	return "До " + deadline + " нужно ответить и начать новый запуск."
}

func ciQuestionText(q roleQuestion) string {
	var text strings.Builder
	text.WriteString(strconv.Quote(q.text))
	for i, choice := range q.choices {
		fmt.Fprintf(&text, "\n%d. %s", i+1, strconv.Quote(str(choice["label"])))
	}
	return text.String()
}

func ciBearerToken(token string) bool {
	return token != "" && !strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' })
}

func ciPreflightError(err error) error {
	if reason, ok := err.(ciError); ok {
		return ciNotSent(reason)
	}
	return ciNotSent("Не удалось проверить настройки канала")
}

func ciObject(v any) object {
	obj, _ := v.(object)
	return obj
}

func ciPositiveID(id string) bool {
	n, err := strconv.ParseInt(id, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == id
}

func ciID(v any) string {
	n, _ := v.(json.Number)
	if !ciPositiveID(string(n)) {
		return ""
	}
	return string(n)
}

const errCIResponse = ciError("Не удалось проверить ответ сервиса")

func ciRequest(ctx context.Context, endpoint, token string, payload object, sendChannel string) (any, error) {
	method := http.MethodGet
	var data []byte
	if payload != nil {
		method, data = http.MethodPost, jsonBytes(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, ciError("Не удалось подготовить запрос")
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if sendChannel == "webhook" {
		req.Header.Set("Idempotency-Key", str(payload["id"]))
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		// В ошибке запроса может быть адрес с токеном бота
		return nil, ciError("Не удалось связаться с сервисом уведомлений")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, ciRequestError(sendChannel, res.StatusCode)
	}
	if sendChannel == "webhook" {
		return nil, nil
	}
	if strings.Contains(res.Header.Get("Link"), `rel="next"`) {
		return nil, ciError("В GitHub больше 100 комментариев. Ответьте через sdlc ci answer")
	}
	body, err := readLimited(res.Body, 2<<20, "ci")
	if err != nil {
		return nil, ciError("Не удалось прочитать ответ сервиса в пределах 2 МБ")
	}
	value, err := strictJSON(body)
	if err != nil {
		return nil, errCIResponse
	}
	return value, nil
}

func ciRequestError(sendChannel string, status int) error {
	switch {
	case sendChannel == "telegram" && status == http.StatusBadRequest:
		return ciNotSent("Telegram отклонил отправку (HTTP 400). Проверьте ID в SDLC_TELEGRAM_USER_ID и убедитесь, что адресат отправил боту первое сообщение")
	case sendChannel == "github" && status == http.StatusBadRequest:
		return ciNotSent("GitHub отклонил запрос (HTTP 400). Проверьте данные для создания issue")
	case sendChannel != "" && status == http.StatusUnauthorized:
		return ciNotSent("Сервис отклонил отправку (HTTP 401). Проверьте токен канала")
	case sendChannel == "telegram" && status == http.StatusForbidden:
		return ciNotSent("Telegram отклонил отправку (HTTP 403). Проверьте, что адресат отправил боту первое сообщение и не заблокировал его")
	case sendChannel != "" && status == http.StatusForbidden:
		return ciNotSent("Сервис отклонил отправку (HTTP 403). Проверьте права токена на отправку")
	case sendChannel == "github" && status == http.StatusNotFound:
		return ciNotSent("GitHub отклонил запрос (HTTP 404). Проверьте доступ токена к репозиторию и настройки Issues")
	case sendChannel == "github" && status == http.StatusGone:
		return ciNotSent("GitHub отклонил отправку (HTTP 410). Проверьте, включены ли Issues в репозитории")
	case sendChannel == "github" && status == http.StatusUnprocessableEntity:
		return ciNotSent("GitHub отклонил запрос (HTTP 422). Проверьте настройки issue и доступ исполнителя к репозиторию. Возможно, сработала защита от спама")
	}
	return ciError("Сервис уведомлений отклонил запрос")
}

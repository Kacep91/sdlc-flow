package flow

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"
)

var ciTelegramSecret = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

type ciTelegramBot struct {
	url, id, user string
}

func telegramBot() (ciTelegramBot, error) {
	token := os.Getenv("SDLC_TELEGRAM_BOT_TOKEN")
	id, secret, _ := strings.Cut(token, ":")
	user := os.Getenv("SDLC_TELEGRAM_USER_ID")
	if !ciPositiveID(user) {
		return ciTelegramBot{}, ciError("В SDLC_TELEGRAM_USER_ID укажите положительный числовой ID")
	}
	if !ciPositiveID(id) || !ciTelegramSecret.MatchString(secret) {
		return ciTelegramBot{}, ciError("Проверьте токен в SDLC_TELEGRAM_BOT_TOKEN")
	}
	return ciTelegramBot{"https://api.telegram.org/bot" + token + "/", id, user}, nil
}

func (b ciTelegramBot) call(ctx context.Context, method string, params object) (any, error) {
	sendChannel := ""
	if method == "sendMessage" {
		sendChannel = "telegram"
	}
	result, err := ciRequest(ctx, b.url+method, "", params, sendChannel)
	if err != nil {
		return nil, err
	}
	reply := ciObject(result)
	if reply["ok"] != true {
		return nil, ciError("Telegram отклонил запрос")
	}
	return reply["result"], nil
}

func (b ciTelegramBot) private(message object) bool {
	chat := ciObject(message["chat"])
	return chat["type"] == "private" && ciID(chat["id"]) == b.user
}

func (b ciTelegramBot) sent(message object) bool {
	from := ciObject(message["from"])
	return b.private(message) && from["is_bot"] == true && ciID(from["id"]) == b.id
}

func sendTelegramQuestion(ctx context.Context, q deferredQuestion) (object, error) {
	b, err := telegramBot()
	if err != nil {
		return nil, ciPreflightError(err)
	}
	text := "SDLC Flow\n" + ciDeadlineText(q) + "\n\n" + ciQuestionText(q.Question) + "\n\nОтветьте на это сообщение."
	if len(q.Question.choices) > 0 {
		text += " Укажите номер варианта или напишите свой ответ."
	}
	if utf8.RuneCountInString(text) > 4096 {
		return nil, ciNotSent("Сообщение длиннее 4096 символов. Выберите другой канал вместо Telegram")
	}
	result, err := b.call(ctx, "sendMessage", object{
		"chat_id":              json.Number(b.user),
		"text":                 text,
		"link_preview_options": object{"is_disabled": true},
		"reply_markup":         object{"force_reply": true},
	})
	if err != nil {
		return nil, err
	}
	message := ciObject(result)
	id := ciID(message["message_id"])
	if id == "" || !b.sent(message) {
		return nil, ciError("Не удалось подтвердить отправку в личный чат Telegram")
	}
	return object{"bot_id": b.id, "chat_id": b.user, "message_id": id}, nil
}

func collectTelegramReply(ctx context.Context, q deferredQuestion, receipt object) (string, error) {
	b, err := telegramBot()
	if err != nil {
		return "", err
	}
	id := str(receipt["message_id"])
	if !ciPositiveID(id) || receipt["bot_id"] != b.id || receipt["chat_id"] != b.user {
		return "", ciError("Проверьте бота, чат и номер сообщения в квитанции Telegram")
	}
	// С offset можно подтвердить и потерять ответы на другие вопросы
	result, err := b.call(ctx, "getUpdates", object{
		"timeout": 0, "limit": 100, "allowed_updates": []string{"message", "edited_message"},
	})
	if err != nil {
		return "", err
	}
	updates, ok := result.([]any)
	if !ok {
		return "", errCIResponse
	}
	if len(updates) >= 100 {
		return "", ciError("У бота уже 100 обновлений. Ответьте через sdlc ci answer")
	}
	// Правка может идти после исходного ответа в той же выдаче
	edited := stringSet{}
	for _, update := range updates {
		edit := ciObject(ciObject(update)["edited_message"])
		if editID := ciID(edit["message_id"]); editID != "" && b.private(edit) {
			edited[editID] = true
		}
	}
	var invalid error
	for _, update := range updates {
		message := ciObject(ciObject(update)["message"])
		replyID := ciID(message["message_id"])
		from := ciObject(message["from"])
		original := ciObject(message["reply_to_message"])
		if replyID == "" || !b.private(message) || ciID(from["id"]) != b.user || from["is_bot"] == true ||
			!b.sent(original) || ciID(original["message_id"]) != id ||
			message["forward_origin"] != nil || message["forward_date"] != nil ||
			message["forward_from"] != nil || message["forward_from_chat"] != nil || message["forward_sender_name"] != nil ||
			message["is_automatic_forward"] == true || message["via_bot"] != nil {
			continue
		}
		if edited[replyID] || message["edit_date"] != nil {
			invalid = ciError("Ответ изменен. Пришлите новый ответ на исходное сообщение бота")
			continue
		}
		text := strings.TrimSpace(str(message["text"]))
		if strings.HasPrefix(text, "/sdlc ") {
			var matches bool
			text, matches = strings.CutPrefix(text, "/sdlc "+q.ID+" ")
			if !matches {
				continue
			}
		}
		if _, err := ciResponse(q, text); err != nil {
			invalid = ciError("Неверный формат ответа. Пришлите новый ответ на исходное сообщение бота")
			continue
		}
		return strings.TrimSpace(text), nil
	}
	return "", invalid
}

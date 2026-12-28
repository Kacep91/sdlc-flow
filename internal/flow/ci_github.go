package flow

import (
	"context"
	"maps"
	"os"
	"regexp"
	"strings"
)

var (
	ciGitHubLogin = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,38}$`)
	ciGitHubName  = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,100}$`)
)

type ciGitHubRepo struct {
	url, token, id, assignee string
}

func privateGitHubRepo(ctx context.Context) (ciGitHubRepo, error) {
	name := os.Getenv("SDLC_GITHUB_REPO")
	owner, repo, _ := strings.Cut(name, "/")
	g := ciGitHubRepo{
		url:      "https://api.github.com/repos/" + name,
		token:    os.Getenv("SDLC_GITHUB_TOKEN"),
		assignee: os.Getenv("SDLC_GITHUB_ASSIGNEE"),
	}
	if !ciBearerToken(g.token) {
		return g, ciError("Проверьте токен в SDLC_GITHUB_TOKEN")
	}
	if !ciGitHubLogin.MatchString(owner) || !ciGitHubName.MatchString(repo) || repo == "." || repo == ".." {
		return g, ciError("В SDLC_GITHUB_REPO укажите репозиторий в формате owner/name")
	}
	if !ciGitHubLogin.MatchString(g.assignee) {
		return g, ciError("В SDLC_GITHUB_ASSIGNEE укажите логин исполнителя")
	}
	result, err := ciRequest(ctx, g.url, g.token, nil, "")
	if err != nil {
		return g, ciError("Не удалось проверить репозиторий GitHub. Проверьте имя и права токена")
	}
	info := ciObject(result)
	g.id = ciID(info["id"])
	if g.id == "" || !strings.EqualFold(str(info["full_name"]), name) || info["private"] != true || info["visibility"] != "private" {
		return g, ciError("Не удалось подтвердить, что указанный репозиторий GitHub приватный")
	}
	return g, nil
}

func (g ciGitHubRepo) issue(ctx context.Context, q deferredQuestion, receipt object) (object, error) {
	endpoint := g.url + "/issues"
	var payload object
	body := gitHubQuestionBody(q)
	// В старых вопросах срок не указывали. В новых его удаление считаем правкой
	withDeadline := receipt == nil || receipt["with_deadline"] == true
	if withDeadline {
		body = ciDeadlineText(q) + " " + body
	}
	sendChannel := ""
	if receipt == nil {
		sendChannel = "github"
		payload = object{
			"title":     "SDLC Flow - вопрос " + q.ID[:min(12, len(q.ID))],
			"body":      body,
			"assignees": []string{g.assignee},
		}
	} else {
		endpoint += "/" + str(receipt["number"])
	}
	result, err := ciRequest(ctx, endpoint, g.token, payload, sendChannel)
	if err != nil {
		return nil, err
	}
	issue := ciObject(result)
	if receipt != nil && (issue["state"] != "open" || issue["body"] != body) {
		return nil, ciError("Вопрос в GitHub закрыт или изменен. Ответьте через sdlc ci answer")
	}
	id, issueNumber := ciID(issue["id"]), ciID(issue["number"])
	if id == "" || issueNumber == "" || issue["pull_request"] != nil ||
		(issue["repository_url"] != nil && !strings.EqualFold(str(issue["repository_url"]), g.url)) {
		return nil, errCIResponse
	}
	assignees, _ := issue["assignees"].([]any)
	if len(assignees) != 1 {
		return nil, ciError("В GitHub у вопроса должен быть один исполнитель")
	}
	user := ciObject(assignees[0])
	userID := ciID(user["id"])
	if userID == "" || !strings.EqualFold(str(user["login"]), g.assignee) {
		return nil, ciError("В GitHub не удалось подтвердить исполнителя")
	}
	current := object{"repo_id": g.id, "issue_id": id, "number": issueNumber, "assignee_id": userID}
	if withDeadline {
		current["with_deadline"] = true
	}
	return current, nil
}

func gitHubQuestionBody(q deferredQuestion) string {
	instruction := "Оставьте комментарий в формате `/sdlc " + q.ID + " текст`."
	if len(q.Question.choices) > 0 {
		instruction += " Вместо текста можно указать номер варианта."
	}
	// Отступ оставляет все строки в блоке кода, даже если в вопросе есть разметка
	escape := strings.NewReplacer("\n", "\n    ", "@", `\u0040`, "#", `\u0023`, "://", `\u003a//`)
	return instruction + "\n\n    " + escape.Replace(ciQuestionText(q.Question))
}

func sendGitHubQuestion(ctx context.Context, q deferredQuestion) (object, error) {
	g, err := privateGitHubRepo(ctx)
	if err != nil {
		return nil, ciPreflightError(err)
	}
	if ctx.Err() != nil {
		return nil, ciNotSent("Отправка отменена после проверки репозитория GitHub")
	}
	return g.issue(ctx, q, nil)
}

func collectGitHubReply(ctx context.Context, q deferredQuestion, receipt object) (string, error) {
	number := str(receipt["number"])
	if !ciPositiveID(number) || !amendmentID.MatchString(q.ID) {
		return "", ciError("Неверная квитанция GitHub")
	}
	g, err := privateGitHubRepo(ctx)
	if err != nil {
		return "", err
	}
	if g.id != receipt["repo_id"] {
		return "", ciError("Изменился репозиторий GitHub")
	}
	current, err := g.issue(ctx, q, receipt)
	if err != nil {
		return "", err
	}
	if !maps.Equal(receipt, current) {
		return "", ciError("В GitHub изменился вопрос или его исполнитель")
	}
	url := g.url + "/issues/" + number
	result, err := ciRequest(ctx, url+"/comments?per_page=100", g.token, nil, "")
	if err != nil {
		return "", err
	}
	comments, ok := result.([]any)
	if !ok {
		return "", errCIResponse
	}
	if len(comments) >= 100 {
		return "", ciError("В GitHub уже 100 комментариев. Ответьте через sdlc ci answer")
	}
	prefix := "/sdlc " + q.ID + " "
	var invalid error
	for _, entry := range comments {
		comment := ciObject(entry)
		created := str(comment["created_at"])
		if ciID(ciObject(comment["user"])["id"]) != receipt["assignee_id"] || created == "" || created != comment["updated_at"] ||
			(comment["issue_url"] != nil && !strings.EqualFold(str(comment["issue_url"]), url)) {
			continue
		}
		answer, found := strings.CutPrefix(str(comment["body"]), prefix)
		if !found {
			continue
		}
		if _, err := ciResponse(q, answer); err != nil {
			invalid = ciError("Неверный формат ответа. Оставьте новый комментарий по образцу в вопросе")
			continue
		}
		return strings.TrimSpace(answer), nil
	}
	return "", invalid
}

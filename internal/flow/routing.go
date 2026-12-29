package flow

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	tieredMatrix         = "tiered"
	subscriptionMatrix   = "subscription-v1"
	subscriptionMatrixV2 = "subscription-v2"
	goProvider           = "opencode-go"
	ccProvider           = "command-code"
	claudeProvider       = "claude-code"
	opusModel            = "claude-opus-5-5"
)

type modelRoute struct{ provider, model, thinking string }

func routeOf(selection object) modelRoute {
	return modelRoute{str(selection["provider"]), str(selection["model"]), str(selection["thinking"])}
}

func (r modelRoute) selection() object {
	return object{"provider": r.provider, "model": r.model, "thinking": r.thinking}
}

func (r modelRoute) physical() string {
	model := strings.ToLower(r.model)
	if strings.EqualFold(r.provider, ccProvider) && (model == "deepseek/deepseek-v4.1-flash" || model == "z-ai/glm-5.3-flash") {
		return model[strings.IndexByte(model, '/')+1:]
	}
	return model
}

var (
	goDeepSeek     = modelRoute{goProvider, "deepseek-v4.1-flash", "low"}
	goDeepSeekHigh = modelRoute{goProvider, "deepseek-v4.1-flash", "high"}
	ccDeepSeek     = modelRoute{ccProvider, "deepseek/deepseek-v4.1-flash", "high"}
	ccDeepSeekLow  = modelRoute{ccProvider, "deepseek/deepseek-v4.1-flash", "low"}
	goMiniMax      = modelRoute{goProvider, "minimax-m3.1-flash", "high"}
	goGLM          = modelRoute{goProvider, "glm-5.3-flash", "low"}
	ccGLM          = modelRoute{ccProvider, "z-ai/glm-5.3-flash", "low"}
	astra63        = modelRoute{astraProvider, astraModel, "medium"}
	astra62        = modelRoute{astraProvider, "gpt-6.2-astra", "medium"}
	sol62          = modelRoute{astraProvider, "gpt-6.2-sol", "medium"}
	terra61        = modelRoute{astraProvider, "gpt-6.1-terra", "low"}
	opus           = modelRoute{claudeProvider, opusModel, "medium"}
)

var originalSubscriptionRoles = map[string]modelRoute{
	"explore": goDeepSeek, "plan": {astraProvider, "gpt-6.2-sol", "high"},
	"plan_review": {goProvider, "glm-5.4", "medium"}, "code": sol62, "tests": goGLM,
	"mini_review": astra62, "review": {goProvider, "glm-5.4", "high"},
}

var subscriptionRoutes = map[string][]modelRoute{
	"explore":        {goDeepSeek, ccDeepSeekLow, terra61},
	"plan":           {astra63, goDeepSeek, ccDeepSeek},
	"plan_review":    {opus, sol62},
	"code":           {sol62, goDeepSeek, ccDeepSeek},
	"tests":          {goGLM, ccGLM, terra61},
	"mini_review":    {astra62, goDeepSeekHigh, ccDeepSeek, goMiniMax},
	"review":         {opus, astra63},
	"format_advisor": {astra63, goDeepSeek, ccDeepSeek},
	// red_advisor видит сами изменения, поэтому ему доступны только модели ревьюеров
	"red_advisor": {astra63, goDeepSeekHigh, ccDeepSeek},
}

var subscriptionV2Routes = map[string][]modelRoute{
	"explore":        {{ccProvider, "meta/muse-ember-1.1", "low"}, goDeepSeek, terra61},
	"plan":           {astra63, goDeepSeek, ccDeepSeek},
	"plan_review":    {opus, sol62},
	"code":           {ccGLM, goGLM, terra61},
	"tests":          {ccDeepSeekLow, goDeepSeek, {astraProvider, "gpt-6-luna", "xhigh"}},
	"mini_review":    {goDeepSeekHigh, ccDeepSeek, astra62},
	"review":         {astra63, opus},
	"format_advisor": {astra63, goDeepSeek, ccDeepSeek},
	"red_advisor":    {astra63, goDeepSeekHigh, ccDeepSeek, astra62},
}

func (c *config) routesFor(lane string) []modelRoute {
	if c.tiered() {
		if lane == "format_advisor" || lane == "red_advisor" {
			return []modelRoute{astra63}
		}
		selection, ok := c.roles[lane]
		if !ok {
			return nil
		}
		first := routeOf(selection)
		if next, ok := c.fallbacks[lane]; ok && next != first {
			return []modelRoute{first, next}
		}
		return []modelRoute{first}
	}
	if c.routeMatrix == subscriptionMatrixV2 {
		return subscriptionV2Routes[lane]
	}
	return subscriptionRoutes[lane]
}

func (c *config) enableSubscriptionRoutes(value any) error {
	policy, err := fields(value, "matrix usage_credits_disabled", "route_policy")
	if err != nil {
		return err
	}
	matrix := str(policy["matrix"])
	if (matrix != subscriptionMatrix && matrix != subscriptionMatrixV2) || policy["usage_credits_disabled"] != true {
		return errors.New("route_policy requires subscription-v1 or subscription-v2 and confirmation that usage credits are disabled")
	}
	for _, role := range roles {
		expected := originalSubscriptionRoles[role]
		if matrix == subscriptionMatrixV2 {
			expected = subscriptionV2Routes[role][0]
		}
		if routeOf(c.roles[role]) != expected {
			if matrix == subscriptionMatrix {
				return errors.New("subscription-v1 requires the original seven-role profile: " + role)
			}
			return errors.New("subscription-v2 requires the exact seven-role profile: " + role)
		}
	}
	if matrix == subscriptionMatrix {
		for _, role := range roles {
			c.roles[role] = subscriptionRoutes[role][0].selection()
		}
	}
	c.routeMatrix = matrix
	c.subscriptionRoutes = true
	return nil
}

const (
	quotaExhausted       = "subscription_quota"
	routesUnavailable    = "subscription_routes_unavailable"
	unknownResetCooldown = 15 * time.Minute
)

type subscriptionQuota struct {
	reset time.Time
}

func (subscriptionQuota) Error() string { return quotaExhausted }

const routeCooldownName = ".route-cooldown.json"

type routeReservation struct{ lane, owner string }

func (c *config) reservation(lane string, candidate modelRoute) (routeReservation, bool) {
	if lane != "red_advisor" {
		return routeReservation{lane, lane}, true
	}
	// После совета по RED модель не может сама внести правки или заменить второго ревьюера
	for _, owner := range []string{"review", "mini_review"} {
		if slices.Contains(c.routesFor(owner), candidate) {
			return routeReservation{lane, owner}, true
		}
	}
	return routeReservation{}, false
}

type routeState struct {
	directory *runDirectory
	mu        sync.Mutex
	used      map[routeReservation]stringSet
	active    map[routeReservation]map[string]int
}

func (s *routeState) cooldown(ctx context.Context, provider string, update time.Time) (time.Time, error) {
	var until time.Time
	err := s.directory.withGate(func(gate *os.File) error { return waitAmendGate(ctx, gate) }, func() error {
		resets, err := s.directory.read(routeCooldownName, 1024)
		if err != nil {
			return err
		}
		if !validCooldown(resets) {
			return errors.New("invalid subscription cooldown")
		}
		if ms, ok := integer(resets[provider]); ok {
			until = time.UnixMilli(int64(ms))
		}
		if !update.IsZero() && update.UnixMilli() > until.UnixMilli() {
			if resets == nil {
				resets = object{}
			}
			resets[provider] = int(update.UnixMilli())
			return s.directory.replace(routeCooldownName, resets)
		}
		return nil
	})
	return until, err
}

func validCooldown(resets object) bool {
	for key, value := range resets {
		ms, ok := integer(value)
		if !ok || ms <= 0 || (key != goProvider && key != ccProvider && key != astraProvider && key != claudeProvider) {
			return false
		}
	}
	return true
}

var routeConflicts = map[string][]string{
	"plan": {"plan_review"}, "plan_review": {"plan"},
	"code":  {"tests", "mini_review", "review", "extra_review"},
	"tests": {"code", "mini_review", "review", "extra_review"}, "mini_review": {"code", "tests", "review"},
	"review":       {"code", "tests", "mini_review", "extra_review"},
	"extra_review": {"code", "tests", "review"},
}

func (s *routeState) claim(matrix string, reservation routeReservation, candidate modelRoute) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	model := candidate.physical()
	for _, other := range routeConflicts[reservation.owner] {
		if matrix == tieredMatrix && slices.Contains(writers, reservation.owner) && slices.Contains(writers, other) {
			continue
		}
		red := routeReservation{"red_advisor", other}
		if s.used[red][model] || s.active[red][model] != 0 {
			return "model_conflict"
		}
		if matrix == subscriptionMatrixV2 && model == goDeepSeek.model &&
			((reservation.lane == "tests" && other == "mini_review") || (reservation.lane == "mini_review" && other == "tests")) {
			continue
		}
		peer := routeReservation{other, other}
		if s.used[peer][model] || s.active[peer][model] != 0 {
			return "model_conflict"
		}
	}
	if s.active == nil {
		s.active = map[routeReservation]map[string]int{}
	}
	if s.active[reservation] == nil {
		s.active[reservation] = map[string]int{}
	}
	s.active[reservation][model]++
	return ""
}

func (s *routeState) complete(reservation routeReservation, candidate modelRoute, used bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	model := candidate.physical()
	s.active[reservation][model]--
	if used {
		if s.used == nil {
			s.used = map[routeReservation]stringSet{}
		}
		if s.used[reservation] == nil {
			s.used[reservation] = stringSet{}
		}
		s.used[reservation][model] = true
	}
}

// При смене подписки повторяем только запрос к модели. За саму попытку,
// проверки, вопросы и применение патча отвечает вызывающий код
func (w *workflow) invokeRouted(ctx context.Context, lane string, from modelRoute, images bool,
	invoke func(context.Context, modelRoute) (roleResult, error)) (roleResult, error) {
	var result roleResult
	var trace []object
	for _, candidate := range w.config.routesFor(lane) {
		if err := routeContextError(ctx); err != nil {
			return result, err
		}
		if from != (modelRoute{}) {
			if candidate != from {
				continue
			}
			from = modelRoute{}
		}
		if images && !w.supportsImages(candidate) {
			trace = append(trace, merge(candidate.selection(), object{"outcome": "images_unsupported"}))
			continue
		}
		reservation, allowed := w.config.reservation(lane, candidate)
		if !allowed {
			trace = append(trace, merge(candidate.selection(), object{"outcome": "skipped_private_context"}))
			continue
		}
		until, err := w.routeState.cooldown(ctx, candidate.provider, time.Time{})
		if err != nil {
			return result, routeCooldownError(ctx)
		}
		if time.Now().Before(until) {
			trace = append(trace, merge(candidate.selection(), object{"outcome": "skipped_" + quotaExhausted}))
			continue
		}
		if reason := w.routeState.claim(w.config.routeMatrix, reservation, candidate); reason != "" {
			trace = append(trace, merge(candidate.selection(), object{"outcome": "skipped_" + reason}))
			continue
		}
		attempt, err := invoke(ctx, candidate)
		if ctxErr := routeContextError(ctx); ctxErr != nil {
			err = ctxErr
		}
		var limit subscriptionQuota
		quota := errors.As(err, &limit)
		w.routeState.complete(reservation, candidate, attempt.started && !quota)
		outcome := "response"
		if quota {
			outcome = quotaExhausted
			if limit.reset.IsZero() {
				limit.reset = time.Now().Add(unknownResetCooldown)
			}
			if _, saveErr := w.routeState.cooldown(ctx, candidate.provider, limit.reset); saveErr != nil {
				err, quota = routeCooldownError(ctx), false
			}
		} else if err != nil {
			outcome = "failed"
		}
		trace = append(trace, merge(candidate.selection(), object{"outcome": outcome}))
		attempt.process = merge(attempt.process, object{"routing": trace})
		attempt.route = candidate
		result = attempt
		if !quota {
			return result, err
		}
	}
	result.process = merge(result.process, object{"routing": trace})
	return result, piFailure{code: routesUnavailable}
}

func routeCooldownError(ctx context.Context) error {
	if err := routeContextError(ctx); err != nil {
		return err
	}
	return piFailure{code: "subscription_cooldown_unavailable"}
}

func routeContextError(ctx context.Context) error {
	if ctx.Err() == context.DeadlineExceeded {
		return piFailure{code: piProcess}
	}
	return ctx.Err()
}

var ccPlanQuota = regexp.MustCompile(`^You've reached your (?:weekly|monthly|daily) usage limit for your plan\. Your limit resets at ([^ ]+)\. Please wait for the window to reset or upgrade your plan to continue\.$`)
var codexPlanQuota = regexp.MustCompile(`^You have hit your ChatGPT usage limit \([a-z0-9 _-]+ plan\)\. Try again in ~([0-9]{1,6}) min\.$`)

func piSubscriptionQuota(provider, message string) (subscriptionQuota, bool) {
	if provider == astraProvider {
		if match := codexPlanQuota.FindStringSubmatch(message); match != nil {
			minutes, err := time.ParseDuration(match[1] + "m")
			if err == nil {
				// Pi округляет до минут время, оставшееся до сброса квоты.
				// Добавляем минуту, чтобы не повторить запрос раньше срока
				return subscriptionQuota{reset: time.Now().Add(minutes + time.Minute)}, true
			}
		}
	}
	body := strings.TrimSpace(message)
	if rest, ok := strings.CutPrefix(body, "429"); ok {
		trimmed := strings.TrimSpace(rest)
		if tail, colon := strings.CutPrefix(trimmed, ":"); colon {
			body = strings.TrimSpace(tail)
		} else if trimmed != rest {
			body = trimmed
		}
	}
	if provider == goProvider && body == "GoUsageLimitError" {
		return subscriptionQuota{}, true
	}
	value, err := strictJSON([]byte(body))
	if err != nil {
		return subscriptionQuota{}, false
	}
	if envelope, ok := value.(object); ok && envelope["error"] != nil {
		value = envelope["error"]
	}
	// Транспорт, совместимый с OpenAI, может вернуть ошибку без обертки error,
	// в том числе в виде массива с одним элементом
	if list, ok := value.([]any); provider == goProvider && ok && len(list) == 1 {
		value = list[0]
	}
	providerError, _ := value.(object)
	switch provider {
	case goProvider:
		return subscriptionQuota{}, providerError["type"] == "GoUsageLimitError"
	case ccProvider:
		if providerError["type"] == "rate_limit_error" && providerError["code"] == "RATE_LIMITED" {
			if match := ccPlanQuota.FindStringSubmatch(str(providerError["message"])); match != nil {
				reset, err := time.Parse(time.RFC3339Nano, match[1])
				return subscriptionQuota{reset: reset}, err == nil
			}
		}
	case astraProvider:
		for _, key := range []string{"type", "code"} {
			switch str(providerError[key]) {
			case "usage_limit_reached", "subscription_sharing_usage_limit_exceeded", "subscription_sharing_workplace_individual_usage_limit_exceeded":
				if reset, ok := integer(providerError["resets_at"]); ok && reset > 0 {
					return subscriptionQuota{reset: time.Unix(int64(reset), 0)}, true
				}
				return subscriptionQuota{}, true
			}
		}
	}
	return subscriptionQuota{}, false
}

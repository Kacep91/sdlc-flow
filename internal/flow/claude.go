package flow

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"slices"
	"time"
)

// CLI проверяет типы полей, но поддерживает не все ключевые слова JSON Schema.
// Поэтому набор полей и значения для каждого статуса проверяем в validateResponse
func claudeReviewSchema(allowRepair bool) string {
	paths := ""
	if allowRepair {
		paths = `"repair_paths":{"type":"array","items":{"type":"string"}},`
	}
	return `{"type":"object","properties":{"status":{"enum":["approve","reject","question"]},"reason":{"type":"string"},` + paths +
		`"question":{"type":"string"},"choices":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"label":{"type":"string"}},"required":["id","label"],"additionalProperties":false}}},"required":["status"],"additionalProperties":false}`
}

const structuredOutput = "StructuredOutput"

var claudeIsolationFlags = []string{"--safe-mode", "--setting-sources", "", "--settings", `{"disableAllHooks":true}`}

func claudeEnv() []string {
	env := []string{
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "CLAUDE_CODE_DISABLE_FAST_MODE=1", "DISABLE_AUTOUPDATER=1",
		"ENABLE_CLAUDEAI_MCP_SERVERS=false", "DISABLE_COMPACT=1", "CLAUDE_CODE_MAX_RETRIES=0",
		"CLAUDE_CODE_NONSTREAMING_TIMEOUT_RETRIES=0", "MAX_STRUCTURED_OUTPUT_RETRIES=1",
	}
	// Чтобы Claude использовал локальную сессию и Keychain, не передаем из окружения
	// ключи API, токены, настройки шлюзов и провайдера биллинга, пути к другим конфигам
	for _, key := range []string{"PATH", "HOME", "USER", "LOGNAME", "TMPDIR"} {
		if value, found := os.LookupEnv(key); found {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func claudeSubscription(result processResult, err error) bool {
	if err != nil || result.code != 0 {
		return false
	}
	value, err := strictJSON(result.stdout)
	auth, _ := value.(object)
	return err == nil && auth["loggedIn"] == true && auth["authMethod"] == "claude.ai" && auth["apiProvider"] == "firstParty" &&
		slices.Contains([]string{"pro", "max", "ultra", "team", "enterprise"}, str(auth["subscriptionType"]))
}

func (w *workflow) claudeCLI(ctx context.Context, dir string, env []string) (binary, issue string) {
	binary, err := exec.LookPath("claude")
	if err != nil {
		return "", "claude_process"
	}
	auth, err := runProcess(ctx, slices.Concat([]string{binary}, claudeIsolationFlags, []string{"auth", "status", "--json"}), dir,
		min(w.config.timeout, 10*time.Second), 16<<10, nil, env, false)
	if !claudeSubscription(auth, err) {
		return "", "claude_subscription_required"
	}
	return binary, ""
}

// Проверяем только основные маршруты нужного уровня. Перед самим вызовом
// проверяем подписку снова, так как за время работы авторов вход мог измениться.
func (w *workflow) preflightClaude(tier string) error {
	roles := w.config.roles
	if roles["review"]["provider"] != claudeProvider &&
		(tier == "S" || roles["plan_review"]["provider"] != claudeProvider) &&
		(tier != "L" || roles["extra_review"]["provider"] != claudeProvider) {
		return nil
	}
	until, err := w.routeState.cooldown(w.ctx, claudeProvider, time.Time{})
	if err != nil || time.Now().Before(until) {
		return err
	}
	_, issue := w.claudeCLI(w.ctx, w.piDir, claudeEnv())
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if issue != "" {
		return w.stopFor(issue, stageFailure(issue, ""))
	}
	return nil
}

func (w *workflow) callClaude(ctx context.Context, role string, inv invocation) (processResult, any, error) {
	dir, err := os.MkdirTemp("", "flow-claude-")
	if err != nil {
		return processResult{}, nil, piFailure{code: "claude_process"}
	}
	defer os.RemoveAll(dir)
	env := claudeEnv()
	binary, issue := w.claudeCLI(ctx, dir, env)
	if issue != "" {
		return processResult{}, nil, piFailure{code: issue}
	}
	argv := slices.Concat([]string{binary}, claudeIsolationFlags, []string{
		"--print", "--tools", "", "--allowedTools", structuredOutput,
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--disable-slash-commands",
		"--no-chrome", "--no-session-persistence", "--permission-mode", "dontAsk", "--permission-prompts", "none",
		"--model", str(inv.selection["model"]), "--effort", str(inv.selection["thinking"]), "--max-turns", "1",
		"--output-format", "stream-json", "--verbose", "--include-partial-messages",
		"--json-schema", claudeReviewSchema(w.config.tiered() && patchReviewer(role)), "--system-prompt", inv.system + " " + inv.guidance,
	})
	payload := inv.payload
	limit := w.config.outputLimit
	if len(inv.images) != 0 {
		argv = append(argv, "--input-format", "stream-json", "--replay-user-messages")
		blocks := []object{{"type": "text", "text": string(inv.payload)}}
		for _, image := range inv.imageProof {
			blocks = append(blocks, object{"type": "image", "source": object{"type": "base64", "media_type": image.mime,
				"data": base64.StdEncoding.EncodeToString(image.data)}})
		}
		payload = jsonLine(object{"type": "user", "message": object{"role": "user", "content": blocks}})
		// В replay может вернуться весь запрос. Ограничиваем место под его копию
		// в буфере отдельно, чтобы она не расходовала лимит ответа
		limit += min(len(payload)+4096, int(^uint(0)>>1)-limit)
	}
	result, err := runProcess(ctx, argv, dir, w.config.timeout, limit, payload, env, false)
	if err != nil {
		result.code = -1
		return result, nil, piFailure{code: "claude_process"}
	}
	if result.code != 0 && result.code != 1 {
		return result, nil, piFailure{code: "claude_process"}
	}
	answer, err := claudeResponse(result.stdout, result.code, inv)
	return result, answer, err
}

func claudeImageReplay(message object, inv invocation) bool {
	blocks, ok := message["content"].([]any)
	if !ok || message["role"] != "user" || len(blocks) != 1+len(inv.imageProof) {
		return false
	}
	text, _ := blocks[0].(object)
	if text["type"] != "text" || str(text["text"]) != string(inv.payload) {
		return false
	}
	for i, proof := range inv.imageProof {
		block, _ := blocks[i+1].(object)
		source, _ := block["source"].(object)
		if block["type"] != "image" || source["type"] != "base64" || source["media_type"] != proof.mime {
			return false
		}
		data, err := base64.StdEncoding.Strict().DecodeString(str(source["data"]))
		if err != nil || !bytes.Equal(data, proof.data) {
			return false
		}
	}
	return true
}

func claudeResponse(output []byte, exitCode int, inv invocation) (any, error) {
	failure := piFailure{code: "claude_event_protocol"}
	if len(output) == 0 || output[len(output)-1] != '\n' {
		return nil, failure
	}
	lines := bytes.Split(output[:len(output)-1], []byte{'\n'})
	model := str(inv.selection["model"])
	var session string
	var rateInfo, terminal object
	material, replayed, assistant, assistantError := false, false, false, false
	for _, line := range lines {
		value, err := strictJSON(line)
		event, ok := value.(object)
		if err != nil || !ok {
			return nil, failure
		}
		if terminal != nil {
			if event["type"] == "system" && event["subtype"] == "session_state_changed" && event["state"] == "idle" && event["session_id"] == session {
				continue
			}
			return nil, failure
		}
		var blocks []any
		if str(event["type"]) == "system" && str(event["subtype"]) == "init" {
			tools, toolsOK := stringList(event["tools"])
			mcp, mcpOK := event["mcp_servers"].([]any)
			if level, present := event["effort"]; present && level != inv.selection["thinking"] {
				return nil, failure
			}
			if session != "" || !hasText(event["session_id"]) || event["model"] != model || event["apiKeySource"] != "none" || event["fast_mode_state"] == "on" ||
				!toolsOK || (len(tools) != 0 && !slices.Equal(tools, []string{structuredOutput})) || !mcpOK || len(mcp) != 0 {
				return nil, failure
			}
			session = str(event["session_id"])
			continue
		}
		if session == "" || event["session_id"] != session || event["parent_tool_use_id"] != nil {
			return nil, failure
		}
		switch str(event["type"]) {
		case "system":
			switch str(event["subtype"]) {
			case "permission_denied", "compact_boundary", "api_retry":
				return nil, failure
			}
		case "user":
			if len(inv.images) != 0 && event["isReplay"] == true {
				message, _ := event["message"].(object)
				if replayed || material || !claudeImageReplay(message, inv) {
					return nil, piFailure{code: "claude_image_attestation"}
				}
				replayed = true
			}
		case "rate_limit_event":
			rateInfo, ok = event["rate_limit_info"].(object)
			if !ok {
				return nil, failure
			}
			if rateInfo["isUsingOverage"] == true || rateInfo["overageStatus"] == "allowed" || rateInfo["overageStatus"] == "allowed_warning" {
				return nil, piFailure{code: "claude_usage_credits_enabled"}
			}
		case "stream_event":
			stream, _ := event["event"].(object)
			switch str(stream["type"]) {
			case "message_start":
				message, _ := stream["message"].(object)
				if message["model"] != model {
					return nil, failure
				}
			case "content_block_start":
				blocks = []any{stream["content_block"]}
			case "content_block_delta":
				material = true
			}
		case "assistant":
			message, _ := event["message"].(object)
			if message["model"] == "<synthetic>" && event["error"] == "rate_limit" {
				assistantError = true
				continue
			}
			if message["model"] != model || event["error"] != nil {
				return nil, failure
			}
			assistant = true
			blocks, ok = message["content"].([]any)
			if !ok {
				return nil, failure
			}
		case "result":
			terminal = event
		default:
			return nil, failure
		}
		for _, item := range blocks {
			block, _ := item.(object)
			switch str(block["type"]) {
			case "text", "thinking", "redacted_thinking":
			case "tool_use":
				if block["name"] != structuredOutput {
					return nil, failure
				}
			default:
				return nil, failure
			}
			material = true
		}
	}
	denials, ok := terminal["permission_denials"].([]any)
	if terminal == nil || !ok || len(denials) != 0 || !hasText(terminal["uuid"]) {
		return nil, failure
	}
	if len(inv.images) != 0 && !replayed {
		return nil, piFailure{code: "claude_image_attestation"}
	}
	for _, key := range []string{"terminal_reason", "stop_reason"} {
		if _, ok := terminal[key].(string); terminal[key] != nil && !ok {
			return nil, failure
		}
	}
	terminalReason := str(terminal["terminal_reason"])
	apiErrorStatus, _ := integer(terminal["api_error_status"])
	rejected := rateInfo["status"] == "rejected"
	if terminal["is_error"] == true && rejected && !material && !assistant && terminal["structured_output"] == nil &&
		(terminal["subtype"] == "error_during_execution" || terminal["subtype"] == "success") &&
		(terminal["terminal_reason"] == nil || terminalReason == "api_error") && terminal["startup_failure_reason"] == nil && apiErrorStatus == 429 &&
		(rateInfo["overageStatus"] == nil || rateInfo["overageStatus"] == "rejected") &&
		slices.Contains([]string{"five_hour", "seven_day", "seven_day_opus"}, str(rateInfo["rateLimitType"])) {
		if reset, ok := integer(rateInfo["resetsAt"]); ok && int64(reset) > time.Now().Unix() {
			return nil, subscriptionQuota{reset: time.Unix(int64(reset), 0)}
		}
	}
	if terminal["subtype"] == "error_max_structured_output_retries" && !rejected && !assistantError {
		return nil, piFailure{code: piAssistantResponse, hint: "Return one JSON object matching the supplied schema."}
	}
	if exitCode != 0 || terminal["subtype"] != "success" || terminal["is_error"] != false || rejected || assistantError || !assistant ||
		(terminalReason != "" && terminalReason != "completed") || terminal["api_error_status"] != nil || terminal["deferred_tool_use"] != nil ||
		!slices.Contains([]string{"", "end_turn", "tool_use"}, str(terminal["stop_reason"])) {
		return nil, piFailure{code: "claude_process"}
	}
	answer, ok := terminal["structured_output"].(object)
	if !ok {
		return nil, piFailure{code: piAssistantResponse, hint: "Return one JSON object matching the supplied schema."}
	}
	return answer, nil
}

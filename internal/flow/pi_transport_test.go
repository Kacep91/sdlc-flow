package flow

// Запрос может уйти по другой подписке, только если провайдер подтвердил, что квота исчерпана.
// В Go выбираем разрешенные адреса по провайдеру модели и назначению процесса.
// Заглушка fetch записывает запросы без выхода в сеть

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	ccChatEndpoint         = "https://api.commandcode.ai/provider/v1/chat/completions"
	ccClassifyEndpoint     = "https://api.commandcode.ai/provider/v1/systemone"
	goChatEndpoint         = "https://opencode.ai/inference/go/openai/v1/chat/completions"
	goClassifyEndpoint     = "https://opencode.ai/inference/go/systemone/v1/systemone"
	vercelClassifyEndpoint = "https://ai-gateway.vercel.sh/typesafe/v1/systemone"
	codexEndpoint          = "https://chatgpt.com/backend-api/codex/responses"
	refreshEndpoint        = "https://auth.openai.com/oauth/token"
	foreignEndpoint        = "https://example.invalid/v1/chat/completions"
)

// Подменяем fetch после установки проверки URL, как это делает Pi при запуске
const roleProbe = `
import { readFile } from 'node:fs/promises';

const spec = JSON.parse(await readFile(process.argv[2], 'utf8'));
const received = [];
globalThis.fetch = async (input, options = {}) => {
  received.push({ url: String(input?.url ?? input), method: options.method ?? 'GET', redirect: options.redirect ?? null });
  return { ok: true, status: 200, text: async () => 'ok', json: async () => ({}) };
};
const passed = [];
const blocked = [];
for (const url of spec.probes) {
  try {
    await globalThis.fetch(url, { method: 'POST' });
    passed.push(url);
  } catch {
    blocked.push(url);
  }
}
process.stdout.write(JSON.stringify({ passed, blocked, received }));
`

// Вызываем classify через SDK, как в jev.mjs, чтобы проверить именно тот fetch,
// который обертка передает для выбранной модели
const jevProbe = `
import { readFile } from 'node:fs/promises';

const spec = JSON.parse(await readFile(process.env.PROBE_SPEC, 'utf8'));
const received = [];
globalThis.fetch = async (input, options = {}) => {
  received.push({ url: String(input?.url ?? input), method: options.method ?? 'GET', redirect: options.redirect ?? null });
  return { ok: true, status: 200, text: async () => 'ok', json: async () => ({}) };
};
const { ModelRuntime } = await import(process.env.PROBE_SDK);
await new ModelRuntime().classify({ provider: spec.provider, id: 'typesafe-ai/jev-1.16.0' }, {}, {});
const report = globalThis.__report ?? { passed: [], blocked: [], received: [] };
report.received = received;
process.stdout.write(JSON.stringify(report));
`

// Обертка меняет только classify, поэтому остальной SDK здесь не нужен
const stubSDK = `
export class ModelRuntime {
  async classify(model, context, options) {
    const { readFile } = await import('node:fs/promises');
    const spec = JSON.parse(await readFile(process.env.PROBE_SPEC, 'utf8'));
    const passed = [], blocked = [];
    for (const url of spec.probes) {
      try {
        await options.fetch(url, { method: 'POST' });
        passed.push(url);
      } catch {
        blocked.push(url);
      }
    }
    globalThis.__report = { passed, blocked, received: [] };
    return { answers: {} };
  }
}
`

type guardedCall struct {
	URL      string `json:"url"`
	Method   string `json:"method"`
	Redirect any    `json:"redirect"`
}

type transportReport struct {
	Passed   []string      `json:"passed"`
	Blocked  []string      `json:"blocked"`
	Received []guardedCall `json:"received"`
}

// Передаем те же аргументы, что и при запуске роли Pi в roles.go
func roleArgv(provider, model, thinking string) []string {
	return []string{"pi", "--print", "--mode", "json", "--no-tools", "--no-extensions", "--no-mcp",
		"--no-session", "--no-context-files", "--no-skills", "--no-prompt-templates", "--no-themes",
		"--approve", "--offline", "--provider", provider, "--model", model, "--thinking", thinking,
		"--system-prompt", "role instructions"}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

type transportCase struct {
	dir     string
	node    string
	spec    string
	agent   string
	specSet bool
}

// В PATH оставляем только каталог с заглушками pi и node, чтобы транспорт запускал их сам
func transportFixture(t *testing.T, probes []string, jevProvider string) transportCase {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required for the guarded transport: %v", err)
	}
	dir := t.TempDir()
	spec := filepath.Join(dir, "probes.json")
	data, err := json.Marshal(object{"provider": jevProvider, "probes": probes})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(spec, data, 0o600); err != nil {
		t.Fatal(err)
	}
	agent := filepath.Join(dir, "agent")
	sdk := filepath.Join(agent, "install", "releases", "1.0.0", "node_modules",
		"@earendil-works", "pi-coding-agent", "dist")
	if err := os.MkdirAll(sdk, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agent, "install", "current-version"), []byte("1.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sdk, "index.js"), []byte(stubSDK), 0o600); err != nil {
		t.Fatal(err)
	}
	scripts := map[string]string{
		// Для роли и каталога проверяем адреса через глобальный fetch
		"pi": "#!/bin/sh\nexec " + shellQuote(node) + " " + shellQuote(filepath.Join(dir, "role.mjs")) +
			" " + shellQuote(spec) + "\n",
		// Как и в jev.mjs, первым аргументом передаем каталог агента
		"node": "#!/bin/sh\nexec " + shellQuote(node) + " --input-type=module --eval " +
			shellQuote(jevProbe) + " " + shellQuote(agent) + "\n",
	}
	if err := os.WriteFile(filepath.Join(dir, "role.mjs"), []byte(roleProbe), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("PROBE_SPEC", spec)
	t.Setenv("PROBE_SDK", filepath.Join(sdk, "index.js"))
	return transportCase{dir: dir, node: node, spec: spec, agent: agent}
}

func runTransport(t *testing.T, fixture transportCase, argv []string, traffic piTraffic, provider string) transportReport {
	t.Helper()
	w := workflow{piDir: fixture.dir, config: &config{subscriptionRoutes: true, timeout: 20 * time.Second, outputLimit: 1 << 20}}
	result, err := w.runPiTransport(context.Background(), argv, traffic, provider, 20*time.Second, 1<<20, nil)
	if err != nil || result.code != 0 {
		t.Fatalf("transport failed: %v (code %d): %s", err, result.code, result.stderr)
	}
	var report transportReport
	if err := json.Unmarshal(result.stdout, &report); err != nil {
		t.Fatalf("probe output is not JSON: %v: %s", err, result.stdout)
	}
	return report
}

// Для каждого разрешенного адреса есть вызов fetch с методом POST.
// Запросы к запрещенным адресам не доходят до fetch.
// Переход по редиректам запрещен для всех запросов
func expectGuard(t *testing.T, report transportReport, passed, refused []string) {
	t.Helper()
	for _, url := range passed {
		if !slices.Contains(report.Passed, url) {
			t.Errorf("%s must pass for its own provider and purpose; passed %v", url, report.Passed)
		}
		if !slices.ContainsFunc(report.Received, func(call guardedCall) bool {
			return call.URL == url && call.Method == "POST"
		}) {
			t.Errorf("%s was not delivered as a POST", url)
		}
	}
	for _, url := range refused {
		if !slices.Contains(report.Blocked, url) {
			t.Errorf("%s must be refused before dispatch; passed %v", url, report.Passed)
		}
		if slices.ContainsFunc(report.Received, func(call guardedCall) bool { return call.URL == url }) {
			t.Errorf("%s was refused only after the request reached fetch", url)
		}
	}
	for _, call := range report.Received {
		if call.Redirect != "error" {
			t.Errorf("%s would follow a redirect: %#v", call.URL, call.Redirect)
		}
	}
}

func TestPiTransportKeepsEachSubscriptionOnItsOwnEndpoints(t *testing.T) {
	probes := []string{ccChatEndpoint, goChatEndpoint, ccClassifyEndpoint, goClassifyEndpoint,
		vercelClassifyEndpoint, codexEndpoint, refreshEndpoint, foreignEndpoint}
	others := []string{ccChatEndpoint, goChatEndpoint, ccClassifyEndpoint, goClassifyEndpoint,
		codexEndpoint, refreshEndpoint, foreignEndpoint}

	t.Run("command code role", func(t *testing.T) {
		fixture := transportFixture(t, probes, "")
		report := runTransport(t, fixture, roleArgv("command-code", "deepseek/deepseek-v4.1-flash", "low"),
			piModelTraffic, "command-code")
		expectGuard(t, report, []string{ccChatEndpoint},
			[]string{goChatEndpoint, ccClassifyEndpoint, goClassifyEndpoint, vercelClassifyEndpoint, codexEndpoint, refreshEndpoint, foreignEndpoint})
	})

	t.Run("opencode go role", func(t *testing.T) {
		fixture := transportFixture(t, probes, "")
		report := runTransport(t, fixture, roleArgv("opencode-go", "deepseek-v4.1-flash", "low"),
			piModelTraffic, "opencode-go")
		expectGuard(t, report, []string{goChatEndpoint},
			[]string{ccChatEndpoint, ccClassifyEndpoint, goClassifyEndpoint, vercelClassifyEndpoint, codexEndpoint, refreshEndpoint, foreignEndpoint})
	})

	t.Run("codex role keeps the subscription refresh", func(t *testing.T) {
		fixture := transportFixture(t, probes, "")
		report := runTransport(t, fixture, roleArgv("openai-codex", "gpt-6.3-astra", "medium"),
			piModelTraffic, "openai-codex")
		expectGuard(t, report, []string{codexEndpoint, refreshEndpoint},
			[]string{ccChatEndpoint, goChatEndpoint, ccClassifyEndpoint, goClassifyEndpoint, vercelClassifyEndpoint, foreignEndpoint})
	})

	t.Run("catalog and classifier traffic reach no model or refresh route", func(t *testing.T) {
		catalog := transportFixture(t, probes, "")
		expectGuard(t, runTransport(t, catalog, []string{"pi", "--list-models"}, piCatalogTraffic, ""), nil, probes)

		classifier := transportFixture(t, probes, "")
		classifierArgv := []string{"node", "--input-type=module", "--eval", "bridge", "agent", "pi_role_schema"}
		report := runTransport(t, classifier, classifierArgv, piJevTraffic, "")
		expectGuard(t, report, nil, probes)
	})

	t.Run("classifier is bound to the Vercel provider route", func(t *testing.T) {
		fixture := transportFixture(t, probes, "vercel-ai-gateway")
		classifierArgv := []string{"node", "--input-type=module", "--eval", "bridge", "agent", "pi_role_schema"}
		report := runTransport(t, fixture, classifierArgv, piJevTraffic, "")
		expectGuard(t, report, []string{vercelClassifyEndpoint}, others)
	})

	t.Run("classifier on a retired provider reaches no endpoint", func(t *testing.T) {
		fixture := transportFixture(t, probes, "opencode-go")
		classifierArgv := []string{"node", "--input-type=module", "--eval", "bridge", "agent", "pi_role_schema"}
		report := runTransport(t, fixture, classifierArgv, piJevTraffic, "")
		expectGuard(t, report, nil, probes)
	})

	t.Run("an unsupported provider is refused before the process starts", func(t *testing.T) {
		fixture := transportFixture(t, probes, "")
		w := workflow{piDir: fixture.dir, config: &config{subscriptionRoutes: true, timeout: 20 * time.Second, outputLimit: 1 << 20}}
		result, err := w.runPiTransport(context.Background(), roleArgv("fixture", "model-explore", "off"),
			piModelTraffic, "fixture", 20*time.Second, 1<<20, nil)
		if err == nil {
			t.Fatalf("an unknown provider must not start a process: %#v", result)
		}
		if result.started || len(result.stdout) != 0 {
			t.Fatalf("the refused transport still ran: %#v", result)
		}
	})
}

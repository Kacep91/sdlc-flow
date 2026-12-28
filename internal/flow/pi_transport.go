package flow

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"time"
)

var piFlags = []string{
	"--print",
	"--mode",
	"json",
	"--no-tools",
	"--no-extensions",
	"--no-mcp",
	"--no-session",
	"--no-context-files",
	"--no-skills",
	"--no-prompt-templates",
	"--no-themes",
	"--approve",
	"--offline",
}

type piTraffic uint8

const (
	piModelTraffic piTraffic = iota
	piCatalogTraffic
	piJevTraffic
)

// Pi заменяет глобальный fetch при запуске. Даже после замены нужно проверять
// итоговый URL с учетом настроек модели и авторизации
const piSubscriptionTransport = `
import http from 'node:http';
import https from 'node:https';
import http2 from 'node:http2';
import {syncBuiltinESMExports} from 'node:module';

const blocked = () => { throw new Error('Flow blocked a non-subscription Pi endpoint'); };
// A model override can select an API SDK that bypasses fetch.
http.request = http.get = https.request = https.get = http2.connect = blocked;
syncBuiltinESMExports();
let fetch = globalThis.fetch;
const restrictFetch = (endpoints) => async (input, options) => {
  const url = new URL(input?.url ?? input);
  if (!endpoints.includes(url.href) || (options?.method ?? input?.method) !== 'POST') {
    blocked();
  }
  return fetch(input, { ...options, redirect: 'error' });
};
const guardedFetch = restrictFetch(allowed);
Object.defineProperty(globalThis, 'fetch', {
  get: () => guardedFetch,
  set: (next) => { if (next !== guardedFetch) fetch = next; },
});
// Codex otherwise tries WebSocket before the guarded HTTP transport.
Object.defineProperty(globalThis, 'WebSocket', {
  get: () => undefined,
  set: () => {},
});
`

// Уже в classify ограничиваем fetch адресом Jev в Vercel AI Gateway,
// чтобы при смене данных авторизации в Pi запрос не ушел по другой подписке
const piJevSubscriptionTransport = `
const {readFile} = await import('node:fs/promises');
const {join} = await import('node:path');
const {pathToFileURL} = await import('node:url');
const install = join(process.argv[1], 'install');
const version = (await readFile(join(install, 'current-version'), 'utf8')).trim();
if (!/^[\w+-][\w.+-]*$/.test(version)) process.exit(1);
const sdk = join(install, 'releases', version, 'node_modules/@earendil-works/pi-coding-agent/dist/index.js');
const {ModelRuntime} = await import(pathToFileURL(sdk).href);
const classify = ModelRuntime.prototype.classify;
const jevEndpoints = new Map([
  ['vercel-ai-gateway', 'https://ai-gateway.vercel.sh/typesafe/v1/systemone'],
]);
ModelRuntime.prototype.classify = function (model, context, options) {
  return classify.call(this, model, context, {...options, fetch: restrictFetch([jevEndpoints.get(model.provider)])});
};
`

func piTransportModule(traffic piTraffic, provider string) (string, error) {
	allowed := []string{}
	switch traffic {
	case piModelTraffic:
		switch provider {
		case goProvider:
			allowed = []string{"https://opencode.ai/inference/go/openai/v1/chat/completions", "https://opencode.ai/zen/go/v1/chat/completions"}
		case ccProvider:
			allowed = []string{"https://api.commandcode.ai/provider/v1/chat/completions"}
		case astraProvider:
			allowed = []string{"https://chatgpt.com/backend-api/codex/responses", "https://auth.openai.com/oauth/token"}
		default:
			return "", errors.New("unsupported subscription Pi provider")
		}
	case piCatalogTraffic, piJevTraffic:
	default:
		return "", errors.New("unsupported subscription Pi traffic")
	}
	module := "const allowed = " + string(jsonBytes(allowed)) + ";\n" + piSubscriptionTransport
	if traffic == piJevTraffic {
		module += piJevSubscriptionTransport
	}
	return module, nil
}

func (w *workflow) runPiTransport(ctx context.Context, argv []string, traffic piTraffic, provider string, timeout time.Duration, limit int, payload []byte) (processResult, error) {
	var env []string
	if w.config.subscriptionRoutes {
		guard, err := piTransportModule(traffic, provider)
		if err != nil {
			return processResult{}, err
		}
		for _, entry := range os.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			if key != "NODE_OPTIONS" && key != "NODE_TLS_REJECT_UNAUTHORIZED" {
				env = append(env, entry)
			}
		}
		module := base64.StdEncoding.EncodeToString([]byte(guard))
		env = append(env, "NODE_OPTIONS=--import=data:text/javascript;base64,"+module)
	}
	return runProcess(ctx, argv, w.piDir, timeout, limit, payload, env, false)
}

import { readFile } from 'node:fs/promises';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const [agent, failure] = process.argv.slice(1);
if (!['pi_assistant_response', 'pi_role_schema'].includes(failure)) process.exit(1);
const install = join(agent, 'install');
const version = (await readFile(join(install, 'current-version'), 'utf8')).trim();
if (!/^[\w+-][\w.+-]*$/.test(version)) process.exit(1);
const sdk = join(install, 'releases', version, 'node_modules/@earendil-works/pi-coding-agent/dist/index.js');
const { ModelRuntime } = await import(pathToFileURL(sdk).href);
const provider = 'vercel-ai-gateway';
const modelId = 'typesafe-ai/jev-1.16.0';
const signal = AbortSignal.timeout(2500);

async function classify() {
  const models = await ModelRuntime.create({ allowModelNetwork: false, signal });
  const available = await models.getAvailableOfType('classifier', provider, { signal });
  const model = available.find(item => item.provider === provider && item.id === modelId);
  if (!model) return;
  const result = await models.classify(model, {
    state: { failure, completed: true, tools: false },
    questions: { action: { type: 'choice', instructions: 'Classify the completed role response failure.',
      criteria: { correct: 'A malformed response can be corrected by the same role.', stop: 'Not a formatting problem.' } } },
  }, { signal, timeoutMs: 2000, maxRetries: 0 });
  const action = result?.answers?.action;
  if (result?.stopReason === 'stop' && action?.type === 'choice' && ['correct', 'stop'].includes(action.choice)) {
    process.stdout.write(action.choice);
  }
}

try {
  await classify();
} catch {
  // Any classification failure yields empty stdout and exit 0.
}

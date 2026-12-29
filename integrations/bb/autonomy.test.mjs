// Запускаем настоящий sdlc с временным профилем и репозиторием
// BB и Pi заменяем локальными заглушками. Нужны Git и Python 3
//
// После сборки плагина запустите из integrations/bb
// FLOW_BIN="$(command -v sdlc)" FLOW_UI_DIST="$PWD/dist" npm test
// Для другой сборки укажите в FLOW_BIN абсолютный путь к sdlc
// В BB_SDK_RUNTIME можно указать путь к plugin-sdk-runtime.js,
// в REACT_BASE - папку с React 19, react-dom и jsdom (по умолчанию папка теста)
// Если не указать FLOW_BIN или FLOW_UI_DIST, node autonomy.test.mjs пропустит тест без артефактов сборки

import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { chmodSync, existsSync, lstatSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, renameSync, symlinkSync, unlinkSync, writeFileSync } from "node:fs";
import { registerHooks } from "node:module";
import { createRequire } from "node:module";
import { join } from "node:path";
import { DatabaseSync } from "node:sqlite";
import { pathToFileURL } from "node:url";
import { inflateSync } from "node:zlib";

const FLOW = process.env.FLOW_BIN;
const DIST = process.env.FLOW_UI_DIST;
const SDK = process.env.BB_SDK_RUNTIME ??
  "/Applications/bb.app/Contents/Resources/app.asar.unpacked/node_modules/bb-app/server/dist/plugin-sdk-runtime.js";
const REACT_BASE = process.env.REACT_BASE ?? import.meta.dirname;
if (!FLOW || !DIST) {
  const message = "Укажите FLOW_BIN (бинарник sdlc) и FLOW_UI_DIST (каталог сборки с server.js и app.js).";
  if (process.argv.includes("--require-artifacts")) {
    console.error("FAIL: " + message);
    process.exit(1);
  }
  console.log("SKIP: " + message);
  process.exit(0);
}
if (![FLOW, join(DIST, "server.js"), join(DIST, "app.js")].every(existsSync)) {
  console.error("FAIL: Проверьте FLOW_BIN и FLOW_UI_DIST. Нужны sdlc, server.js и app.js.");
  process.exit(1);
}
if (!existsSync(SDK)) {
  console.error("FAIL: Укажите в BB_SDK_RUNTIME путь к plugin-sdk-runtime.js из BB.");
  process.exit(1);
}

let require;
try {
  require = createRequire(join(REACT_BASE, "package.json"));
  for (const id of ["react", "react/jsx-runtime", "react-dom/client", "jsdom"]) require.resolve(id);
} catch {
  console.error("FAIL: Нужны React 19, react-dom и jsdom в каталоге плагина или в REACT_BASE.");
  process.exit(1);
}

const watchdog = setTimeout(() => {
  console.log("FAIL: the bounded offline test did not finish in 120 s");
  process.exit(2);
}, 120_000);

const sdkURL = pathToFileURL(SDK).href;
const serverURL = pathToFileURL(join(DIST, "server.js")).href;
const appURL = pathToFileURL(join(DIST, "app.js")).href;
registerHooks({
  resolve(specifier, context, next) {
    if (specifier === "@get-bb/plugin-sdk") return { url: sdkURL, shortCircuit: true };
    return next(specifier, context);
  },
});

const { experimental_BbHttpError } = await import(sdkURL);
const { default: plugin } = await import(serverURL);

const SOURCE = 'def slugify(value):\n    return "-".join(value.lower().split())\n';
const BUFFER_FIXTURE = Buffer.from(SOURCE, "utf8");
const CODE = 'def slugify(value):\n    return "-".join(filter(None, value.strip().lower().replace(" ", "-").split("-")))\n';
const TESTS = [
  "import unittest",
  "",
  "from slug import slugify",
  "",
  "",
  "class SlugifyTest(unittest.TestCase):",
  "    def test_trims_and_joins_on_whitespace(self):",
  '        self.assertEqual(slugify("  Hello  World "), "hello-world")',
  "",
  "    def test_collapses_repeated_separators(self):",
  '        self.assertEqual(slugify("--Hello--World--"), "hello-world")',
  "",
].join("\n");
const CHECK = [
  "import sys, unittest, os, base64",
  'if os.environ.get("SDLC_ARTIFACTS"): open(os.path.join(os.environ["SDLC_ARTIFACTS"], "screen.png"), "wb").write(base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"))',
  "sys.path.insert(0, '.')",
  "suite = unittest.defaultTestLoader.discover('tests')",
  "result = unittest.TextTestRunner(verbosity=0).run(suite)",
  "sys.exit(0 if result.wasSuccessful() else 4)",
  "",
].join("\n");

const storageRoot = mkdtempSync(join(process.env.TMPDIR ?? "/tmp", "flow-bb-autonomy-"));
process.env.XDG_CONFIG_HOME = join(storageRoot, "xdg");
delete process.env.SDLC_CONFIG;
const repo = createRepository(join(storageRoot, "repo"));
const profile = join(storageRoot, "profile.json");
writeFileSync(profile, JSON.stringify(profileConfig()), { mode: 0o600 });
const projectId = "prj_23456789ab";
const threadId = "thr_23456789ab";
const environmentId = "env_23456789ab";
const hostId = "host_23456789ab";

function createRepository(root) {
  mkdirSync(root, { recursive: true, mode: 0o700 });
  chmodSync(root, 0o700);
  const git = (...args) => spawnSync("/usr/bin/git", args, { cwd: root, encoding: "utf8" });
  assert.equal(git("init", "-q").status, 0);
  // Synthetic history goes straight into the object database: no add/commit.
  const payloads = [["slug.py", BUFFER_FIXTURE]];
  let stream = "commit refs/heads/main\nmark :1\n";
  stream += "committer Fixture <fixture@example.invalid> 1700000000 +0000\n";
  stream += `data ${Buffer.byteLength("baseline")}\nbaseline\n`;
  for (const [path, content] of payloads) {
    stream += `M 100644 inline ${path}\n`;
    stream += `data ${content.length}\n${content.toString("utf8")}\n`;
  }
  const imported = spawnSync("/usr/bin/git", ["fast-import", "--quiet"], { cwd: root, input: stream, encoding: "utf8" });
  assert.equal(imported.status, 0, imported.stderr);
  assert.equal(git("symbolic-ref", "HEAD", "refs/heads/main").status, 0);
  for (const [path, content] of payloads) writeFileSync(join(root, path), content);
  return realpathSync(root);
}

function profileConfig() {
  const roles = ["explore", "plan", "plan_review", "code", "tests", "mini_review", "review"];
  return {
    roles: Object.fromEntries(roles.map(role => [role, { provider: "fixture", model: "model-" + role, thinking: "off" }])),
    checks: [{ argv: ["python", "-I", "-B", "-S", "-c", CHECK], red_exit_codes: [4] }],
    input_paths: ["slug.py"], write_paths: { code: ["slug.py"], tests: ["tests/test_slug.py"] },
    timeout: 30,
    limits: { files: 8, input_bytes: 262144, output_bytes: 2097152, plan_retries: 0, repair_retries: 1 },
  };
}

const FAKE_PI = `#!/usr/bin/env python3
import base64, json, os, sys, time
if "--list-models" in sys.argv:
    print("provider model context max-out thinking images")
    for role in ["explore", "plan", "plan_review", "code", "tests", "mini_review", "review"]:
        print("fixture model-" + role + " 100000 10000 yes yes")
    sys.exit(0)
images = [{"type": "image", "mimeType": "image/png", "data": base64.b64encode(open(arg[1:], "rb").read()).decode()}
          for arg in sys.argv[1:] if arg.startswith("@")]
answers = json.load(open(os.environ["FAKE_PI_SCENARIO"]))
request = json.loads(sys.stdin.read())
with open(os.environ["FAKE_PI_CALLS"], "a") as log:
    log.write(json.dumps({"role": request["role"], "request": request, "images": images}) + "\\n")
if answers.get("_gate") and request["role"] == "explore":
    gate = answers["_gate"]
    open(gate + ".ready", "w").write("ready")
    deadline = time.monotonic() + 20
    while not os.path.exists(gate):
        if time.monotonic() >= deadline:
            sys.exit(9)
        time.sleep(0.02)
body = answers[request["role"]]
if "repair" in request["package"] or request["package"].get("acceptance", {}).get("candidate_attempt", 1) > 1:
    body = answers.get("_after_repair", {}).get(request["role"], body)
if request["role"] == "code" and "waves" in answers.get("plan", {}):
    [target] = request["package"]["write_paths"]
    body = {**body, "files": [file for file in body["files"] if file["path"] == target]}
if request["role"] == "explore" and "path_hints" not in request["package"]:
    body = {key: value for key, value in body.items() if key not in ("read", "code", "tests")}
if request["role"] == "explore" and body.get("status") == "ok" and '"tier"' in request["instruction"]:
    body.setdefault("tier", "M")
message = {"role": "assistant", "provider": sys.argv[sys.argv.index("--provider") + 1],
           "thinkingLevel": sys.argv[sys.argv.index("--thinking") + 1],
           "model": sys.argv[sys.argv.index("--model") + 1], "stopReason": "stop",
           "content": [{"type": "text", "text": json.dumps(body)}]}
for event in [{"type": "session"}, {"type": "agent_start"}, {"type": "message_end", "message": {"role": "user", "content": images}}, {"type": "message_end", "message": message},
              {"type": "agent_end", "willRetry": False}, {"type": "agent_settled", "aborted": False}]:
    print(json.dumps(event))
`;
const scenarioPath = join(storageRoot, "scenario.json");
writeFileSync(scenarioPath, JSON.stringify({
  explore: { status: "ok", findings: ["slugify joins and collapses"], read: ["slug.py"],
    code: ["slug.py"], tests: ["tests/test_slug.py"] },
  plan: { status: "ok", steps: ["trim and collapse"], interfaces: ["slugify(text) -> str"], acceptance: ["hello-world"] },
  plan_review: { status: "approve", reason: "covers the requirement" },
  code: { status: "ok", files: [{ path: "slug.py", text: CODE }] },
  tests: { status: "ok", files: [{ path: "tests/test_slug.py", text: TESTS }] },
  mini_review: { status: "approve", reason: "focused patch" },
  review: { status: "approve", reason: "checked evidence matches" },
}));
const bin = join(storageRoot, "bin");
mkdirSync(bin, { mode: 0o700 });
writeFileSync(join(bin, "pi"), FAKE_PI, { mode: 0o755 });
const cliEnv = { ...process.env, PATH: `${bin}:${process.env.PATH}`, FAKE_PI_SCENARIO: scenarioPath, FAKE_PI_CALLS: join(storageRoot, "calls.jsonl") };

const PNG = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC", "base64");

function messageInput(seq = 11, text = "Исправь slugify", attachments = []) {
  const turnId = `turn-${seq}`;
  const requestId = randomUUID();
  const row = (n, type, scope, data) => ({ id: randomUUID(), threadId, seq: n, createdAt: n, type, scope, data });
  const input = [{ type: "text", text, mentions: [] }, ...attachments];
  return {
    seq,
    message: { id: `message-${seq}`, kind: "conversation", threadId, turnId, messageSeq: seq,
      sourceSeqStart: seq, sourceSeqEnd: seq, createdAt: seq, startedAt: seq, role: "user", initiator: "user",
      text, attachments: attachments.length ? {
        imageUrls: [], webImages: 0,
        localFiles: attachments.filter(item => item.type === "localFile").length,
        localImages: attachments.filter(item => item.type === "localImage").length,
        localFilePaths: attachments.filter(item => item.type === "localFile").map(item => item.path),
        localImagePaths: attachments.filter(item => item.type === "localImage").map(item => item.path),
        localFileDetails: attachments.filter(item => item.type === "localFile").map(item => ({ path: item.path, name: item.name, sizeBytes: item.sizeBytes ?? null })),
      } : null, mentions: [], senderThreadId: null, systemMessageKind: "unlabeled",
      systemMessageSubject: null, turnRequest: { status: "accepted", kind: "message", isGrouped: false } },
    events: [
      row(seq, "client/turn/requested", { kind: "thread" }, { requestId, initiator: "user", input,
        direction: "outbound", senderThreadId: null, source: "tell", target: { kind: "auto", expectedTurnId: null },
        execution: { model: "fixture", permissionMode: "readonly", reasoningLevel: "off", serviceTier: "default", source: "client/turn/requested" },
        request: { method: "turn/start", params: {} } }),
      row(seq + 1, "turn/started", { kind: "turn", turnId }, { providerThreadId: "fixture" }),
      row(seq + 2, "turn/input/accepted", { kind: "turn", turnId }, { providerThreadId: "fixture", clientRequestId: requestId }),
    ],
  };
}

const LEGACY_MIGRATIONS = [`
    CREATE TABLE flow_runs (
      id TEXT PRIMARY KEY, threadId TEXT NOT NULL, environmentId TEXT NOT NULL, hostId TEXT NOT NULL,
      cwd TEXT NOT NULL, repo TEXT NOT NULL, terminalId TEXT NOT NULL UNIQUE, cli TEXT NOT NULL, fingerprint TEXT NOT NULL
    );
    CREATE INDEX flow_by_thread ON flow_runs(threadId);
    CREATE TABLE flow_amendments (
      runId TEXT NOT NULL REFERENCES flow_runs(id), id TEXT NOT NULL, terminalId TEXT NOT NULL UNIQUE,
      fingerprint TEXT NOT NULL, receipt TEXT NOT NULL, PRIMARY KEY (runId, id)
    );
  `, `
    ALTER TABLE flow_runs ADD COLUMN exitCode INTEGER CHECK (exitCode IN (0, 2, 3));
    ALTER TABLE flow_runs ADD COLUMN progress INTEGER NOT NULL DEFAULT 0 CHECK (progress BETWEEN 0 AND 2);
  `];

function host({ providerId = "pi", ...options } = {}, legacy = false) {
  const storage = realpathSync(mkdtempSync(join(storageRoot, "storage-")));
  let experimentalDirectory = storage;
  let environmentPath = repo;
  let roots = [repo];
  chmodSync(storage, 0o700);
  const sqlite = new DatabaseSync(join(storage, "host.db"));
  const settings = {
    binary: FLOW, profile,
    questionsVerified: false, amendmentsVerified: false, ...options,
  };
  const requests = [];
  const attachmentReads = [];
  const terminals = new Map();
  const migrationHistory = legacy ? [...LEGACY_MIGRATIONS] : [];
  const legacyRows = [];
  if (legacy) {
    for (const statement of LEGACY_MIGRATIONS) sqlite.exec(statement);
    const runId = "00000000-0000-0000-0000-000000000101";
    const amendmentId = "00000000-0000-0000-0000-000000000102";
    sqlite.prepare(`INSERT INTO flow_runs
      (id, threadId, environmentId, hostId, cwd, repo, terminalId, cli, fingerprint, exitCode, progress)
      VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
      .run(runId, "thr_56789abcde", environmentId, hostId, repo, repo, "term_56789abcde", FLOW, "legacy-run-value", 2, 2);
    sqlite.prepare(`INSERT INTO flow_amendments (runId, id, terminalId, fingerprint, receipt) VALUES (?, ?, ?, ?, ?)`)
      .run(runId, amendmentId, "term_6789abcdef", "legacy-amendment-value", "queued");
    for (const table of ["flow_runs", "flow_amendments"]) {
      legacyRows.push({ table, row: { ...sqlite.prepare(`SELECT * FROM ${table}`).get() } });
    }
  }
  let contract = {};
  let cli;
  let currentInput = messageInput();
  const threadReads = [];
  const eventReads = [];
  let handlers = {};
  let launchHandler = () => {};
  let checkoutHandler = () => {};
  let repoScanTruncated = false;
  let messageHandler = () => {};
  let settingsHandler = () => {};
  const db = {
    prepare(sql) {
      return sqlite.prepare(sql);
    },
    transaction(fn) {
      return (...args) => {
        sqlite.exec("BEGIN");
        try {
          const result = fn(...args);
          sqlite.exec("COMMIT");
          return result;
        } catch (error) {
          sqlite.exec("ROLLBACK");
          throw error;
        }
      };
    },
  };
  const bb = {
    cli: { register: command => { assert.equal(command.name, "flow"); assert.equal(cli, undefined); cli = command; } },
    settings: { define: definition => {
      assert.equal(definition.patchOnly.type, "boolean");
      assert.equal(definition.patchOnly.default, false);
      return { get: async () => {
        const snapshot = { ...settings };
        await settingsHandler(snapshot);
        return snapshot;
      } };
    } },
    storage: {
      database: () => db,
      migrate: (_db, steps) => {
        assert.ok(steps.length >= migrationHistory.length, "recorded migration history cannot be removed");
        for (const [index, statement] of migrationHistory.entries()) {
          assert.equal(steps[index], statement, `migration ${index} must match the installed statement byte for byte`);
        }
        db.transaction(() => { for (const step of steps.slice(migrationHistory.length)) sqlite.exec(step); })();
        migrationHistory.splice(0, migrationHistory.length, ...steps);
      },
      experimental_directory: () => experimentalDirectory,
    },
    rpc: { register: (value, registered) => { contract = value; handlers = registered; } },
    realtime: { publish() {} },
    sdk: {
      threads: {
        get: async ({ threadId: id }) => {
          threadReads.push(id);
          assert.equal(id, threadId, "the adapter must not inspect a foreign thread");
          return { id: threadId, providerId, projectId, environmentId, archivedAt: null, deletedAt: null };
        },
        message: async ({ threadId: id, seq }) => {
          threadReads.push(id);
          assert.equal(id, threadId);
          assert.equal(seq, currentInput.seq, "read the bound message, not the latest message");
          const result = { message: currentInput.message, before: [], after: [] };
          await messageHandler();
          return result;
        },
        events: { list: async ({ threadId: id, afterSeq, beforeSeq, limit, order, types }) => {
          threadReads.push(id);
          assert.equal(id, threadId);
          eventReads.push({ limit, order, types });
          assert.ok(Number.isFinite(Number(limit)) && Number(limit) > 0, "event reads must be bounded");
          assert.ok(Number(limit) <= 100, "Thread event limit cannot exceed 100");
          let rows = currentInput.events.filter(row => (!types || types.includes(row.type)) &&
            (afterSeq === undefined || row.seq > Number(afterSeq)) && (beforeSeq === undefined || row.seq < Number(beforeSeq)));
          rows = rows.toSorted((a, b) => order === "desc" ? b.seq - a.seq : a.seq - b.seq);
          return rows.slice(0, Number(limit));
        } },
      },
      projects: { attachments: { read: async ({ projectId: owner, path }) => {
        attachmentReads.push({ owner, path });
        if (path === "missing") throw new Error("missing");
        const bytes = path === "pixel" ? PNG : Buffer.from(path === "bad" ? "broken image" : "PRIVATE_ATTACHMENT_MARKER");
        return { bytes, sizeBytes: bytes.length, mimeType: path === "bad" || path === "pixel" ? "image/png" : "text/plain" };
      } } },
      system: { config: async () => ({ primaryHostId: hostId }) },
      environments: {
        get: async () => ({ id: environmentId, projectId, hostId, hostLifecycle: "active", status: "ready", path: environmentPath }),
        experimental_repos: async () => {
          await checkoutHandler();
          return { repos: roots.map(rootPath => ({ rootPath })), truncated: repoScanTruncated };
        },
      },
      terminals: {
        create: async request => {
          requests.push(request);
          const terminal = {
            id: request.id, title: request.title, environmentId, hostId, threadId: null,
            initialCwd: environmentPath, status: "running", lastUserInputAt: null,
          };
          await launchHandler(request, terminal);
          terminals.set(request.id, terminal);
          return terminal;
        },
        get: async ({ terminalId }) => {
          const terminal = terminals.get(terminalId);
          if (!terminal) throw new experimental_BbHttpError({ status: 404, code: "terminal_not_found", message: "not found" });
          return terminal;
        },
        output: async ({ terminalId }) => {
          const terminal = terminals.get(terminalId);
          return { status: terminal.status, exitCode: terminal.exitCode, closeReason: terminal.closeReason, truncated: false, chunks: [] };
        },
      },
    },
  };
  plugin(bb);
  const rpc = async (name, input) => {
    const checked = await contract[name].input["~standard"].validate(input);
    assert.equal(checked.issues, undefined, `${name} input: ${JSON.stringify(checked.issues)}`);
    const output = await handlers[name](checked.value);
    const valid = await contract[name].output["~standard"].validate(output);
    assert.equal(valid.issues, undefined, `${name} output: ${JSON.stringify(valid.issues)}`);
    return valid.value;
  };
  return {
    storage, sqlite, requests, terminals, rpc, attachmentReads, threadReads, eventReads, settings, legacyRows,
    validateStatus: value => contract.status.output["~standard"].validate(value),
    setExperimentalDirectory: value => { experimentalDirectory = value; },
    setRoots: value => { roots = [...value]; },
    setEnvironmentPath: value => { environmentPath = value; },
    input: value => { currentInput = value; },
    cli: async (argv, context = {}) => {
      assert.ok(cli, "the plugin registers the agent-facing Flow CLI");
      return cli.run(argv, { threadId, projectId, signal: new AbortController().signal, ...context });
    },
    hook: handler => { launchHandler = handler; },
    checkout: handler => { checkoutHandler = handler; },
    repoScan: truncated => { repoScanTruncated = truncated; },
    message: handler => { messageHandler = handler; },
    settingsRead: handler => { settingsHandler = handler; },
    status: scope => rpc("status", { threadId, ...scope }),
    start: body => rpc("start", { threadId, ...body }),
    prepare: body => rpc("prepare", { threadId, ...body }),
    result: runId => rpc("result", { threadId, runId }),
    analytics: () => rpc("analytics", { threadId }),
    amend: body => rpc("amend", { threadId, ...body }),
    question: (runId, questionId) => rpc("question", { threadId, runId, questionId }),
  };
}

function assertLegacyPreserved(host) {
  assert.equal(host.legacyRows.length, 2);
  assert.equal(host.sqlite.prepare("SELECT diagnostic FROM flow_runs WHERE id = ?").get(host.legacyRows[0].row.id).diagnostic, null);
  for (const { table, row } of host.legacyRows) {
    const actual = host.sqlite.prepare(`SELECT ${Object.keys(row).join(", ")} FROM ${table} WHERE id = ?`).get(row.id);
    assert.deepEqual({ ...actual }, row, `${table} keeps every original value after migration and new writes`);
  }
}

function launchRealRun(request, terminal) {
  const argv = request.start.argv;
  const result = spawnSync(argv[0], argv.slice(1), { cwd: terminal.initialCwd, env: cliEnv, encoding: "utf8", timeout: 90_000 });
  assert.equal(result.error, undefined, String(result.error));
  terminal.status = "exited";
  terminal.closeReason = "process-exit";
  terminal.exitCode = result.status;
}

function paths(input, code, tests) {
  return { input, code, tests };
}

function isolatedCheckout(m) {
  const folder = createRepository(mkdtempSync(join(storageRoot, "checkout-")));
  m.setEnvironmentPath(folder);
  m.setRoots([folder]);
  return folder;
}

function assertApplied(folder) {
  assert.equal(readFileSync(join(folder, "slug.py"), "utf8"), CODE);
  assert.equal(readFileSync(join(folder, "tests", "test_slug.py"), "utf8"), TESTS);
}

async function assertPatchOnce(m, folder, runId) {
  assert.equal(m.requests.length, 1);
  assert.deepEqual(m.requests[0].start.argv.filter(arg => arg === "--patch-only"), ["--patch-only"]);
  const inspection = await m.rpc("inspect", { threadId });
  assert.equal(inspection.patchOnly, undefined, "a one-time choice leaves the setting off");
  assert.equal(inspection.view.phase, "ready");
  assert.equal(inspection.view.report.projectApplied, undefined);
  assert.ok(readFileSync((await m.result(runId)).path).length > 0);
  assert.equal(readFileSync(join(folder, "slug.py"), "utf8"), SOURCE);
  assert.equal(existsSync(join(folder, "tests")), false);
}

let readyRun;
let appliedView;
let conflictView;
let conflictPatch;
let partialView;
let advisorFailureView;
let advisorProcessFailureView;
const stoppedViews = {};
const docsViews = {};
const privateStopText = "PRIVATE_STOP_DETAILS";

// из-за BOM в начале имени это два разных файла, хотя в отчёте имена могут выглядеть одинаково
{
  const savedScenario = readFileSync(scenarioPath);
  try {
    const scenario = JSON.parse(savedScenario);
    scenario.code.files.push({ path: "\ufeffslug.py", text: CODE });
    writeFileSync(scenarioPath, JSON.stringify(scenario));
    const m = host();
    const folder = isolatedCheckout(m);
    m.hook(launchRealRun);
    const prepared = await m.prepare({
      task: "Update slug.py and add its BOM-prefixed sibling and tests/test_slug.py.",
      paths: paths(["slug.py"], ["slug.py", "\ufeffslug.py"], ["tests/test_slug.py"]),
    });
    assert.equal(prepared.ready, true, JSON.stringify(prepared));
    assert.equal(readFileSync(join(folder, "slug.py"), "utf8"), SOURCE, "prepare never changes the project");
    assert.equal(existsSync(join(folder, "tests")), false);
    const runId = randomUUID();
    assert.equal(await m.start({ requestId: runId, preparationId: prepared.preparationId }), "submitted");
    assert.equal(m.sqlite.prepare("SELECT fingerprint FROM flow_runs WHERE id = ?").get(runId).fingerprint, "apply");
    assert.ok(!m.requests[0].start.argv.includes("--patch-only"));
    assertApplied(folder);
    assert.equal(readFileSync(join(folder, "\ufeffslug.py"), "utf8"), CODE);
    assert.equal(existsSync(join(folder, ".git", "index")), false, "applying the patch does not populate the empty index");
    m.settings.patchOnly = true;
    const status = await m.status({});
    assert.equal(status.phase, "ready");
    assert.equal(status.report.projectApplied, true, "the journal determines the result even after changing settings");
    assert.ok(status.steps.some(step => step.stage === "apply" && step.state === "ok"));
    appliedView = status;
    const report = await m.rpc("runReport", { threadId, runId });
    assert.match(report.summary, /Изменения применены/);
    assert.doesNotMatch(report.summary, /не примен/iu);
    const names = report.analytics.files.map(file => file.path);
    assert.equal(status.report.changedFiles, 3);
    assert.equal(names.length, 3, "BOM decoding cannot merge two distinct paths");
    assert.ok(names.includes("slug.py"));
    assert.ok(names.includes("\ufeffslug.py"), "octal-quoted patch path preserves its leading U+FEFF");
    const result = await m.result(runId);
    assert.equal(result.path, join(m.storage, "runs", runId, "out", "result.patch"));
    assert.match(cliJSON(await m.cli(["report", "--run-id", runId])).summary, /Изменения применены/);
    assert.deepEqual(Buffer.from((await m.rpc("downloadPatch", { threadId, runId })).data, "base64"), readFileSync(result.path));
    const journal = join(result.path, "..", "journal.jsonl");
    const original = readFileSync(journal, "utf8");
    const rows = original.trim().split("\n").map(JSON.parse);
    assert.equal(rows[0].apply_changes, true);
    const [publish, begin, end, terminal] = rows.slice(-4);
    assert.deepEqual(rows.slice(-4).map(row => [row.stage, row.event, row.status]), [
      ["publish", "finished", "ok"], ["apply", "started", undefined], ["apply", "finished", "ok"], ["run", "finished", "ok"],
    ]);
    assert.equal(terminal.publish_attempt_id, publish.attempt_id);
    assert.equal(begin.attempt_id, end.attempt_id);
    for (const row of [begin, end]) {
      assert.equal(row.candidate_attempt, publish.candidate_attempt);
      assert.equal(row.publish_attempt_id, publish.attempt_id);
    }
    try {
      const withoutApply = rows.filter(row => row.stage !== "apply");
      for (const invalid of [
        withoutApply,
        withoutApply.map(({ apply_changes, ...row }) => row),
        rows.filter(row => row !== end),
        rows.slice(0, -1),
        rows.map(row => row === begin ? { ...row, publish_attempt_id: "r1:999" } : row),
        rows.map(row => row === end ? { ...row, candidate_attempt: 2 } : row),
        rows.map(row => row === end ? { ...row, status: "stopped", reason_code: "apply_conflict" } : row),
      ]) {
        writeFileSync(journal, invalid.map(row => JSON.stringify(row)).join("\n") + "\n");
        const unconfirmed = await m.status({});
        assert.equal(unconfirmed.phase, "unknown", "a missing or unrelated apply cannot confirm success");
        assert.equal(unconfirmed.report, null);
        assert.deepEqual(await m.rpc("downloadPatch", { threadId, runId }), { state: "not_sent", reason: "result_unavailable" });
      }
    } finally { writeFileSync(journal, original); }
    console.log("PASS BB/paths: prepared run applies the checked patch, preserves distinct BOM paths and rejects inconsistent journals");
  } finally { writeFileSync(scenarioPath, savedScenario); }
}

function expectedCohort(overrides = {}) {
  return {
    runs: 0, firstAttempt: 0, recovered: 0, successUnclassified: 0, stopped: 0, unknown: 0, running: 0,
    stopReasons: [], observedRuns: 0, questions: 0, answers: { runs: 0, total: null }, waitMs: { runs: 0, total: null },
    reworks: { plan: 0, code: 0, tests: 0 }, startRetries: 0, formatErrors: [],
    repairUsage: { runs: 0, calls: null, measured: null, tokens: null }, ...overrides,
  };
}

// --- new path: prepare -> start -> real run -> confirmed result ----------------

{
  const m = host({ patchOnly: true });
  const inspection = await m.rpc("inspect", { threadId });
  assert.equal(inspection.patchOnly, true);
  assert.equal(inspection.workingTree, undefined);
  const prepared = await m.prepare({
    task: "Update slug.py so slugify trims and collapses separators, and add tests/test_slug.py.",
    paths: paths(["slug.py"], ["slug.py"], ["tests/test_slug.py"]),
  });
  assert.equal(typeof prepared, "object", JSON.stringify(prepared));
  assert.equal(prepared.ready, true, JSON.stringify(prepared));
  assert.equal(prepared.issue, "");
  assert.deepEqual(prepared.new_paths, ["tests/test_slug.py"]);
  assert.equal(Object.hasOwn(prepared, "digest"), false);
  assert.match(prepared.preparationId, /^[a-f0-9-]{36}$/);

  m.hook(launchRealRun);
  const requestId = randomUUID();
  const start = { requestId, preparationId: prepared.preparationId, patchOnly: inspection.patchOnly };
  const blocked = { state: "not_sent", reason: "binding" };
  assert.deepEqual(await m.start({ requestId, preparationId: prepared.preparationId }), blocked);
  m.settings.patchOnly = false;
  assert.deepEqual(await m.start(start), blocked, "a stale preparation cannot enable writes");
  assert.deepEqual(await m.start({ requestId, preparationId: prepared.preparationId }),
    { state: "not_sent", reason: "preparation" }, "refreshing the popup cannot upgrade patch-only consent");
  m.settings.patchOnly = true;
  assert.equal(m.requests.length, 0);
  assert.equal(await m.start(start), "submitted");
  assert.equal(m.requests.length, 1);
  assert.ok(m.requests[0].start.argv.includes("--patch-only"));
  assert.equal(m.terminals.get(m.requests[0].id).exitCode, 0);
  assert.equal(readFileSync(join(repo, "slug.py"), "utf8"), SOURCE);
  assert.equal(existsSync(join(repo, "tests")), false);

  const view = await m.status({});
  assert.equal(view.phase, "ready", JSON.stringify({ phase: view.phase, issue: view.issue }));
  assert.equal(view.report.projectApplied, undefined);
  assert.ok(!view.steps.some(step => step.stage === "apply"));
  assert.equal(view.exitCode, 0);
  assert.equal(view.revision, 1);
  assert.ok(view.steps.some(step => step.stage === "checks" && step.state === "ok"), "check evidence is visible");
  assert.ok(view.timing && view.timing.elapsedMs > 0, "the run is measured");
  assert.ok(view.analytics && view.analytics.roleAttempts >= 7);

  const result = await m.result(requestId);
  assert.ok(result.path.startsWith(m.storage), result.path);
  assert.equal(result.report.changedFiles, 2);
  assert.equal(result.report.passedChecks, 1);
  assert.ok(readFileSync(result.path).length > 0);

  const runDirectory = join(result.path, "..");
  writeFileSync(join(runDirectory, ".ask-ui-valid.json"), JSON.stringify({ id: "ui-valid", pi_usage: {
    calls: 2, measured: 2, tokens: 13, advisors: 0, corrections: 0, partial: false,
    models: [{ model: "model-explore", calls: 2, measured: 2, tokens: 13 }],
    repair_usage: { calls: 0, measured: 0, tokens: 0 },
  } }), { mode: 0o600 });
  writeFileSync(join(runDirectory, ".ask-ui-unmeasured.json"), JSON.stringify({ id: "ui-unmeasured" }), { mode: 0o600 });
  try {
  const report = await m.rpc("runReport", { threadId, runId: requestId });
  assert.equal(report.candidateAttempt, 1);
  assert.match(report.summary, /Патч не применён/);
  assert.deepEqual(report.analytics.files, [
    { path: "slug.py", added: 1, removed: 1 },
    { path: "tests/test_slug.py", added: TESTS.split("\n").length - 1, removed: 0 },
  ]);
  assert.equal(view.report.overview.added, 1 + TESTS.split("\n").length - 1);
  assert.equal(view.report.overview.removed, 1);
  assert.ok(report.analytics.notes.includes("HTTP-запросы не измеряются"));
  const runMetrics = Object.fromEntries(report.analytics.metrics.map(item => [item.label, item.value]));
  const mainCalls = Number(runMetrics["Основной конвейер"]);
  const askCalls = Number(runMetrics["Вопросы пользователя"]);
  const totalCalls = Number(runMetrics["Вызовы Pi"]);
  assert.equal(askCalls, 2, "the valid .ask-id sidecar contributes its measured calls");
  assert.equal(mainCalls + askCalls, totalCalls, "pipeline and user question calls sum to the Pi total");
  assert.equal(runMetrics["Токены (измерено)"], "13");
  assert.equal(report.analytics.callsPartial, true, "a reserved ask without pi_usage makes aggregate usage partial");
  assert.ok(report.analytics.notes.some(note => note.includes("вопросы пользователя учтён частично")));
  } finally {
  unlinkSync(join(runDirectory, ".ask-ui-valid.json"));
  unlinkSync(join(runDirectory, ".ask-ui-unmeasured.json"));
  }
  assert.deepEqual(Buffer.from((await m.rpc("downloadPatch", { threadId, runId: requestId })).data, "base64"), readFileSync(result.path));
  for (const method of ["runReport", "downloadPatch", "runScreenshots"]) {
    const foreign = await m.rpc(method, { threadId: "thr_3456789abc", runId: requestId });
    assert.equal(foreign.state, "not_sent", `${method} refuses another thread's run`);
  }

  assert.ok(result.screenshots.length > 0, "trusted checks return a genuine screenshot");
  const evidenceRows = readFileSync(join(result.path, "..", "journal.jsonl"), "utf8").trim().split("\n").map(JSON.parse);
  assert.equal(evidenceRows[0].apply_changes, false);
  const published = evidenceRows.find(row => row.stage === "publish" && row.event === "finished");
  assert.ok(published.screenshots.length > 0);
  const journalPath = join(result.path, "..", "journal.jsonl");
  const timingPath = join(result.path, "..", "timing.jsonl");
  const savedJournal = readFileSync(journalPath);
  const savedTiming = readFileSync(timingPath);
  try {
    const usage = { calls: 9, advisors: 1, corrections: 1, measured: 2, tokens: 14, partial: true,
      models: [{ model: "model-explore", calls: 9, measured: 2, tokens: 14 }] };
    const measuredRows = evidenceRows.map(row => row.stage === "run" && row.event === "finished"
      ? { ...row, pi_usage: usage } : row);
    writeFileSync(journalPath, measuredRows.map(row => JSON.stringify(row)).join("\n") + "\n");
    const counted = await m.status({});
    const oldUsage = (await m.analytics()).reliability.working;
    assert.equal(oldUsage.recovered, 1, "legacy corrections prove recovery even without token attribution");
    assert.deepEqual(oldUsage.repairUsage, { runs: 0, calls: null, measured: null, tokens: null });
    assert.equal(counted.report.overview.piCalls, 9);
    assert.equal(counted.report.overview.callsPartial, true);
    const countedReport = await m.rpc("runReport", { threadId, runId: requestId });
    const metrics = Object.fromEntries(countedReport.analytics.metrics.map(item => [item.label, item.value]));
    assert.equal(metrics["Вызовы Pi"], "9");
    assert.equal(metrics["Советники"], "1");
    assert.equal(metrics["Повторы формата"], "1");
    assert.equal(metrics["Токены (измерено)"], "14");
    assert.ok(countedReport.analytics.notes.some(note => note.includes("model-explore")));
    const repairedRows = measuredRows.map(row => {
      if (row.stage === "run" && row.event === "finished") return { ...row,
        pi_usage: { ...usage, repair_usage: { calls: 4, measured: 1, tokens: 9 } } };
      if (row.stage === "plan" && row.event === "started") return { ...row, plan_rework: true };
      if (["code", "tests"].includes(row.stage) && row.event === "started") return { ...row, repair: true };
      if (row.stage === "code" && row.event === "finished") return { ...row, start_retry: true };
      if (row.stage === "explore" && row.event === "finished") return { ...row, format_error: { model: "model-explore", count: 1 } };
      return row;
    });
    writeFileSync(journalPath, repairedRows.map(row => JSON.stringify(row)).join("\n") + "\n");
    const repaired = (await m.analytics()).reliability.working;
    assert.deepEqual(repaired.reworks, { plan: 1, code: 1, tests: 1 });
    assert.deepEqual(repaired.formatErrors, [{ model: "model-explore", count: 1 }]);
    assert.deepEqual(repaired.repairUsage, { runs: 1, calls: 4, measured: 1, tokens: 9 });
    assert.equal(repaired.startRetries, 1);
    assert.equal(repaired.recovered, 1);
    assert.equal(repaired.firstAttempt, 0);
    const authorRows = stage => evidenceRows.filter(row => row.stage === stage);
    const [codeStart, codeEnd] = authorRows("code");
    const [testsStart, testsEnd] = authorRows("tests");
    const questionRows = [
      { ...codeStart, attempt_id: "r1:9001" },
      { ...testsStart, attempt_id: "r1:9002" },
      { ...codeEnd, attempt_id: "r1:9001", status: "question", question_id: "code-q" },
      { ...codeStart, continuation_of: "r1:9001" }, codeEnd,
      { ...testsEnd, attempt_id: "r1:9002", status: "question", question_id: "tests-q" },
      { ...testsStart, continuation_of: "r1:9002" }, testsEnd,
    ];
    const withoutAuthors = evidenceRows.filter(row => !["code", "tests"].includes(row.stage));
    const authorIndex = evidenceRows.findIndex(row => row.stage === "code" || row.stage === "tests");
    const questionJournal = [...withoutAuthors];
    questionJournal.splice(authorIndex, 0, ...questionRows);
    const questionMarks = questionJournal.map(({ revision, stage, attempt_id, event }, index) => ({
      revision, stage, attempt_id, event, mono_ms: 100 + index * 1000,
    }));
    const workEnd = questionMarks[authorIndex + 2].mono_ms;
    for (const row of questionRows.filter(row => row.status === "question")) row.role_end_ms = workEnd;
    questionJournal[questionJournal.length - 1] = { ...questionJournal.at(-1), wait_ms: 2000, answers: 2 };
    const writeQuestions = () => {
      writeFileSync(journalPath, questionJournal.map(row => JSON.stringify(row)).join("\n") + "\n");
      writeFileSync(timingPath, questionMarks.map(row => JSON.stringify(row)).join("\n") + "\n");
    };
    writeQuestions();
    const questionView = await m.status({});
    const questions = (await m.analytics()).reliability.working;
    assert.equal(questions.firstAttempt, 1);
    assert.equal(questions.questions, 2);
    assert.deepEqual(questions.answers, { runs: 1, total: 2 });
    assert.deepEqual(questions.waitMs, { runs: 1, total: 2000 });
    assert.deepEqual(questions.reworks, { plan: 0, code: 0, tests: 0 });
    assert.equal(questionView.phase, "ready");
    assert.equal(questionView.analytics.waitMs, 2000);
    const questionReport = await m.rpc("runReport", { threadId, runId: requestId });
    assert.equal(questionReport.analytics.timingPartial, false);
    assert.equal(questionReport.analytics.segments.find(segment => segment.label === "Код и тесты").ms, 4000,
      "queued question waiting is not counted as author work or overlap with a continuation");
    assert.equal(questionReport.analytics.segments.find(segment => segment.label === "Ожидание ответа").ms, 2000);
    assert.equal(questionReport.analytics.segments.reduce((sum, segment) => sum + segment.ms, 0), questionMarks.at(-1).mono_ms);
    assert.equal(questionView.timing.uncoveredMs, 13000, "uncovered excludes startup and the union of author/stage work");
    assert.equal(questionReport.analytics.segments.find(segment => segment.label === "Остальное").ms, 11100,
      "startup stays in the remainder, not in answer waiting");
    const docsJournal = questionJournal.map(row => !questionRows.includes(row) ? row : {
      ...row, stage: "code", docs_phase: "write", docs_wave: 2, docs_waves: 3,
      docs_writer: row.stage === "code" ? 5 : 6, docs_writers: 6, docs_path: privateStopText,
    });
    writeFileSync(journalPath, docsJournal.map(row => JSON.stringify(row)).join("\n") + "\n");
    writeFileSync(timingPath, questionMarks.map((mark, i) => JSON.stringify({ ...mark, stage: docsJournal[i].stage })).join("\n") + "\n");
    const authors = await m.status({});
    assert.equal(authors.phase, "ready");
    assert.deepEqual(authors.steps.filter(step => step.stage === "code").map(step => [
      step.attempt, step.docs.writer, step.state, step.durationMs,
    ]), [[1, 5, "question", 2000], [2, 6, "question", 1000], [3, 5, "ok", 1000], [4, 6, "ok", 1000]]);
    assert.deepEqual(authors.timing.byStage.code, { durationMs: 4000, partial: false });
    assert.equal(authors.timing.longest.docs.writer, 5);
    assert.ok(!JSON.stringify(authors).includes(privateStopText));
    const docsReport = await m.rpc("runReport", { threadId, runId: requestId });
    assert.equal(docsReport.analytics.segments.find(segment => segment.label === "Документация").ms, 4000);
    assert.equal(docsReport.analytics.segments.find(segment => segment.label === "Ожидание ответа").ms, 2000);
    for (const row of docsJournal) delete row.role_end_ms;
    writeFileSync(journalPath, docsJournal.map(row => JSON.stringify(row)).join("\n") + "\n");
    assert.deepEqual((await m.status({})).timing.byStage.code, { durationMs: 2000, partial: true });
    questionJournal[questionJournal.length - 1].wait_ms = 13001;
    writeQuestions();
    const excessiveWait = await m.rpc("runReport", { threadId, runId: requestId });
    assert.equal(excessiveWait.analytics.timingPartial, true);
    assert.equal(excessiveWait.analytics.insight, null);
    assert.ok(!excessiveWait.analytics.segments.some(segment => segment.label === "Ожидание ответа"),
      "wait cannot consume startup even when it fits in elapsed minus work");
    questionJournal[questionJournal.length - 1].wait_ms = 2000;
    for (const row of questionRows) delete row.role_end_ms;
    writeQuestions();
    const oldQuestions = await m.rpc("runReport", { threadId, runId: requestId });
    assert.equal(oldQuestions.analytics.timingPartial, true, "legacy parallel questions cannot prove work intervals");
    assert.equal(oldQuestions.analytics.insight, null, "incomplete work cannot support a longest-stage conclusion");
    assert.equal(oldQuestions.analytics.segments.find(segment => segment.label === "Ожидание ответа").ms, 2000,
      "known wait time survives missing work endpoints");
    assert.ok((oldQuestions.analytics.segments.find(segment => segment.label === "Код и тесты")?.ms ?? 0) <= 4000,
      "unknown queue time must not become proven author work");
    const singleQuestionRows = [
      { ...codeStart, attempt_id: "r1:9001" }, testsStart, testsEnd,
      { ...codeEnd, attempt_id: "r1:9001", status: "question", question_id: "code-q" },
      { ...codeStart, continuation_of: "r1:9001" }, codeEnd,
    ];
    const singleQuestionJournal = [...withoutAuthors];
    singleQuestionJournal.splice(authorIndex, 0, ...singleQuestionRows);
    singleQuestionJournal[singleQuestionJournal.length - 1] = { ...singleQuestionJournal.at(-1), wait_ms: 1000, answers: 1 };
    const singleQuestionMarks = singleQuestionJournal.map(({ revision, stage, attempt_id, event }, index) => ({
      revision, stage, attempt_id, event, mono_ms: 100 + index * 1000,
    }));
    writeFileSync(journalPath, singleQuestionJournal.map(row => JSON.stringify(row)).join("\n") + "\n");
    writeFileSync(timingPath, singleQuestionMarks.map(row => JSON.stringify(row)).join("\n") + "\n");
    const singleQuestionView = await m.status({});
    assert.equal(singleQuestionView.phase, "ready", "legacy question/ok retains the confirmed result");
    assert.equal(singleQuestionView.analytics.waitMs, 1000);
    const singleQuestionReport = await m.rpc("runReport", { threadId, runId: requestId });
    assert.equal(singleQuestionReport.analytics.timingPartial, true,
      "an author finishing ok does not prove when the other author returned its queued question");
    assert.equal(singleQuestionReport.analytics.insight, null);
    assert.ok(!singleQuestionReport.analytics.notes.some(note => /шли параллельно/u.test(note)),
      "legacy question/ok cannot prove a duration of parallel work");
    assert.equal(singleQuestionReport.analytics.segments.find(segment => segment.label === "Код и тесты").ms, 2000,
      "only the known ok attempt and resumed author contribute to exact work time");
    assert.equal(singleQuestionReport.analytics.segments.find(segment => segment.label === "Ожидание ответа").ms, 1000,
      "known wait time survives excluding the unmeasured question interval");
    for (const invalidEnd of [workEnd - 100000, workEnd + 100000, workEnd + 0.5]) {
      questionRows[2].role_end_ms = invalidEnd;
      questionRows[5].role_end_ms = workEnd;
      writeQuestions();
      const invalid = await m.rpc("runReport", { threadId, runId: requestId });
      assert.ok(invalid.state === "not_sent" || invalid.analytics.timingPartial,
        "out-of-interval or fractional endpoints cannot produce a complete breakdown");
    }
    writeFileSync(timingPath, savedTiming);
    const legacy = evidenceRows.map(row => {
      const { pi_usage, apply_changes, ...rest } = row;
      return rest;
    });
    writeFileSync(journalPath, legacy.map(row => JSON.stringify(row)).join("\n") + "\n");
    m.settings.patchOnly = false;
    const oldView = await m.status({});
    const legacySummary = (await m.analytics()).reliability.working;
    assert.equal(legacySummary.successUnclassified, 1);
    assert.equal(legacySummary.firstAttempt, 0);
    assert.deepEqual(legacySummary.repairUsage, { runs: 0, calls: null, measured: null, tokens: null });
    assert.equal(oldView.phase, "ready", "old journals retain verified results without usage");
    assert.equal(oldView.report.projectApplied, undefined, "a legacy publication does not prove a project change");
    assert.equal(oldView.report.overview.piCalls, null);
    assert.equal(oldView.report.overview.callsPartial, true);
    const oldReport = await m.rpc("runReport", { threadId, runId: requestId });
    m.settings.patchOnly = true;
    assert.match(oldReport.summary, /Патч не применён/);
    assert.equal(oldReport.analytics.metrics.find(item => item.label === "Вызовы Pi").value, "Не измерено");
    for (const correction of ["pi_role_schema", "pi_assistant_response"]) {
      const corrected = legacy.map(row => row.stage === "explore" && row.event === "finished"
        ? { ...row, correction } : row);
      writeFileSync(journalPath, corrected.map(row => JSON.stringify(row)).join("\n") + "\n");
      assert.equal((await m.status({})).phase, "ready");
      const summary = (await m.analytics()).reliability.working;
      assert.equal(summary.recovered, 1, correction);
      assert.equal(summary.successUnclassified, 0);
      assert.equal(summary.firstAttempt, 0);
      assert.deepEqual(summary.formatErrors, []);
      assert.deepEqual(summary.repairUsage, { runs: 0, calls: null, measured: null, tokens: null });
    }
    const repeated = Array.from({ length: 9 }, (_, index) => [
      { stage: "explore", event: "started", revision: 1, attempt_id: `r1:${1000 + index}` },
      { stage: "explore", event: "finished", revision: 1, attempt_id: `r1:${1000 + index}`, status: "ok" },
    ]).flat();
    const rows = [...evidenceRows];
    const firstExplore = rows.findIndex(row => row.stage === "explore");
    assert.ok(firstExplore > 0);
    rows.splice(firstExplore, 0, ...repeated);
    const marks = rows.map(({ revision, stage, attempt_id, event }, index) => ({
      revision, stage, attempt_id, event, mono_ms: 100 + index * 1000,
    }));
    writeFileSync(journalPath, rows.map(row => JSON.stringify(row)).join("\n") + "\n");
    writeFileSync(timingPath, marks.map(mark => JSON.stringify(mark)).join("\n") + "\n");
    const measured = await m.status({});
    assert.equal(measured.phase, "ready", "valid measured history retains the confirmed result");
    assert.equal(measured.steps.filter(step => step.stage === "explore").length, 8,
      "attempt details retain the bounded history");
    assert.deepEqual(measured.timing.byStage.explore, { durationMs: 10000, partial: false },
      "server totals all ten attempts before retaining only eight in the visible history");
    assert.equal(measured.timing.startupMs, 100);
    assert.equal(measured.timing.elapsedMs, marks.at(-1).mono_ms,
      "total includes startup and the full confirmed run interval");
    const summedStages = Object.values(measured.timing.byStage).reduce((sum, stage) => sum + stage.durationMs, 0);
    assert.notEqual(measured.timing.elapsedMs, summedStages,
      "wall time is not the sum of stage durations, including overlapping authors");

    const incomplete = marks.filter(mark => mark.attempt_id !== "r1:1000" || mark.event !== "finished");
    writeFileSync(timingPath, incomplete.map(mark => JSON.stringify(mark)).join("\n") + "\n");
    const partial = await m.status({});
    assert.deepEqual(partial.timing.byStage.explore, { durationMs: 9000, partial: true },
      "an unmeasured attempt outside the visible history still marks the aggregate partial");
    assert.equal(partial.timing.elapsedMs, marks.at(-1).mono_ms);
  } finally {
    writeFileSync(journalPath, savedJournal);
    writeFileSync(timingPath, savedTiming);
  }

  const screenshot = join(result.path, "..", published.screenshots[0].path);
  const imageBytes = readFileSync(screenshot);
  writeFileSync(screenshot, Buffer.alloc(imageBytes.length));
  const changedEvidence = await m.result(requestId);
  assert.equal(changedEvidence.screenshots.length, result.screenshots.length - 1);
  assert.equal(changedEvidence.unavailableScreenshots, 1, "tampered evidence is not returned as an image");
  writeFileSync(screenshot, imageBytes);

  const original = readFileSync(result.path);
  const candidatePath = join(result.path, "..", "revision-1", "candidate-1", "candidate.patch");
  assert.deepEqual(readFileSync(candidatePath), original, "publication starts with the exact checked candidate bytes");
  const replacement = Buffer.from(original.toString("utf8").replace("lower()", "upper()"));
  assert.notDeepEqual(replacement, original, "the replacement is a different stable ordinary patch");
  assert.equal(replacement.length, original.length, "a size-only check cannot detect this replacement");
  try {
    writeFileSync(result.path, replacement);
    assert.deepEqual(readFileSync(result.path), replacement);
    assert.deepEqual(readFileSync(candidatePath), original, "the checked candidate remains unchanged");
    const replaced = await m.status({});
    assert.equal(replaced.phase, "unknown", "different ordinary result bytes cannot remain ready");
    assert.equal(replaced.report, null, "unverified patch counters cannot be shown as success");
    assert.deepEqual(await m.result(requestId), { state: "not_sent", reason: "result_unavailable" });
    for (const method of ["downloadPatch", "runReport"]) {
      assert.deepEqual(await m.rpc(method, { threadId, runId: requestId }),
        { state: "not_sent", reason: "result_unavailable" }, `${method} rechecks bytes after successful access`);
    }
  } finally {
    writeFileSync(result.path, original);
  }
  assert.equal((await m.status({})).phase, "ready", "restoring the exact candidate restores confirmation");

  const priorTerminal = m.terminals.get(m.requests[0].id);
  const priorExitCode = priorTerminal.exitCode;
  try {
    const failedRows = evidenceRows.filter(row => row.stage !== "publish");
    failedRows[failedRows.length - 1] = { ...failedRows.at(-1), status: "unknown",
      reason_code: "pi_event_protocol", protocol_kind: "json", protocol_line: 2,
      protocol_source: "red_advisor" };
    writeFileSync(journalPath, failedRows.map(row => JSON.stringify(row)).join("\n") + "\n");
    priorTerminal.exitCode = 3;
    m.sqlite.prepare("UPDATE flow_runs SET exitCode = 3 WHERE id = ?").run(requestId);
    const failed = await m.status({});
    assert.equal(failed.phase, "unknown");
    assert.ok(failed.protocol, "run-level advisor protocol failure is projected to the banner");
    assert.equal(failed.protocol.kind, "json");
    assert.equal(failed.protocol.line, 2);
    assert.ok(Object.values(failed.protocol).includes("red_advisor"), "the protocol source identifies executor selection");
    assert.ok(!failed.steps.some(step => step.stage === "red_advisor"), "selection is not a new stage");
    assert.equal(failed.report, null);
    advisorFailureView = failed;
    const processTerminal = failedRows.at(-1);
    processTerminal.reason_code = "pi_process";
    delete processTerminal.protocol_kind;
    delete processTerminal.protocol_line;
    writeFileSync(journalPath, failedRows.map(row => JSON.stringify(row)).join("\n") + "\n");
    const processFailure = await m.status({});
    assert.equal(processFailure.phase, "unknown");
    assert.equal(processFailure.analytics.technicalFailure, true, "advisor process failure is a technical failure");
    assert.equal(processFailure.analytics.stopReason, "pi_process");
    assert.equal(processFailure.report, null);
    assert.deepEqual(await m.result(requestId), { state: "not_sent", reason: "result_unavailable" });
    const rates = await m.analytics();
    assert.equal(rates.assessed, 1);
    assert.equal(rates.reliability.working.unknown, 1);
    assert.equal(rates.reliability.working.stopped, 0);
    priorTerminal.exitCode = 2;
    m.sqlite.prepare("UPDATE flow_runs SET exitCode = 2 WHERE id = ?").run(requestId);
    for (const code of [
      "amendment_scope", "amendment_unknown", "amendment_format", "source_changed", "repair_private_context", "repair_reviewer_missing",
      "docs_plan", "docs_incomplete", "docs_draft", "repair_unchanged",
    ]) {
      const stopped = [...failedRows.slice(0, -1), { ...processTerminal, status: "stopped", reason_code: code, summary: privateStopText }];
      writeFileSync(journalPath, stopped.map(row => JSON.stringify(row)).join("\n") + "\n");
      const state = await m.status({});
      assert.equal(state.phase, "stopped");
      assert.equal(state.analytics.stopReason, code);
      assert.ok(!JSON.stringify(state).includes(privateStopText), "В статус попал текст из журнала");
      stoppedViews[code] = state;
      assert.deepEqual((await m.analytics()).reliability.working.stopReasons, [{ code, count: 1 }]);
    }
    priorTerminal.exitCode = 3;
    m.sqlite.prepare("UPDATE flow_runs SET exitCode = 3 WHERE id = ?").run(requestId);
    writeFileSync(journalPath, failedRows.map(row => JSON.stringify(row)).join("\n") + "\n");
    assert.equal(rates.withoutTechnicalFailure, 0, "unknown advisor failures cannot improve the success rate");
    const launches = m.requests.length;
    assert.deepEqual(await m.start({ ...start, requestId: randomUUID() }),
      { state: "not_sent", reason: "run_busy" }, "a technical unknown cannot be replaced by another run");
    assert.equal(m.requests.length, launches);
    assert.equal((await m.status({})).runId, requestId);
    advisorProcessFailureView = processFailure;

  } finally {
    writeFileSync(journalPath, savedJournal);
    priorTerminal.exitCode = priorExitCode;
    m.sqlite.prepare("UPDATE flow_runs SET exitCode = ? WHERE id = ?").run(priorExitCode, requestId);
  }
  const savedPatch = join(m.storage, "saved-result.patch");
  writeFileSync(savedPatch, original, { mode: 0o600 });
  unlinkSync(result.path);
  assert.equal((await m.status({})).phase, "unknown", "a missing patch cannot remain ready");
  assert.deepEqual(await m.result(requestId), { state: "not_sent", reason: "result_unavailable" });
  symlinkSync(savedPatch, result.path);
  assert.equal((await m.status({})).phase, "unknown", "a symlink cannot replace a published artifact");
  assert.deepEqual(await m.result(requestId), { state: "not_sent", reason: "result_unavailable" });
  unlinkSync(result.path);
  writeFileSync(result.path, original, { mode: 0o600 });
  assert.equal((await m.status({})).phase, "ready", "the original patch is confirmed again");

  const rates = await m.analytics();
  const clean = expectedCohort({ runs: 1, observedRuns: 1, firstAttempt: 1,
    answers: { runs: 1, total: 0 }, waitMs: { runs: 1, total: 0 },
    repairUsage: { runs: 1, calls: 0, measured: 0, tokens: 0 } });
  assert.deepEqual(rates, { sampled: 1, assessed: 1, withoutRework: 1, withoutTechnicalFailure: 1,
    reliability: { working: clean, diagnostic: expectedCohort(), unclassified: expectedCohort() } });

  // A changed form invalidates the old consent, and only the fresh one launches.
  const edited = await m.prepare({
    task: "Update slug.py so slugify trims and collapses separators, and add tests/test_slug.py.",
    paths: paths(["slug.py"], ["slug.py"], ["tests/test_slug.py"]),
  });
  assert.equal(edited.ready, true);
  assert.notEqual(edited.preparationId, prepared.preparationId);
  assert.deepEqual(await m.start({ ...start, requestId: randomUUID() }),
    { state: "not_sent", reason: "preparation" });
  assert.deepEqual(await m.start({ ...start, preparationId: edited.preparationId }),
    { state: "not_sent", reason: "request_conflict" });
  assert.equal(await m.start(start), "submitted");
  assert.equal(m.requests.length, 1, "a refused consent never reaches a terminal");
  const currentRun = randomUUID();
  assert.equal(await m.start({ ...start, requestId: currentRun, preparationId: edited.preparationId }), "submitted");
  readyRun = { host: m, runId: currentRun, prepared: edited };
  m.sqlite.prepare("UPDATE flow_runs SET diagnostic = NULL WHERE id = ?").run(requestId);
  const history = await m.analytics();
  assert.equal(history.assessed, 2);
  assert.deepEqual(history.reliability, { working: clean, diagnostic: expectedCohort(), unclassified: clean });

  // Privacy gates stay closed by default.
  assert.deepEqual(await m.question(requestId, "q1"), { state: "not_sent", reason: "privacy" });
  assert.deepEqual(await m.rpc("answer", { threadId, runId: requestId, questionId: "q1", response: { choiceId: "a" } }),
    { state: "not_sent", reason: "privacy" });
  assert.deepEqual(await m.amend({ runId: currentRun, id: randomUUID(), text: "note", sentinel: false }),
    { state: "not_sent", reason: "privacy" });
  console.log("PASS BB/RPC: one confirmed preparation launches the real run, its patch is re-verified, stale preparations and request conflicts are refused and privacy stays closed");
}

{
  const m = host();
  const folder = isolatedCheckout(m);
  m.hook(launchRealRun);
  const request = { threadId, projectId, requestId: randomUUID(), text: "Исправь slugify", attachments: [{ path: "note", name: "note.txt" }] };
  assert.equal((await m.rpc("inspect", { threadId })).patchOnly, undefined);
  assert.deepEqual(await m.rpc("submit", { ...request, patchOnly: true }), { state: "not_sent", reason: "binding" });
  assert.equal(m.requests.length, 0);
  assert.equal(m.attachmentReads.length, 0, "a stale patch-only popup cannot dispatch or read attachments");
  assert.equal(await m.rpc("submit", request), "submitted");
  assert.equal(m.requests.length, 1);
  assert.ok(!m.requests[0].start.argv.includes("--patch-only"));
  assert.deepEqual(m.attachmentReads, [{ owner: projectId, path: "note" }]);
  assert.equal(await m.rpc("submit", request), "submitted");
  assert.equal(m.requests.length, 1, "duplicate submission does not launch again");
  const applied = await m.status({});
  assert.equal(applied.phase, "ready");
  assert.equal(applied.report.projectApplied, true);
  assertApplied(folder);
  assert.ok(readFileSync((await m.result(request.requestId)).path).length > 0);
  const roles = readFileSync(cliEnv.FAKE_PI_CALLS, "utf8").trim().split("\n").map(line => JSON.parse(line).role);
  assert.equal(roles.at(-7), "explore", "automatic exploration runs before the plan");
  assert.equal(roles.at(-6), "plan");
  m.settings.patchOnly = true;
  assert.deepEqual(await m.rpc("submit", { ...request, patchOnly: true }), { state: "not_sent", reason: "request_conflict" },
    "a request ID cannot be reused with a different write mode");
  const diagnostic = { ...request, requestId: randomUUID(), diagnostic: true, patchOnly: true };
  assert.equal(await m.rpc("submit", diagnostic), "submitted");
  const patchOnly = await m.status({});
  assert.equal(patchOnly.phase, "ready");
  assert.ok(m.requests[1].start.argv.includes("--patch-only"));
  assert.equal(patchOnly.report.projectApplied, undefined);
  const mixed = await m.analytics();
  assert.equal(mixed.sampled, 2);
  assert.equal(mixed.assessed, 2);
  assert.equal(mixed.reliability.working.firstAttempt, 1);
  assert.equal(mixed.reliability.diagnostic.firstAttempt, 1);
  assert.equal(mixed.reliability.unclassified.runs, 0);
  assert.doesNotMatch(JSON.stringify(mixed), /PRIVATE_ATTACHMENT_MARKER|slugify/);
  const missingRun = m.sqlite.prepare(`INSERT INTO flow_runs
    (id, threadId, environmentId, hostId, cwd, repo, terminalId, cli, fingerprint, exitCode, progress)
    VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', 3, 2)`);
  for (let i = 0; i < 19; i++) {
    missingRun.run(randomUUID(), threadId, environmentId, hostId, folder, folder, `term_23456789ab${i}`, FLOW);
  }
  const recent = await m.analytics();
  assert.equal(recent.sampled, 20);
  assert.equal(recent.reliability.working.runs, 0, "the oldest run falls outside the window");
  assert.equal(recent.reliability.diagnostic.firstAttempt, 1);
  assert.deepEqual(recent.reliability.unclassified, expectedCohort({ runs: 19, unknown: 19 }));
  for (const [path, reason] of [["missing", "attachment_missing"], ["bad", null]]) {
    const n = host();
    n.hook(launchRealRun);
    const reply = await n.rpc("submit", { ...request, requestId: randomUUID(), attachments: [{ path: "note", name: "good.txt" }, { path, name: "bad.png" }] });
    if (reason) assert.deepEqual(reply, { state: "not_sent", reason, fileIndex: 1 });
    else {
      assert.equal(reply, "submitted", "submission does not promise a successful preflight");
      assert.equal(n.requests.length, 1);
      assert.equal(n.terminals.get(n.requests[0].id).exitCode, 3);
      const state = await n.status({});
      assert.equal(state.blocked.issue, "bundle");
      assert.equal(state.blocked.attachment, 2);
    }
    if (reason) assert.equal(n.requests.length, 0, "missing bytes cannot be submitted");
  }
  const n = host();
  const foreign = await n.rpc("submit", { ...request, requestId: randomUUID(), attachments: [{ path: "note", name: "note.txt", sourceProjectId: "prj_foreign" }] });
  assert.equal(foreign.reason, "attachment_scope");
  assert.equal(n.attachmentReads.length, 0);
  assert.equal(n.requests.length, 0);
  console.log("PASS BB/auto: one project-bound package launches once; missing, corrupt and foreign attachments block the whole package");
}

function cliJSON(reply) {
  assert.equal(reply.exitCode, 0, reply.stderr ?? reply.stdout);
  return JSON.parse(reply.stdout);
}

function assertCliRefused(reply) {
  if (reply.exitCode !== 0) return;
  const body = JSON.parse(reply.stdout);
  assert.equal(body.result?.state ?? body.state, "not_sent", JSON.stringify(body));
}

{
  const folder = realpathSync(mkdtempSync(join(storageRoot, "auto-folder-")));
  const m = host({ providerId: "codex" });
  m.setEnvironmentPath(folder);
  m.setRoots([]);
  const inspection = await m.rpc("inspect", { threadId });
  assert.equal(inspection.workingTree, true);
  assert.equal(inspection.repo, folder);
  assert.deepEqual(await m.prepare({ task: "Проверь папку" }), { state: "not_sent", reason: "preparation" });
  const request = { threadId, projectId, requestId: randomUUID(), text: "Исправь slugify", attachments: [] };
  assert.deepEqual(await m.rpc("submit", request), { state: "not_sent", reason: "binding" });
  assert.equal(await m.rpc("submit", { ...request, workingTree: true }), "submitted");
  assert.ok(m.requests[0].start.argv.includes("--worktree"));
}

{
  const folder = realpathSync(mkdtempSync(join(storageRoot, "plain-")));
  writeFileSync(join(folder, "slug.py"), SOURCE);
  const m = host({ providerId: "codex", workingTree: true, profile: "" });
  m.setEnvironmentPath(folder);
  m.repoScan(true);
  const inspection = await m.rpc("inspect", { threadId });
  assert.deepEqual(inspection, { environmentId, repo: folder, workingTree: true, sentinelOnly: true, view: null });
  const draft = { threadId, projectId, requestId: randomUUID(), text: "Исправь slugify в slug.py", attachments: [] };
  const request = { ...draft, workingTree: inspection.workingTree };
  const blocked = { state: "not_sent", reason: "binding" };
  assert.deepEqual(await m.rpc("submit", draft), blocked, "a HEAD-only client cannot submit the working tree");
  m.settings.workingTree = false;
  m.repoScan(false);
  m.setRoots([folder]);
  assert.deepEqual(await m.rpc("submit", request), blocked, "an old popup cannot silently switch to HEAD");
  m.settings.workingTree = true;
  assert.deepEqual(await m.prepare({ task: draft.text }), { state: "not_sent", reason: "preparation" });
  assert.deepEqual(await m.start({ requestId: randomUUID(), preparationId: randomUUID() }), { state: "not_sent", reason: "preparation" });
  assertCliRefused(await m.cli(["active"]));
  assertCliRefused(await m.cli(["start", "--message-seq", "11"]));
  assert.equal(m.eventReads.length, 0, "non-Pi commands cannot inspect message events");
  assert.equal(m.requests.length, 0);

  m.settingsRead(() => { m.settings.workingTree = false; });
  assert.deepEqual(await m.rpc("submit", { ...request, requestId: randomUUID() }), blocked, "recheck the mode before dispatch");
  m.settingsRead(() => {});
  m.settings.workingTree = true;
  m.settings.patchOnly = true;
  const patchMode = await m.rpc("inspect", { threadId });
  assert.equal(patchMode.patchOnly, true);
  assert.equal(patchMode.workingTree, true);
  assert.deepEqual(await m.rpc("submit", request), blocked, "the old popup cannot disable patch-only mode");
  const patchRequest = { ...request, patchOnly: true, requestId: randomUUID() };
  m.settingsRead(() => { m.settings.patchOnly = false; });
  assert.deepEqual(await m.rpc("submit", patchRequest), blocked, "the write mode is rechecked before dispatch");
  m.settingsRead(() => {});
  m.settings.patchOnly = true;
  assert.equal(m.requests.length, 0);
  m.hook(launchRealRun);
  assert.equal(await m.rpc("submit", { ...patchRequest, requestId: randomUUID() }), "submitted");
  const argv = m.requests[0].start.argv;
  for (const arg of ["--quiet", "--auto", "--worktree", "--patch-only", `--repo=${folder}`]) assert.ok(argv.includes(arg));
  const config = argv.find(arg => arg.startsWith("--config=")).slice(9);
  const resolved = spawnSync(FLOW, ["config", "--resolve", folder], { env: cliEnv, encoding: "utf8", timeout: 3000 });
  assert.equal(resolved.status, 0);
  const { path, defaults } = JSON.parse(resolved.stdout);
  assert.equal(path, null);
  assert.ok(config.startsWith(m.storage + "/"));
  assert.equal(lstatSync(config).mode & 0o777, 0o600);
  assert.deepEqual(JSON.parse(readFileSync(config, "utf8")), defaults);
  const status = await m.status({});
  assert.equal(status.phase, "ready", JSON.stringify(status));
  assert.equal(status.steps.find(step => step.stage === "plan").tier, "M");
  const report = await m.rpc("runReport", { threadId, runId: status.runId });
  assert.deepEqual(report.analytics.acceptance.slice(2).map(row => row.label), ["Ревью плана", "Ревью патча"]);
  assert.equal(status.report.structureOnly, true);
  assert.equal(status.report.projectApplied, undefined);
  assert.ok(!JSON.stringify(status).includes(config));
  assert.equal(readFileSync(join(folder, "slug.py"), "utf8"), SOURCE);
  assert.equal(existsSync(join(folder, "tests")), false);
  assert.ok(readFileSync((await m.result(status.runId)).path).length > 0);
  m.settings.patchOnly = false;
  assert.equal(await m.rpc("submit", request), "submitted", "stale mode refusals did not reserve the request");
  const applied = await m.status({});
  assert.equal(applied.phase, "ready", JSON.stringify(applied));
  assert.equal(applied.report.structureOnly, true);
  assert.equal(applied.report.projectApplied, true);
  assert.ok(m.requests[1].start.argv.includes("--worktree"));
  assert.ok(!m.requests[1].start.argv.includes("--patch-only"));
  assertApplied(folder);
  assert.ok(readFileSync((await m.result(request.requestId)).path).length > 0);
  assert.equal(existsSync(join(folder, ".git")), false);
  m.settings.profile = join(folder, "profile.json");
  writeFileSync(m.settings.profile, JSON.stringify(defaults), { mode: 0o600 });
  assert.deepEqual(await m.rpc("submit", { ...request, requestId: randomUUID() }), { state: "not_sent", reason: "profile" });
  assert.equal(m.requests.length, 2, "an in-project profile cannot be used or replaced by defaults");
  console.log("PASS BB/worktree: a plain folder uses CLI defaults, checks structure and applies only in the default mode");
}

{
  const saved = readFileSync(scenarioPath);
  try {
    const scenario = JSON.parse(saved);
    const config = JSON.parse(spawnSync(FLOW, ["config"], { env: cliEnv, encoding: "utf8" }).stdout);
    config.roles.extra_review = { provider: "fixture", model: "model-extra-review", thinking: "high" };
    const custom = join(storageRoot, "tiered.json");
    writeFileSync(custom, JSON.stringify(config), { mode: 0o600 });
    const m = host({ profile: custom, patchOnly: true });
    isolatedCheckout(m);
    m.hook(launchRealRun);
    for (const tier of ["S", "L"]) {
      scenario.explore.tier = tier;
      if (tier === "L") {
        scenario._after_repair = { code: scenario.code, tests: scenario.tests, review: scenario.review, extra_review: scenario.review };
        scenario.code = { status: "ok", files: [{ path: "slug.py", text: CODE + "# debug\n" }] };
        scenario.tests = { status: "ok", files: [{ path: "tests/test_slug.py", text: TESTS + "# debug\n" }] };
        scenario.review = { status: "reject", reason: "remove debug code", repair_paths: ["slug.py"] };
        scenario.extra_review = { status: "reject", reason: "clean tests", repair_paths: ["tests/test_slug.py"] };
      }
      writeFileSync(scenarioPath, JSON.stringify(scenario));
      const runId = randomUUID();
      const request = { threadId, projectId, requestId: runId, text: "Исправь slugify", attachments: [], patchOnly: true };
      assert.equal(await m.rpc("submit", request), "submitted");
      const status = await m.status({});
      assert.equal(status.phase, "ready", JSON.stringify(status));
      const { analytics, candidateAttempt } = await m.rpc("runReport", { threadId, runId });
      const labels = tier === "S" ? ["Ревью патча"] : ["Ревью плана", "Ревью патча", "Дополнительное ревью патча"];
      assert.deepEqual(analytics.acceptance.slice(2).map(row => row.label), labels);
      assert.equal(candidateAttempt, tier === "S" ? 1 : 2);
      if (tier === "L") {
        assert.equal(analytics.metrics.find(item => item.label === "Переделки").value, "1");
        assert.ok(analytics.notes.some(note => note.includes("патч вернули после ревью (1)")));
        const journal = join(m.storage, "runs", runId, "out", "journal.jsonl");
        const rows = readFileSync(journal, "utf8").trim().split("\n").map(JSON.parse);
        const missing = rows.filter(row => row.stage !== "extra_review" || row.candidate_attempt !== candidateAttempt);
        writeFileSync(journal, missing.map(row => JSON.stringify(row)).join("\n") + "\n");
        assert.equal((await m.status({})).phase, "unknown");
        assert.deepEqual(await m.rpc("downloadPatch", { threadId, runId }), { state: "not_sent", reason: "result_unavailable" });
      }
    }
  } finally { writeFileSync(scenarioPath, saved); }
  console.log("PASS BB/reviews: S and L show only required approvals and count a shared repair once");
}

{
  function fakeCli(name, flag) {
    const path = join(bin, name);
    writeFileSync(path, `#!/bin/sh
test "$2" = --help || exit 1
case "$1" in
  run) echo 'usage: sdlc run [--quiet] [--auto [--committed | --worktree] [${flag}]] [--bundle PATH] [--patch-only]' ;;
  amend) echo 'usage: sdlc amend --file FILE' ;;
  *) exit 1 ;;
esac
`, { mode: 0o700 });
    return path;
  }
  const draft = { threadId, projectId, requestId: randomUUID(), text: "Опиши slug.py в README.md", attachments: [{ path: "note", name: "note.txt" }] };
  const old = host({ binary: fakeCli("old", "--docs-preview") });
  for (const docs of [false, null, 1, "true"]) {
    await assert.rejects(old.rpc("submit", { ...draft, docs }), /submit input/);
  }
  await assert.rejects(old.prepare({ task: draft.text, docs: true }), /prepare input/);
  await assert.rejects(old.start({ requestId: randomUUID(), preparationId: randomUUID(), docs: true }), /start input/);
  assert.deepEqual(await old.rpc("submit", { ...draft, docs: true }), { state: "not_sent", reason: "cli_incompatible" });
  assert.equal(old.requests.length, 0);
  assert.equal(old.attachmentReads.length, 0);
  const ordinary = { ...draft, requestId: randomUUID() };
  assert.equal(await old.rpc("submit", ordinary), "submitted");
  assert.ok(!old.requests[0].start.argv.includes("--docs"));
  const conflict = { state: "not_sent", reason: "request_conflict" };
  assert.deepEqual(await old.rpc("submit", { ...ordinary, docs: true }), conflict);

  const binary = fakeCli("current", "--docs");
  for (const workingTree of [false, true]) {
    for (const mode of [{}, { patchOnce: true }, { patchOnly: true }]) {
      const m = host({ binary, workingTree, patchOnly: !!mode.patchOnly });
      const request = { ...draft, ...(workingTree ? { workingTree } : {}), ...mode };
      const docs = { ...request, docs: true };
      assert.equal(await m.rpc("submit", docs), "submitted");
      assert.equal(await m.rpc("submit", docs), "submitted");
      assert.deepEqual(await m.rpc("submit", request), conflict);
      assert.equal(m.requests.length, 1);
      const argv = m.requests[0].start.argv;
      const patch = !!(mode.patchOnly || mode.patchOnce);
      assert.deepEqual(argv.filter(arg => arg === "--auto" || arg === "--docs" || arg.startsWith("--prepared")), ["--auto", "--docs"]);
      assert.equal(argv.includes("--worktree"), workingTree);
      assert.equal(argv.includes("--committed"), !workingTree);
      assert.equal(argv.includes("--patch-only"), patch);
      assert.ok(argv.some(arg => arg.startsWith("--bundle=")));
      const out = join(m.storage, "runs", request.requestId, "out");
      mkdirSync(out, { mode: 0o700 });
      const row = { stage: "run", event: "started", revision: 1, attempt_id: "run", apply_changes: !patch };
      writeFileSync(join(out, "journal.jsonl"), JSON.stringify(row) + "\n", { mode: 0o600 });
      assert.equal((await m.status({})).phase, "starting");
    }
  }
  {
    const m = host({ questionsVerified: true });
    assert.equal(await m.rpc("submit", { ...draft, docs: true, attachments: [] }), "submitted");
    const out = join(m.storage, "runs", draft.requestId, "out");
    mkdirSync(out, { mode: 0o700 });
    const rows = [{ stage: "run", event: "started", revision: 1, attempt_id: "run",
      apply_changes: true, run_base_unix_ms: Date.now() - 30000 }];
    const page = (id, writer, status, extra) => ({
      stage: "code", revision: 1, attempt_id: `r1:${id}`, event: status ? "finished" : "started", status,
      docs_waves: 2, docs_phase: "write", docs_wave: 1, docs_writer: writer, docs_writers: 7, ...extra,
    });
    const status = async (...next) => {
      rows.push(...next);
      const marks = rows.map(({ revision, stage, attempt_id, event }, index) => ({ revision, stage, attempt_id, event, mono_ms: index * 1000 }));
      for (const [file, entries] of [["journal", rows], ["timing", marks]]) {
        writeFileSync(join(out, `${file}.jsonl`), entries.map(row => JSON.stringify(row)).join("\n") + "\n", { mode: 0o600 });
      }
      return m.status({});
    };
    docsViews.live = await status(page(1, 1), page(2, 2), page(3, 3), page(1, 1, "ok"));
    assert.equal(docsViews.live.active, 2);
    assert.deepEqual(docsViews.live.steps.map(step => step.liveStartMs), [null, 2000, 3000]);
    assert.equal(docsViews.live.timing.byStage.code.durationMs, 1000);
    for (const change of [{ writer: 0 }, { writers: 1 }, { waves: 4 }, { wave: 0 }, { pending: true }, { path: privateStopText }]) {
      const state = structuredClone(docsViews.live);
      Object.assign(state.steps[1].docs, change);
      assert.ok((await m.validateStatus(state)).issues);
    }
    const unsafe = structuredClone(docsViews.live);
    unsafe.timing.longest.docs.text = privateStopText;
    assert.ok((await m.validateStatus(unsafe)).issues);
    writeFileSync(join(out, "question.json"), JSON.stringify({ id: "page3", attempt_id: "r1:3", revision: 1,
      deadline_ms: Date.now() + 60000, question: privateStopText }), { mode: 0o600 });
    docsViews.question = await status(page(3, 3, "question", { question_id: "page3", role_end_ms: 4000 }),
      page(2, 2, "question", { question_id: "page2", role_end_ms: 5000 }),
      page(4, 2, undefined, { continuation_of: "r1:2" }), page(4, 2, "ok"));
    assert.equal(docsViews.question.questionId, "page3");
    assert.ok(!JSON.stringify(docsViews.question).includes(privateStopText));
    const navigation = { stage: "code", revision: 1, attempt_id: "r1:11", event: "started",
      docs_phase: "navigation", docs_waves: 2, docs_writer: 1, docs_writers: 1 };
    docsViews.navigation = await status(page(5, 3, undefined, { continuation_of: "r1:3" }), page(5, 3, "ok"),
      ...[4, 5, 6, 7].flatMap(n => [page(n + 2, n), page(n + 2, n, "ok")]),
      ...[undefined, "ok"].map(state => page(10, 1, state, { docs_wave: 2, docs_writers: 1 })), navigation);
    assert.equal(docsViews.navigation.questionId, null);
    assert.equal(docsViews.navigation.steps.length, 11);
    assert.equal(docsViews.navigation.steps.at(-1).docs.phase, "navigation");
    const invalid = await status({ ...navigation, event: "finished", status: "ok" },
      page(12, privateStopText), page(13, 8), page(14, 1, undefined, { docs_wave: 3 }), { ...navigation, attempt_id: "r1:15", docs_wave: 1 });
    assert.ok(invalid.steps.slice(-4).every(step => !step.docs));
    assert.ok(!JSON.stringify(invalid).includes(privateStopText));
  }
  const savedScenario = readFileSync(scenarioPath);
  try {
    const guide = {
      "docs/words.md": "# Слова\n\n[slugify](../slug.py) соединяет слова дефисом.\n",
      "docs/case.md": "# Регистр\n\n[slugify](../slug.py) переводит буквы в нижний регистр.\n",
      "docs/example.md": "# Пример\n\nslugify(\"Hello World\") возвращает hello-world. См. [слова](words.md) и [регистр](case.md).\n",
      "README.md": "# slugify\n\n[Слова](docs/words.md) · [Регистр](docs/case.md) · [Пример](docs/example.md)\n",
    };
    for (const pages of [{ "README.md": "# slugify\n\nФункция из [slug.py](slug.py) объединяет слова через дефис.\n" }, guide]) {
      const scenario = JSON.parse(savedScenario);
      scenario.explore.code = Object.keys(pages);
      scenario.explore.tests = [];
      if (pages === guide) scenario.plan.waves = [["docs/words.md", "docs/case.md"], ["docs/example.md"]];
      scenario.code.files = Object.entries(pages).map(([path, text]) => ({ path, text }));
      delete scenario.tests;
      writeFileSync(scenarioPath, JSON.stringify(scenario));
      const m = host({ profile: "" });
      const folder = isolatedCheckout(m);
      m.hook(launchRealRun);
      const text = pages === guide ? "Опиши slugify на трех страницах и добавь ссылки в README.md" : draft.text;
      assert.equal(await m.rpc("submit", { ...draft, text, docs: true, attachments: [] }), "submitted");
      const state = await m.status({});
      assert.equal(state.phase, "ready", JSON.stringify(state));
      assert.equal(state.report.projectApplied, true);
      assert.equal(state.report.structureOnly, true);
      const stages = state.steps.map(step => step.stage);
      for (const stage of ["plan_review", "code", "checks", "replay", "review"]) assert.ok(stages.includes(stage), stage);
      for (const stage of ["tests", "mini_review", "extra_review"]) assert.ok(!stages.includes(stage), stage);
      if (pages === guide) {
        const write = (wave, writer, writers) => ({ phase: "write", wave, waves: 2, writer, writers });
        assert.deepEqual(state.steps.filter(step => step.stage === "code").map(step => step.docs), [
          write(1, 1, 2), write(1, 2, 2), write(2, 1, 1), { phase: "navigation", waves: 2, writer: 1, writers: 1 },
        ]);
      }
      for (const [path, content] of Object.entries(pages)) assert.equal(readFileSync(join(folder, path), "utf8"), content);
      assert.equal(readFileSync(join(folder, "slug.py"), "utf8"), SOURCE);
    }
  } finally { writeFileSync(scenarioPath, savedScenario); }
  console.log("PASS BB/docs · Одна страница и две волны с навигацией прошли проверки, ревью плана и патча. Исходник не изменился");
}

const patchOnceCases = [["start", false], ["submit", false], ["submit", true]];
for (const [method, workingTree] of patchOnceCases) {
  const m = host({ workingTree });
  const folder = isolatedCheckout(m);
  m.hook(launchRealRun);
  const text = "Update slug.py and add tests/test_slug.py.";
  const request = { threadId, requestId: randomUUID() };
  if (method === "start") {
    const prepared = await m.prepare({ task: text, paths: paths(["slug.py"], ["slug.py"], ["tests/test_slug.py"]) });
    assert.equal(prepared.ready, true, JSON.stringify(prepared));
    request.preparationId = prepared.preparationId;
  } else Object.assign(request, { projectId, text, attachments: [], ...(workingTree ? { workingTree } : {}) });
  const once = { ...request, patchOnce: true };
  m.settings.patchOnly = true;
  assert.deepEqual(await m.rpc(method, once), { state: "not_sent", reason: "binding" },
    "patchOnce cannot replace confirmation of the global setting");
  m.settings.patchOnly = false;
  assert.equal(m.requests.length, 0);
  assert.equal(await m.rpc(method, once), "submitted");
  assert.equal(await m.rpc(method, once), "submitted", "an identical retry returns the original receipt");
  assert.deepEqual(await m.rpc(method, request), { state: "not_sent", reason: "request_conflict" },
    "a duplicate request cannot turn a patch-only run into a write");
  await assertPatchOnce(m, folder, request.requestId);
  assert.equal(m.requests[0].start.argv.includes("--worktree"), workingTree);
  assert.ok(!m.requests[0].start.argv.includes("--docs"));
}

{
  const m = host({ patchOnly: true });
  const folder = isolatedCheckout(m);
  const start = ["start", "--message-seq", "11"];
  const flag = "--patch-only";
  const runId = randomUUID();
  for (const argv of [
    ["start", flag], ["start", flag, "--message-seq", "11"], [...start, flag, flag],
    [...start, flag, "true"], [...start, flag + "=true"], ["active", flag], ["report", "--run-id", runId, flag],
    ...["ask", "amend", "answer"].map(command => [command, "--message-seq", "11", "--run-id", runId,
      ...(command === "answer" ? ["--question-id", "q1"] : []), flag]),
  ]) assert.equal((await m.cli(argv)).exitCode, 1, argv.join(" "));
  assert.equal(m.threadReads.length, 0, "malformed flags are refused before reading chat input");
  assert.equal(m.requests.length, 0);
  assert.equal(cliJSON(await m.cli(["active"])).patchOnly, true);
  m.settings.patchOnly = false; // The explicit flag must still protect the message after a settings change.
  m.hook(launchRealRun);
  const once = cliJSON(await m.cli([...start, flag]));
  assert.equal(once.result, "submitted");
  await assertPatchOnce(m, folder, once.runId);
  m.input(messageInput(21));
  assert.equal(cliJSON(await m.cli(["active"])).patchOnly, false);
  const next = cliJSON(await m.cli(["start", "--message-seq", "21"]));
  assert.equal(next.result, "submitted");
  assert.equal(m.requests.length, 2);
  assert.ok(!m.requests[1].start.argv.includes(flag));
  assert.equal((await m.status({})).report.projectApplied, true);
  assertApplied(folder);
  console.log("PASS BB/patchOnce — prepared, automatic and chat runs keep the patch without changing the next launch");
}

{
  const m = host({ patchOnly: true });
  const bound = messageInput(21, "FLOW_BOUND_TASK: Исправь slugify", [
    { type: "localFile", path: "note", name: "note.txt" },
    { type: "localImage", path: "pixel", name: "pixel.png" },
  ]);
  bound.events.push(messageInput(25, "DO_NOT_SEND_LATEST").events[0]);
  m.input(bound);
  const active = cliJSON(await m.cli(["active"]));
  assert.equal(active.messageSeq, 21);
  assert.equal(m.eventReads.length, 1, "active reads the bounded event page once without retries");
  assert.equal(m.eventReads[0].limit, "100", "the first request uses the actual BB event page limit");
  assert.equal(active.runId, null);
  assert.equal(m.requests.length, 0, "looking at active state never sends input");
  assert.equal(m.attachmentReads.length, 0);
  m.hook(launchRealRun);
  const before = readFileSync(cliEnv.FAKE_PI_CALLS, "utf8").trim().split("\n").length;
  const started = cliJSON(await m.cli(["start", "--message-seq", "21"]));
  assert.equal(started.result, "submitted");
  assert.match(started.runId, /^[a-f0-9-]{36}$/);
  assert.equal(m.requests.length, 1);
  const argv = m.requests[0].start.argv;
  assert.ok(argv.includes("--auto"), "the BB automatic path launches run --auto");
  assert.ok(argv.includes("--patch-only"), "chat uses the selected write mode");
  assert.ok(!argv.some(arg => arg === "--prepared" || arg.startsWith("--prepared=")));
  assert.deepEqual(m.attachmentReads, [{ owner: projectId, path: "note" }, { owner: projectId, path: "pixel" }]);
  const calls = readFileSync(cliEnv.FAKE_PI_CALLS, "utf8").trim().split("\n").slice(before).map(JSON.parse);
  assert.ok(calls.length > 0);
  assert.equal(calls[0].request.task, bound.events[0].data.input[0].text);
  assert.match(JSON.stringify(calls[0].request), /PRIVATE_ATTACHMENT_MARKER/);
  assert.equal(calls[0].images.length, 1);
  const delivered = Buffer.from(calls[0].images[0].data, "base64");
  assert.deepEqual(delivered.subarray(0, 33), PNG.subarray(0, 33));
  const compressed = [];
  for (let offset = 8; offset < delivered.length;) {
    const size = delivered.readUInt32BE(offset);
    if (delivered.toString("ascii", offset + 4, offset + 8) === "IDAT") compressed.push(delivered.subarray(offset + 8, offset + 8 + size));
    offset += size + 12;
  }
  const pixel = inflateSync(Buffer.concat(compressed));
  assert.ok(pixel[0] <= 4);
  assert.deepEqual(pixel.subarray(1), Buffer.from([255, 0, 0]), "the delivered one-pixel image is red after normalization");
  assert.equal((await m.status({})).phase, "ready");
  const reads = m.attachmentReads.length;
  assertCliRefused(await m.cli(["start", "--message-seq", "21"]));
  assert.equal(m.requests.length, 1, "a consumed message cannot launch again");
  assert.equal(m.attachmentReads.length, reads, "a duplicate does not transfer its files again");
  const report = cliJSON(await m.cli(["report", "--run-id", started.runId]));
  assert.equal(report.report.changedFiles, 2);
  assert.match(report.summary, /Патч не применён/);
  assert.equal(report.report.projectApplied, undefined);
  assert.equal(readFileSync(join(repo, "slug.py"), "utf8"), SOURCE);
  assert.equal(existsSync(join(repo, "tests")), false);
  assert.equal(typeof report.screenshots, "number");
  assert.ok(report.screenshots > 0);
  assert.ok(!JSON.stringify(report).includes(PNG.toString("base64")), "CLI report does not inline images");
  assertCliRefused(await m.cli(["report", "--run-id", randomUUID()]));
  for (const [index, command] of ["ask", "amend", "answer"].entries()) {
    const seq = String(41 + index * 10);
    m.input(messageInput(Number(seq), "PRIVATE_CLI_REPLY"));
    const args = [command, "--message-seq", seq, "--run-id", started.runId];
    if (command === "answer") args.push("--question-id", "q1");
    const reply = await m.cli(args);
    assertCliRefused(reply);
    assert.match(reply.stdout + (reply.stderr ?? ""), /privacy/);
    assert.equal(m.requests.length, 1);
    assert.equal(m.attachmentReads.length, reads);
  }
  console.log("PASS BB/CLI: exact user message and SDK files launch once; report omits image bytes; private continuations stay closed");
}

{
  const m = host();
  const folder = isolatedCheckout(m);
  const local = SOURCE + "# local change\n";
  writeFileSync(join(folder, "slug.py"), local);
  m.hook(launchRealRun);
  const { runId, result } = cliJSON(await m.cli(["start", "--message-seq", "11"]));
  assert.equal(result, "submitted");
  assert.ok(!m.requests[0].start.argv.includes("--patch-only"));
  const terminal = m.terminals.get(m.requests[0].id);
  assert.equal(terminal.exitCode, 2);
  assert.equal(readFileSync(join(folder, "slug.py"), "utf8"), local);
  assert.equal(existsSync(join(folder, "tests", "test_slug.py")), false);
  conflictView = await m.status({});
  assert.equal(conflictView.phase, "stopped");
  assert.equal(conflictView.analytics.stopReason, "apply_conflict");
  assert.ok(conflictView.steps.some(step => step.stage === "apply" && step.state === "stopped"));
  assert.equal(conflictView.report.projectApplied, undefined);
  assert.equal(conflictView.report.changedFiles, 2);
  assert.equal((await m.analytics()).reliability.working.stopped, 1);
  const out = join(m.storage, "runs", runId, "out");
  const patch = join(out, "result.patch");
  const original = readFileSync(patch);
  assert.deepEqual(original, readFileSync(join(out, "revision-1", "candidate-1", "candidate.patch")));
  const download = () => m.rpc("downloadPatch", { threadId, runId });
  conflictPatch = await download();
  assert.deepEqual(Buffer.from(conflictPatch.data, "base64"), original);
  try {
    writeFileSync(patch, original.toString("utf8").replace("lower()", "upper()"));
    assert.deepEqual(await download(), { state: "not_sent", reason: "result_unavailable" });
    assert.equal((await m.status({})).report, null, "a conflict still requires the exact published bytes");
  } finally { writeFileSync(patch, original); }

  // Model an incomplete rollback without inducing a filesystem failure.
  const journal = join(out, "journal.jsonl");
  const rows = readFileSync(journal, "utf8").trim().split("\n").map(JSON.parse);
  for (const row of rows.slice(-2)) {
    assert.equal(row.reason_code, "apply_conflict");
    row.status = "unknown";
    row.reason_code = "apply_partial";
  }
  writeFileSync(journal, rows.map(row => JSON.stringify(row)).join("\n") + "\n");
  terminal.exitCode = 3;
  m.sqlite.prepare("UPDATE flow_runs SET exitCode = 3 WHERE id = ?").run(runId);
  partialView = await m.status({});
  assert.equal(partialView.phase, "unknown");
  assert.equal(partialView.analytics.stopReason, "apply_partial");
  assert.equal(partialView.report, null);
  assert.deepEqual(await download(), { state: "not_sent", reason: "result_unavailable" });
  assert.equal((await m.analytics()).reliability.working.unknown, 1);
  assert.deepEqual(await m.rpc("submit", { threadId, projectId, requestId: randomUUID(), text: "Не повторять", attachments: [] }),
    { state: "not_sent", reason: "run_busy" });
  assert.equal(m.requests.length, 1);
  console.log("PASS BB/apply: a conflict preserves local edits and the verified patch, incomplete rollback blocks retry");
}

{
  const callsBefore = readFileSync(cliEnv.FAKE_PI_CALLS, "utf8");
  const cases = [
    ["attachment-mismatch", input => { input.message.attachments.localFiles++; }],
    ["group", input => { input.message.turnRequest.isGrouped = true; }],
    ["agent", input => { input.message.initiator = "agent"; input.events[0].data.initiator = "agent"; }],
    ["assistant", input => { input.message.role = "assistant"; input.message.turnRequest = null; }],
    ["pending", input => { input.message.turnRequest.status = "pending"; }],
    ["mismatch", input => { input.message.sourceSeqStart++; }],
    ["foreign-message", input => { input.message.threadId = "thr_foreign"; }],
    ["missing-join", input => { input.events[2].data.clientRequestId = randomUUID(); }],
    ["closed-turn", input => { input.events.push({ ...input.events[1], seq: 34, type: "turn/completed", data: { status: "completed", providerThreadId: "fixture" } }); }],
    ["race", input => {
      const newer = messageInput(35, "DO_NOT_SEND_LATEST");
      newer.events[2].scope = { ...input.events[1].scope };
      input.events.push(newer.events[0], newer.events[2]);
    }],
  ];
  for (const [name, change] of cases) {
    const m = host();
    const input = messageInput(31, "DO_NOT_SEND", [{ type: "localFile", path: "note", name: "note.txt" }]);
    change(input);
    m.input(input);
    assert.equal(cliJSON(await m.cli(["active"])).messageSeq, null, name);
    assertCliRefused(await m.cli(["start", "--message-seq", "31"]));
    assert.equal(m.requests.length, 0, name);
    assert.equal(m.attachmentReads.length, 0, name);
  }
  const m = host();
  m.input(messageInput(51));
  assert.equal(cliJSON(await m.cli(["active"])).messageSeq, 51);
  m.input(messageInput(61));
  assertCliRefused(await m.cli(["start", "--message-seq", "51"]));
  assertCliRefused(await m.cli(["start", "--message-seq", "61"], { projectId: "prj_foreign" }));
  assertCliRefused(await m.cli(["start", "--message-seq", "61", "--thread-id", "thr_foreign"]));
  assertCliRefused(await m.cli(["start", "--message-seq", "61", "--file", "/etc/hosts"]));
  assert.equal(m.requests.length, 0);
  assert.equal(m.attachmentReads.length, 0);
  assert.ok(m.threadReads.every(id => id === threadId));
  for (const path of ["missing", "foreign"]) {
    const n = host();
    n.input(messageInput(71, "DO_NOT_SEND", [{ type: "localFile", path: path === "foreign" ? "note" : path,
      name: "note.txt", ...(path === "foreign" ? { sourceProjectId: "prj_foreign" } : {}) }]));
    assertCliRefused(await n.cli(["start", "--message-seq", "71"]));
    assert.equal(n.requests.length, 0, "unavailable or foreign bytes block submission");
    if (path === "foreign") assert.equal(n.attachmentReads.length, 0);
  }
  assert.equal(readFileSync(cliEnv.FAKE_PI_CALLS, "utf8"), callsBefore, "refused messages never reach Pi");
  console.log("PASS BB/CLI refusal: race, grouped/agent/foreign inputs, stale sequence and unavailable attachments never launch");
}

{
  const m = host();
  m.input(messageInput(101));
  m.setRoots([storageRoot]);
  const plain = await m.cli(["active"]);
  assert.equal(plain.exitCode, 1);
  assert.match(plain.stderr ?? "", /Не удалось прочитать состояние Flow/);
  assert.match(plain.stderr ?? "", /repo_match/);
  const refusedReceipt = await m.cli(["active", "--message-seq", "101"]);
  assert.equal(refusedReceipt.exitCode, 1);
  assert.match(refusedReceipt.stderr ?? "", /Не удалось прочитать состояние Flow/);
  assert.match(refusedReceipt.stderr ?? "", /repo_match/);
  assert.match(refusedReceipt.stderr ?? "", /Доставка не подтверждена\. Не повторяйте отправку\./);
  const refusedReport = await m.cli(["report", "--run-id", randomUUID()]);
  assert.equal(refusedReport.exitCode, 1);
  assert.equal(refusedReport.stderr, "Исход Flow не подтверждён. Проверьте состояние без повторной отправки.");
  assert.equal(m.requests.length, 0, "failed reads never dispatch");

  const unavailable = host();
  unavailable.input(messageInput(111));
  const missingReceipt = await unavailable.cli(["active", "--message-seq", "999"]);
  assert.equal(missingReceipt.exitCode, 1);
  assert.match(missingReceipt.stderr ?? "", /Доставка не подтверждена\. Не повторяйте отправку\./);
  assert.equal(unavailable.requests.length, 0);

  const failing = host();
  failing.input(messageInput(121));
  const privateMarker = "PRIVATE_ACTIVE_READ_MARKER";
  failing.checkout(() => { throw new Error(`${privateMarker} /private/repository/path`); });
  for (const args of [["active"], ["active", "--message-seq", "121"]]) {
    const reply = await failing.cli(args);
    assert.equal(reply.exitCode, 1, args.join(" "));
    assert.match(reply.stderr ?? "", /Не удалось прочитать состояние Flow/);
    assert.ok(!`${reply.stdout ?? ""}${reply.stderr ?? ""}`.includes(privateMarker), "active failure never exposes private error data");
  }
  const failedReport = await failing.cli(["report", "--run-id", randomUUID()]);
  assert.equal(failedReport.exitCode, 1);
  assert.equal(failedReport.stderr, "Исход Flow не подтверждён. Проверьте состояние без повторной отправки.");
  assert.ok(!`${failedReport.stdout ?? ""}${failedReport.stderr ?? ""}`.includes(privateMarker), "report keeps the old generic catch without private data");
  assert.equal(failing.requests.length, 0, "failed reads never dispatch");
  console.log("PASS BB/CLI active: known refusal keeps its reason, unconfirmed receipt never invites a resend, private errors stay hidden and report keeps its generic failure");
}

{
  const task = "Update slug.py so slugify trims and collapses separators, and add tests/test_slug.py.";
  const selection = paths(["slug.py"], ["slug.py"], ["tests/test_slug.py"]);

  // настройки repos больше нет. Достаточно, чтобы cwd совпал с единственным корнем в BB
  const plain = host();
  plain.input(messageInput(201));
  assert.equal(cliJSON(await plain.cli(["active"])).messageSeq, 201,
    "без настройки repos active разрешён при точном совпадении cwd с единственным корнем");
  const plainPrepared = await plain.prepare({ task, paths: selection });
  assert.equal(plainPrepared.ready, true, JSON.stringify(plainPrepared));

  // путь окружения может быть ссылкой, поэтому сверяем его с корнем после раскрытия ссылки
  const repoLink = join(storageRoot, "repo-link");
  symlinkSync(repo, repoLink);
  const canonical = host();
  canonical.setEnvironmentPath(repoLink);
  canonical.setRoots([repo]);
  canonical.input(messageInput(211));
  assert.equal(cliJSON(await canonical.cli(["active"])).messageSeq, 211,
    "символическая ссылка пути окружения канонизируется до корня cwd");
  const canonicalInspect = await canonical.rpc("inspect", { threadId });
  assert.equal(canonicalInspect.repo, repo, "выбран канонический путь cwd, а не ссылка");

  // если корней несколько, подходит только тот, который точно совпадает с cwd
  const otherRoot = realpathSync(mkdtempSync(join(storageRoot, "extra-root-")));
  const nestedRoot = join(otherRoot, "nested");
  mkdirSync(nestedRoot, { mode: 0o700 });
  const among = host();
  among.setRoots([storageRoot, otherRoot, nestedRoot, repo]);
  among.input(messageInput(221));
  assert.equal(cliJSON(await among.cli(["active"])).messageSeq, 221,
    "другие корни не мешают active при точном совпадении cwd");
  const amongInspect = await among.rpc("inspect", { threadId });
  assert.equal(amongInspect.repo, repo, "среди нескольких корней выбирается корень, равный cwd");
  const amongPrepared = await among.prepare({ task, paths: selection });
  assert.equal(amongPrepared.ready, true, JSON.stringify(amongPrepared));

  // если cwd указывает на родительскую папку, даже единственный репозиторий внутри неё не подходит
  const parent = host();
  parent.setEnvironmentPath(storageRoot);
  parent.setRoots([repo]);
  parent.input(messageInput(231));
  const parentActive = await parent.cli(["active"]);
  assert.equal(parentActive.exitCode, 1);
  assert.match(parentActive.stderr ?? "", /Не удалось прочитать состояние Flow/);
  assert.match(parentActive.stderr ?? "", /repo_match/);
  assert.deepEqual(await parent.prepare({ task, paths: selection }),
    { state: "not_sent", reason: "repo_match" }, "родительский cwd с единственным дочерним корнем отклоняется");
  assert.equal(parent.requests.length, 0, "отказ по корню не запускает терминал");

  // если после подготовки сменился корень, прежнее подтверждение больше не действует
  const changedBeforeStart = host();
  const prepared = await changedBeforeStart.prepare({ task, paths: selection });
  assert.equal(prepared.ready, true, JSON.stringify(prepared));
  changedBeforeStart.setRoots([storageRoot]);
  assert.deepEqual(await changedBeforeStart.start({ requestId: randomUUID(), preparationId: prepared.preparationId }),
    { state: "not_sent", reason: "repo_match" }, "смена корня после подготовки отклоняет запуск");
  assert.equal(changedBeforeStart.requests.length, 0, "смена корня до запуска не создаёт терминал");

  // корень может смениться и после первой проверки, поэтому перед отправкой в терминал проверяем его снова
  const racing = host();
  racing.input(messageInput(241));
  const callsBefore = readFileSync(cliEnv.FAKE_PI_CALLS, "utf8");
  let checkouts = 0;
  racing.checkout(() => {
    checkouts++;
    if (checkouts === 2) racing.setRoots([storageRoot]);
  });
  const raced = await racing.cli(["start", "--message-seq", "241"]);
  assert.equal(raced.exitCode, 0, raced.stderr ?? raced.stdout);
  const racedBody = JSON.parse(raced.stdout);
  assert.equal(racedBody.result.state, "not_sent");
  assert.equal(racedBody.result.reason, "repo_match", "повторная проверка корня перед запуском ловит смену");
  assert.ok(checkouts >= 2, "корень перепроверяется после первичного выбора");
  assert.equal(racing.requests.length, 0, "смена корня до отправки не запускает Go");
  assert.equal(readFileSync(cliEnv.FAKE_PI_CALLS, "utf8"), callsBefore, "отклонённый запуск не доходит до Pi");
  console.log("PASS BB/repo: without repos setting only the canonical cwd root launches; extra roots, parent with one child, and root changes before launch are checked");
}

{
  const callsBefore = readFileSync(cliEnv.FAKE_PI_CALLS, "utf8");
  for (const invalidation of ["close", "cancel"]) {
    const m = host();
    const input = messageInput(81, "DO_NOT_DISPATCH", [{ type: "localFile", path: "note", name: "note.txt" }]);
    m.input(input);
    const controller = new AbortController();
    let crossed = false;
    m.checkout(() => {
      if (!crossed && m.attachmentReads.length) {
        crossed = true;
        if (invalidation === "cancel") controller.abort();
        else input.events.push({ ...input.events[1], seq: 84, type: "turn/completed", data: { status: "completed", providerThreadId: "fixture" } });
      }
    });
    assertCliRefused(await m.cli(["start", "--message-seq", "81"], { signal: controller.signal }));
    assert.ok(crossed, "invalidate after attachments have been prepared and during the final checkout check");
    assert.equal(m.requests.length, 0, "a turn change or cancellation before dispatch cannot launch Go");
  }
  assert.equal(readFileSync(cliEnv.FAKE_PI_CALLS, "utf8"), callsBefore);
}

{
  const m = host({ questionsVerified: true });
  m.input(messageInput(151));
  let messageReads = 0;
  m.message(() => {
    if (++messageReads === 2) m.settings.questionsVerified = false;
  });
  const beforeCalls = readFileSync(cliEnv.FAKE_PI_CALLS, "utf8");
  assertCliRefused(await m.cli(["start", "--message-seq", "151"]));
  assert.ok(messageReads >= 2, "revoke the interactive permission during the final input read, not before validation");
  assert.equal(m.requests.length, 0, "revoked interactive permission cannot reach Go with stale --interactive");
  assert.equal(readFileSync(cliEnv.FAKE_PI_CALLS, "utf8"), beforeCalls);
}

for (const flags of [[], ["--patch-only"]]) {
  const m = host({ patchOnly: true });
  let reads = 0;
  m.message(() => { if (++reads === 2) m.settings.patchOnly = false; });
  assertCliRefused(await m.cli(["start", "--message-seq", "11", ...flags]));
  assert.ok(reads >= 2, "switch to apply during final chat message validation");
  assert.equal(m.requests.length, 0, "changing the write mode cannot dispatch the chat request");
}

async function waitUntil(predicate, description) {
  const deadline = Date.now() + 10_000;
  while (Date.now() < deadline) {
    if (await predicate()) return;
    await new Promise(resolve => setTimeout(resolve, 20));
  }
  assert.fail(description);
}

{
  const originalScenario = readFileSync(scenarioPath);
  const gate = join(storageRoot, "receipt-gate");
  writeFileSync(scenarioPath, JSON.stringify({ ...JSON.parse(originalScenario), _gate: gate,
    amend_analysis: { effect: "report", paths: [], reason: "report-only note" } }));
  const m = host({ amendmentsVerified: true, questionsVerified: true, patchOnly: true }, true);
  assertLegacyPreserved(m);
  let child;
  let finished;
  m.hook((request, terminal) => {
    if (request.start.argv[1] !== "run") return launchRealRun(request, terminal);
    const [binary, ...args] = request.start.argv;
    child = spawn(binary, args, { cwd: repo, env: cliEnv, stdio: "ignore" });
    finished = new Promise((resolve, reject) => {
      child.once("error", reject);
      child.once("exit", code => {
        terminal.status = "exited";
        terminal.closeReason = "process-exit";
        terminal.exitCode = code;
        resolve(code);
      });
    });
  });
  try {
    m.input(messageInput(91));
    const started = cliJSON(await m.cli(["start", "--message-seq", "91"]));
    assert.equal(started.result, "submitted");
    assert.equal(m.sqlite.prepare("SELECT fingerprint FROM flow_runs WHERE id = ?").get(started.runId).fingerprint, "", "patch-only HEAD runs keep their compatibility value");
    await waitUntil(() => existsSync(gate + ".ready"), "the stub Explorer must be waiting before amendments");
    m.settings.amendmentsVerified = false;
    m.hook(launchRealRun);
    const sentinelId = randomUUID();
    assert.equal(await m.amend({ runId: started.runId, id: sentinelId, text: "Flow SDK privacy sentinel", sentinel: true }), "queued");
    const sentinelLaunches = m.requests.length;
    assert.equal(await m.amend({ runId: started.runId, id: sentinelId, text: "Flow SDK privacy sentinel", sentinel: true }), "queued");
    assert.equal(m.requests.length, sentinelLaunches, "sentinel receipt lookup never resends");
    m.settings.amendmentsVerified = true;
    for (const method of ["amend", "amendBundle"]) {
      const id = randomUUID();
      const result = await m.rpc(method, { threadId, runId: randomUUID(),
        ...(method === "amend" ? { id, sentinel: false } : { requestId: id, projectId, attachments: [] }), text: "FOREIGN_RUN" });
      assert.equal(result.state, "not_sent");
      assert.equal(result.reason, "binding");
    }
    let releaseAmendment;
    let amendmentEntered;
    const entered = new Promise(resolve => { amendmentEntered = resolve; });
    const release = new Promise(resolve => { releaseAmendment = resolve; });
    m.hook(async (request, terminal) => { amendmentEntered(); await release; launchRealRun(request, terminal); });
    const pending = m.rpc("amendBundle", { threadId, projectId, runId: started.runId, requestId: randomUUID(), text: "SLOT_OWNER", attachments: [] });
    await Promise.race([entered, pending.then(result => assert.fail(`slot owner did not launch: ${JSON.stringify(result)}`))]);
    try {
      const count = m.requests.length;
      for (const method of ["amend", "amendBundle"]) {
        const id = randomUUID();
        const refused = await m.rpc(method, { threadId, runId: started.runId,
          ...(method === "amend" ? { id, sentinel: false } : { requestId: id, projectId, attachments: [] }), text: "BUSY_SLOT" });
        assert.equal(refused.reason, "amend_busy");
        assert.equal(m.requests.length, count, "occupied amendment slot cannot launch another terminal");
      }
    } finally { releaseAmendment(); await pending; }
    m.input(messageInput(101, "FIRST_PRIVATE_NOTE"));
    let acceptedAmendmentId;
    m.hook((request, terminal) => {
      launchRealRun(request, terminal);
      assert.equal(request.start.argv[1], "amend");
      assert.equal(terminal.exitCode, 0, "Go accepts the original amendment before permission is revoked");
      acceptedAmendmentId = request.start.argv.find(arg => arg.startsWith("--id=")).slice(5);
      m.settings.amendmentsVerified = false;
    });
    const hiddenAmendment = cliJSON(await m.cli(["amend", "--message-seq", "101", "--run-id", started.runId]));
    assert.equal(hiddenAmendment.runId, started.runId);
    assert.equal(hiddenAmendment.result, "unknown", "revocation after dispatch cannot truthfully report not_sent");
    assert.ok(!JSON.stringify(hiddenAmendment).includes("queued"), "the accepted receipt stays hidden while permission is revoked");
    assert.equal(await m.rpc("amendReceipt", { threadId, runId: started.runId, requestId: acceptedAmendmentId }), "unknown",
      "reconciling an already-sent amendment must also remain unknown while permission is revoked");
    const dispatched = m.requests.length;
    assert.equal(dispatched, 4, "exactly one run, one sentinel, the slot owner and the original CLI amendment have been dispatched");
    m.settings.amendmentsVerified = true;
    m.hook(launchRealRun);
    const first = cliJSON(await m.cli(["active", "--message-seq", "101"]));
    assert.equal(first.receiptRequestId, acceptedAmendmentId, "restoring permission recovers the original operation, not a replacement");
    assert.equal(m.sqlite.prepare("SELECT fingerprint FROM flow_amendments WHERE runId = ? AND id = ?").get(started.runId, acceptedAmendmentId).fingerprint, "", "new amendments supply only an empty compatibility value");
    assertLegacyPreserved(m);
    assert.equal(await m.rpc("amendReceipt", { threadId, runId: started.runId, requestId: acceptedAmendmentId }), "queued");
    assertCliRefused(await m.cli(["amend", "--message-seq", "101", "--run-id", started.runId]));
    assert.equal(m.requests.length, dispatched, "receipt recovery and a repeated message never dispatch the amendment again");
    assert.equal(first.messageSeq, 101);
    assert.equal(first.runId, started.runId);
    assert.equal(first.receipt, "queued");
    assert.match(first.receiptRequestId, /^[a-f0-9-]{36}$/);
    m.input(messageInput(111, "SECOND_PRIVATE_NOTE"));
    const second = cliJSON(await m.cli(["amend", "--message-seq", "111", "--run-id", started.runId]));
    assert.equal(second.result, "queued");
    const latest = cliJSON(await m.cli(["active", "--message-seq", "111"]));
    assert.equal(latest.receipt, "queued");
    assert.notEqual(latest.receiptRequestId, first.receiptRequestId);
    const requests = m.requests.length;
    const reads = m.attachmentReads.length;
    m.input(messageInput(121, "A_NEW_TURN"));
    assert.deepEqual(cliJSON(await m.cli(["active", "--message-seq", "101"])), first,
      "receipt lookup after a new turn must refer to the original operation, not the latest amendment");
    assertCliRefused(await m.cli(["active", "--message-seq", "91"]));
    assertCliRefused(await m.cli(["active", "--message-seq", "999"]));
    assertCliRefused(await m.cli(["active", "--message-seq", "101"], { projectId: "prj_foreign" }));
    m.settings.amendmentsVerified = false;
    assertCliRefused(await m.cli(["active", "--message-seq", "101"]));
    m.settings.amendmentsVerified = true;
    assert.equal(m.requests.length, requests, "exact receipt lookup never dispatches again");
    assert.equal(m.attachmentReads.length, reads);

    for (const [index, command] of ["amend", "ask"].entries()) {
      m.checkout(() => {});
      const flag = command === "amend" ? "amendmentsVerified" : "questionsVerified";
      m.input(messageInput(161 + index * 10, "REVOKED_PRIVATE_INPUT"));
      let messageReads = 0;
      m.message(() => { if (++messageReads === 2) m.settings[flag] = false; });
      const beforeCalls = readFileSync(cliEnv.FAKE_PI_CALLS, "utf8");
      try {
        assertCliRefused(await m.cli([command, "--message-seq", String(161 + index * 10), "--run-id", started.runId]));
        assert.ok(messageReads >= 2, "permission is revoked during the final input read");
        assert.equal(m.requests.length, requests, "revocation must prevent dispatch, not merely hide its result");
        assert.equal(readFileSync(cliEnv.FAKE_PI_CALLS, "utf8"), beforeCalls, "revoked input is never sent to Pi");
      } finally { m.message(() => {}); m.settings[flag] = true; }
    }

    let activeRevoked = false;
    m.message(() => { activeRevoked = true; m.settings.amendmentsVerified = false; });
    try {
      const reply = await m.cli(["active"]);
      assert.ok(activeRevoked, "revoke amendment privacy while active reads the current message");
      assert.ok(!(reply.stdout ?? "").includes(latest.receiptRequestId), "active must not disclose a receipt loaded before revocation");
      if (reply.exitCode === 0) {
        const state = JSON.parse(reply.stdout);
        assert.equal(state.receipt, null);
        assert.equal(Object.hasOwn(state, "receiptRequestId"), false, "ordinary active never exposes an operation identifier");
      }
      assert.equal(m.requests.length, requests);
    } finally { m.message(() => {}); m.settings.amendmentsVerified = true; }

    let checkoutSeen = false;
    let receiptRevoked = false;
    m.checkout(() => { checkoutSeen = true; });
    m.settingsRead(snapshot => {
      if (checkoutSeen && !receiptRevoked && snapshot.amendmentsVerified) {
        receiptRevoked = true;
        m.settings.amendmentsVerified = false;
      }
    });
    try {
      const reply = await m.cli(["active", "--message-seq", "101"]);
      assert.ok(receiptRevoked, "revoke after the receipt permission snapshot has been read");
      assertCliRefused(reply);
      assert.ok(!(reply.stdout ?? "").includes(first.receiptRequestId), "revoked receipt data is not disclosed");
      assert.equal(m.requests.length, requests);
    } finally { m.settingsRead(() => {}); m.checkout(() => {}); m.settings.amendmentsVerified = true; }

    for (const [index, command] of ["amend", "ask"].entries()) {
      const seq = 131 + index * 10;
      const input = messageInput(seq, "DO_NOT_SEND_LATE_NOTE", [{ type: "localFile", path: "note", name: "note.txt" }]);
      m.input(input);
      const beforeReads = m.attachmentReads.length;
      const beforeCalls = readFileSync(cliEnv.FAKE_PI_CALLS, "utf8");
      const controller = new AbortController();
      let crossed = false;
      m.checkout(() => {
        if (!crossed && m.attachmentReads.length > beforeReads) {
          crossed = true;
          if (command === "ask") controller.abort();
          else input.events.push({ ...input.events[1], seq: seq + 3, type: "turn/completed", data: { status: "completed", providerThreadId: "fixture" } });
        }
      });
      assertCliRefused(await m.cli([command, "--message-seq", String(seq), "--run-id", started.runId], { signal: controller.signal }));
      assert.ok(crossed, "the continuation reaches its final checkout check before invalidation");
      assert.equal(m.requests.length, requests, "a stale continuation cannot reach Go");
      assert.equal(readFileSync(cliEnv.FAKE_PI_CALLS, "utf8"), beforeCalls, "a cancelled question cannot reach Pi");
    }
  } finally {
    m.checkout(() => {});
    writeFileSync(gate, "continue");
    writeFileSync(scenarioPath, originalScenario);
    if (child) {
      const stop = setTimeout(() => child.kill("SIGKILL"), 5000);
      try { await finished; } finally { clearTimeout(stop); }
    }
  }
  console.log("PASS BB/CLI repair: late invalidation blocks dispatch and exact receipt lookup survives later amendments without resending");
}

{
  const originalScenario = readFileSync(scenarioPath);
  const privateQuestion = "REVOKED_QUESTION_PRIVATE_MARKER";
  writeFileSync(scenarioPath, JSON.stringify({ ...JSON.parse(originalScenario),
    explore: { status: "question", question: privateQuestion, choices: [{ id: "yes", label: "Continue" }] } }));
  const m = host({ questionsVerified: true });
  let child;
  let finished;
  m.hook((request, terminal) => {
    const [binary, ...args] = request.start.argv;
    child = spawn(binary, args, { cwd: repo, env: cliEnv, stdio: "ignore" });
    finished = new Promise((resolve, reject) => {
      child.once("error", reject);
      child.once("exit", code => {
        terminal.status = "exited";
        terminal.closeReason = "process-exit";
        terminal.exitCode = code;
        resolve(code);
      });
    });
  });
  try {
    m.input(messageInput(181));
    const started = cliJSON(await m.cli(["start", "--message-seq", "181"]));
    assert.equal(started.result, "submitted");
    let pending;
    await waitUntil(async () => { pending = await m.status({}); return Boolean(pending.questionId); }, "the real Go run must be waiting for its private question");
    m.setExperimentalDirectory(repo);
    try {
      assert.deepEqual(await m.question(started.runId, pending.questionId), { state: "not_sent", reason: "binding" },
        "question lookup refuses a storage directory temporarily bound to the repository");
    } finally { m.setExperimentalDirectory(m.storage); }
    pending = await m.status({});
    assert.ok(pending.questionId, "restoring the private directory preserves the pending question");
    m.repoScan(true);
    try {
      const incompleteRepoScan = await m.status({});
      assert.equal(incompleteRepoScan.phase, "unknown");
      assert.equal(incompleteRepoScan.issue, "repo_scan");
      assert.equal(incompleteRepoScan.polling, true);
      assert.equal(incompleteRepoScan.questionId, null);
    } finally { m.repoScan(false); }
    pending = await m.status({});
    assert.equal(pending.questionId, JSON.parse(readFileSync(join(m.storage, "runs", started.runId, "out", "question.json"), "utf8")).id,
      "a complete repo scan restores the same waiting question");
    const journalPath = join(m.storage, "runs", started.runId, "out", "journal.jsonl");
    const hiddenJournalPath = `${journalPath}.r4-temporary-hide`;
    let journalMoved = false;
    try {
      renameSync(journalPath, hiddenJournalPath);
      journalMoved = true;
      const unreadableJournal = await m.status({});
      assert.equal(unreadableJournal.phase, "unknown");
      assert.equal(unreadableJournal.issue, "journal");
      assert.equal(unreadableJournal.polling, true);
      assert.equal(unreadableJournal.questionId, null);
    } finally {
      if (journalMoved && existsSync(hiddenJournalPath)) renameSync(hiddenJournalPath, journalPath);
    }
    pending = await m.status({});
    assert.equal(pending.questionId, JSON.parse(readFileSync(join(m.storage, "runs", started.runId, "out", "question.json"), "utf8")).id,
      "restoring the journal restores the same live question");
    const allowed = cliJSON(await m.cli(["active"]));
    assert.equal(allowed.question.question, privateQuestion, "the positive control really has private data to disclose");
    let revoked = false;
    m.message(() => { revoked = true; m.settings.questionsVerified = false; });
    const hidden = await m.cli(["active"]);
    assert.ok(revoked, "the permission changes while active reads the current message");
    assert.ok(!(hidden.stdout ?? "").includes(privateQuestion), "active must not disclose a question loaded before revocation");
    if (hidden.exitCode === 0) assert.equal(JSON.parse(hidden.stdout).question, null);
    m.message(() => {});
    m.settings.questionsVerified = true;
    m.input(messageInput(191, "PRIVATE_ANSWER_MUST_NOT_BE_SENT"));
    let messageReads = 0;
    m.message(() => { if (++messageReads === 2) m.settings.questionsVerified = false; });
    const beforeCalls = readFileSync(cliEnv.FAKE_PI_CALLS, "utf8");
    assertCliRefused(await m.cli(["answer", "--message-seq", "191", "--run-id", started.runId, "--question-id", pending.questionId]));
    assert.ok(messageReads >= 2, "revoke answer permission during its final input check");
    assert.equal(m.requests.length, 1);
    assert.equal(readFileSync(cliEnv.FAKE_PI_CALLS, "utf8"), beforeCalls, "the refused answer must not resume a model");
  } finally {
    m.message(() => {});
    writeFileSync(scenarioPath, originalScenario);
    if (child) {
      child.kill("SIGTERM");
      const stop = setTimeout(() => child.kill("SIGKILL"), 5000);
      try { await finished; } finally { clearTimeout(stop); }
    }
  }
  console.log("PASS BB/privacy revocation: stale permissions cannot start, amend, ask, answer or disclose private questions and receipts");
}

// --- closed loop for the answer form ------------------------------------------

{
  const React = require("react");
  const { JSDOM } = require("jsdom");
  const { act, createElement: h } = React;
  const dom = new JSDOM('<div id="root"></div><div id="banner"></div>', { url: "http://localhost/", pretendToBeVisual: true });
  const popupElement = dom.window.document.getElementById("root");
  const bannerElement = dom.window.document.getElementById("banner");
  const visibleNodes = (selector, element = bannerElement) => [...element.querySelectorAll(selector)]
    .filter(node => !node.closest('[hidden], details:not([open])'));
  const visibleText = element => visibleNodes("p, button", element)
    .map(node => node.textContent).join(" ");
  Object.assign(globalThis, {
    window: dom.window, document: dom.window.document, sessionStorage: dom.window.sessionStorage,
    IS_REACT_ACT_ENVIRONMENT: true,
  });
  const { createRoot } = require("react-dom/client");
  class RpcError extends Error {
    constructor(code) { super(code); this.code = code; }
  }
  let popup;
  let questionPopup;
  let askPopup;
  let notesPopup;
  let banner;
  let flowCommand;
  let openedPopup;
  let activeView;
  let inspectionOptions;
  let submitHandler = () => "unknown";
  let amendmentHandler = () => "unknown";
  let directAmendHandler = () => "unknown";
  let receiptHandler = () => "unknown";
  let questionHandler = async () => question;
  let answerHandler = async () => "accepted";
  let answerRequestCount = 0;
  let statusHandler;
  const submissions = [];
  const realtimeListeners = new Set();
  let draft = { text: "Исправь slugify", mentions: [], attachments: [{ type: "localFile", path: "note", name: "note.txt" }] };
  const composer = { scope: { kind: "thread", environmentId, projectId, threadId }, selection: { providerId: "pi" },
    get draft() { return Object.freeze(structuredClone(draft)); }, text: "draft", isSubmittingBlocked: false,
    replace(fn) { draft = fn(draft); }, experimental_closePopup() {},
    experimental_openPopup(id) { openedPopup = id; return true; } };
  let calls = [];
  let reportRequest;
  let reportCompletion;
  let patchRequest;
  let notesRequest;
  const savedFiles = [];
  let question;
  let askRequestCount = 0;
  let askHandler = async () => ({ id: "ask-test", answer: "Сводка по текущему запуску" });
  const uiSettings = { questionsVerified: true, amendmentsVerified: true };
  globalThis.__bbPluginRuntime = {
    react: React,
    jsxRuntime: require("react/jsx-runtime"),
    pluginSdkApp: {
      definePluginApp: setup => setup({
        composer: {
          customize: config => {
            popup = config.experimental_popups.find(entry => entry.id === "flow").component;
            questionPopup = config.experimental_popups.find(entry => entry.id === "flow-question").component;
            askPopup = config.experimental_popups.find(entry => entry.id === "flow-ask").component;
            notesPopup = config.experimental_popups.find(entry => entry.id === "flow-report-notes").component;
            banner = config.banners[0].component;
          },
          experimental_registerCommand(command) { if (command.id === "flow") flowCommand = command; },
        },
      }),
      experimental_CollapsibleStackCard: ({ title, children }) => h("section", null, h("h1", null, title), children),
      experimental_PluginRpcCallError: RpcError,
      experimental_saveFile: async file => { savedFiles.push(file.fileName); },
      experimental_usePluginId: () => "flow-local",
      useComposer: () => composer,
      useSdk: () => ({}),
      useSettings: () => ({ values: uiSettings }),
      useRealtime(topic, listener) {
        React.useEffect(() => {
          if (topic !== "flow-changed") return;
          realtimeListeners.add(listener);
          return () => { realtimeListeners.delete(listener); };
        }, [topic, listener]);
      },
      useRealtimeConnectionState: () => "connected",
      // эффект зависит от ссылки на `call`. Если менять её при каждом рендере, запросы статуса зациклятся
      useRpc: () => ({ call: rpcCall }),
    },
  };
  function view() {
    return {
      runId: "00000000-0000-0000-0000-000000000001", phase: "running", issue: null,
      receipt: null, receiptRequestId: null, polling: false, questionId: "q1",
      exitCode: null, revision: 1, active: 1, steps: [{ stage: "explore", revision: 1, attempt: 1, check: null,
        state: "question", superseded: false, durationMs: null }],
      timing: null, amendment: null, reportOnly: false,
      analytics: { roleAttempts: 1, roleFinished: 1, input: { bytes: 10, measured: 1 }, output: { bytes: 10, measured: 1 },
        reworked: false, technicalFailure: false, amended: false, waitMs: null, answers: null, returns: [],
        outcomes: [], reasons: [], stopReason: null },
    };
  }
  function inspection() {
    return { environmentId, repo, sentinelOnly: false, view: view(), ...inspectionOptions };
  }
  async function rpcCall(method, input) {
    calls.push({ method, input });
    if (method === "inspect") return inspection();
    if (method === "prepare") return { ...readyRun.prepared, preparationId: randomUUID() };
    if (method === "start") return { state: "not_sent", reason: "preparation" };
    if (method === "status") return statusHandler ? statusHandler(input) : activeView === undefined ? view() : activeView;
    if (method === "submit") { submissions.push(input); return submitHandler(input); }
    if (method === "amendBundle") return amendmentHandler(input);
    if (method === "amend") return directAmendHandler(input);
    if (method === "amendReceipt") return receiptHandler(input);
    if (method === "reportNotes" && notesRequest) return notesRequest;
    if (method === "downloadPatch" && patchRequest) return patchRequest;
    if (["runReport", "downloadPatch", "runScreenshots"].includes(method)) {
      if (method === "runReport" && reportRequest) return reportRequest;
      const response = readyRun.host.rpc(method, input);
      if (method === "runReport") reportCompletion = response;
      return response;
    }
    if (method === "result") return { state: "not_sent", reason: "result_unavailable" };
    if (method === "analytics") return { sampled: 0, assessed: 0, withoutRework: 0, withoutTechnicalFailure: 0,
      reliability: { working: expectedCohort(), diagnostic: expectedCohort(), unclassified: expectedCohort() } };
    if (method === "ask") { askRequestCount++; return askHandler(input); }
    if (method === "question") return questionHandler(input);
    if (method === "answer") { answerRequestCount++; return answerHandler(input); }
    throw new Error("unexpected call " + method);
  }
  await import(appURL);
  assert.ok(popup, "the plugin registers the Flow popup");
  assert.ok(flowCommand, "the plugin registers the command that opens Flow manually");

  async function render(component = popup) {
    calls = [];
    const root = createRoot(popupElement);
    await act(async () => { root.render(h(component)); });
    await act(async () => { await Promise.resolve(); });
    return root;
  }
  function byText(text) {
    return [...dom.window.document.querySelectorAll("button, label")].find(node => node.textContent.includes(text));
  }
  async function signalStatus() {
    await act(async () => {
      for (const listener of [...realtimeListeners]) listener({ threadId: composer.scope.threadId });
      await Promise.resolve();
    });
  }
  async function amendmentSubmitButton() {
    let send = byText("Отправить уточнение");
    if (!send) {
      const open = byText("Дополнить");
      assert.ok(open, "the Flow card exposes the amendment details");
      await act(async () => { open.click(); });
      send = byText("Отправить уточнение");
    }
    assert.ok(send, "the details form exposes its explicit send action");
    return send;
  }
  async function sendAmendment() {
    const send = await amendmentSubmitButton();
    await act(async () => { send.click(); });
  }

  question = { id: "q1", revision: 1, attempt_id: "r1:1", deadline_ms: Date.now() + 60_000,
    question: "Which whitespace class?", choices: [{ id: "spaces", label: "Spaces only" }, { id: "all", label: "All whitespace" }] };
  let root = await render(questionPopup);
  assert.match(dom.window.document.body.textContent, /Which whitespace class\?/);
  assert.match(dom.window.document.body.textContent, /Свой ответ/);

  const own = byText("Свой ответ");
  assert.ok(own);
  await act(async () => { own.querySelector("input").click(); });
  const textarea = dom.window.document.querySelector("textarea");
  assert.ok(textarea, "the free-text option opens an input");
  const choice = byText("All whitespace");
  assert.ok(choice);
  await act(async () => { choice.querySelector("input").click(); });
  const send = byText("Отправить ответ");
  await act(async () => { send.click(); });
  await act(async () => { await Promise.resolve(); });
  const answer = calls.filter(call => call.method === "answer");
  assert.equal(answer.length, 1);
  assert.deepEqual(answer[0].input.response, { choiceId: "all" });
  assert.match(dom.window.document.body.textContent, /Ответ принят/);
  await act(async () => { root.unmount(); });

  root = await render(questionPopup);
  await act(async () => { byText("Свой ответ").querySelector("input").click(); });
  const free = dom.window.document.querySelector("textarea");
  await act(async () => {
    Object.getOwnPropertyDescriptor(dom.window.HTMLTextAreaElement.prototype, "value").set.call(free, "Все пробельные символы");
    free.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
  });
  await act(async () => { byText("Отправить ответ").click(); });
  assert.deepEqual(calls.find(c => c.method === "answer")?.input.response, { text: "Все пробельные символы" });
  await act(async () => { root.unmount(); });

  question = { id: "q-retain", revision: 1, attempt_id: "r1:2", deadline_ms: Date.now() + 60_000,
    question: "Can the draft survive a status refresh?", choices: [{ id: "yes", label: "Yes" }] };
  activeView = { ...view(), questionId: question.id };
  root = await render(questionPopup);
  await act(async () => { await Promise.resolve(); });
  await act(async () => { byText("Свой ответ").querySelector("input").click(); });
  const retainedText = "сохранённый ответ";
  let retained = dom.window.document.querySelector("textarea");
  await act(async () => {
    Object.getOwnPropertyDescriptor(dom.window.HTMLTextAreaElement.prototype, "value").set.call(retained, retainedText);
    retained.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
  });
  let statusFails = true;
  statusHandler = () => {
    if (statusFails) { statusFails = false; throw new Error("transient status failure"); }
    return activeView;
  };
  await signalStatus();
  assert.equal(dom.window.document.querySelector("textarea"), null,
    "an unconfirmed answer is hidden while status is unavailable");
  await signalStatus();
  await waitUntil(() => dom.window.document.querySelector("textarea") !== null, "the confirmed question returns after status recovery");
  retained = dom.window.document.querySelector("textarea");
  assert.equal(retained.value, retainedText, "the private answer stays in memory across one transient status failure");
  assert.equal(byText("Отправить ответ").disabled, false, "status recovery reconfirms the same question before enabling send");
  await act(async () => { byText("Отправить ответ").click(); });
  assert.deepEqual(calls.find(call => call.method === "answer")?.input.response, { text: retainedText });
  await act(async () => { root.unmount(); });
  statusHandler = undefined;

  question = { id: "q-unavailable", revision: 1, attempt_id: "r1:5", deadline_ms: Date.now() + 60_000,
    question: "Can a temporarily unreadable question retain its draft?", choices: [{ id: "yes", label: "Yes" }] };
  activeView = { ...view(), questionId: question.id, questionsEnabled: true };
  questionHandler = async () => question;
  root = await render(questionPopup);
  await waitUntil(() => Boolean(byText("Свой ответ")), "the temporary-read test starts from a confirmed question");
  await act(async () => { byText("Свой ответ").querySelector("input").click(); });
  const unavailableDraft = "PRESERVE_DURING_LOCAL_READ_FAILURE";
  let unavailableField = dom.window.document.querySelector("textarea");
  await act(async () => {
    Object.getOwnPropertyDescriptor(dom.window.HTMLTextAreaElement.prototype, "value").set.call(unavailableField, unavailableDraft);
    unavailableField.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
  });
  let localQuestionReads = 0;
  activeView = { ...view(), phase: "running", questionId: null, questionsEnabled: true, questionUnavailable: true };
  await signalStatus();
  assert.equal(activeView.questionUnavailable, true, "status marks an unreadable question unavailable only while still running and permitted");
  assert.equal(activeView.phase, "running");
  assert.equal(activeView.questionId, null);
  assert.equal(activeView.questionsEnabled, true);
  assert.equal(byText("Отправить ответ"), undefined, "an unavailable question cannot be answered or retried");
  activeView = { ...view(), questionId: question.id, questionsEnabled: true };
  questionHandler = async () => { localQuestionReads++; return { reason: "local" }; };
  await signalStatus();
  await waitUntil(() => localQuestionReads > 0, "the question RPC reports its local read failure");
  assert.equal(byText("Отправить ответ"), undefined, "an unavailable question cannot be answered or retried");
  questionHandler = async () => question;
  await signalStatus();
  await waitUntil(() => dom.window.document.querySelector("textarea") !== null, "the same question becomes readable again");
  assert.equal(dom.window.document.querySelector("textarea").value, unavailableDraft,
    "a local question read failure preserves the unsubmitted answer in memory");
  assert.equal(calls.filter(call => call.method === "answer").length, 0);
  await act(async () => { root.unmount(); });

  question = { id: "q-unknown-revoke", revision: 1, attempt_id: "r1:6", deadline_ms: Date.now() + 60_000,
    question: "May the answer be retried after an unknown result?", choices: [{ id: "yes", label: "Yes" }] };
  activeView = { ...view(), questionId: question.id, questionsEnabled: true };
  uiSettings.questionsVerified = true;
  answerRequestCount = 0;
  answerHandler = async () => "unknown";
  root = await render(questionPopup);
  await waitUntil(() => Boolean(byText("Свой ответ")), "the unknown-outcome question is confirmed");
  await act(async () => { byText("Свой ответ").querySelector("input").click(); });
  const unknownAnswer = dom.window.document.querySelector("textarea");
  await act(async () => {
    Object.getOwnPropertyDescriptor(dom.window.HTMLTextAreaElement.prototype, "value").set.call(unknownAnswer, "UNKNOWN_PRIVATE_ANSWER");
    unknownAnswer.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
  });
  await act(async () => { byText("Отправить ответ").click(); await Promise.resolve(); });
  assert.equal(answerRequestCount, 1);
  uiSettings.questionsVerified = false;
  await act(async () => { root.render(h(questionPopup)); await Promise.resolve(); });
  assert.doesNotMatch(dom.window.document.body.textContent, /UNKNOWN_PRIVATE_ANSWER/,
    "revocation hides the answer text without releasing the run/question send lock");
  uiSettings.questionsVerified = true;
  await act(async () => { root.render(h(questionPopup)); await Promise.resolve(); });
  await signalStatus();
  await act(async () => { await Promise.resolve(); });
  assert.equal(byText("Отправить ответ"), undefined, "restoring access does not expose a retry for an unknown answer");
  assert.equal(answerRequestCount, 1, "the same run and question can never send a second answer");
  answerHandler = async () => "accepted";
  await act(async () => { root.unmount(); });

  const priorPrivateAmendmentContext = { threadId: composer.scope.threadId, draft };
  try {
    for (const outcome of ["unknown", "interrupted"]) {
      sessionStorage.clear();
      composer.scope.threadId = `thr_private_amend_${outcome}`;
      activeView = { ...view(), questionId: null };
      draft = { text: "chat draft is separate", mentions: [], attachments: [] };
      directAmendHandler = () => outcome === "interrupted" ? Promise.reject(new Error("synthetic transport interruption")) : "unknown";
      root = await render();
      await waitUntil(() => byText("Дополнить") !== undefined, `${outcome} run details are available`);
      await amendmentSubmitButton();
      const source = dom.window.document.querySelector("select");
      assert.ok(source, "the single details form offers private input");
      await act(async () => {
        source.value = "private";
        source.dispatchEvent(new dom.window.Event("change", { bubbles: true }));
      });
      const privateDraft = `PRIVATE_AMENDMENT_${outcome}`;
      const privateField = dom.window.document.querySelector("textarea");
      await act(async () => {
        Object.getOwnPropertyDescriptor(dom.window.HTMLTextAreaElement.prototype, "value").set.call(privateField, privateDraft);
        privateField.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
      });
      await sendAmendment();
      await waitUntil(() => calls.some(call => call.method === "amend"), `${outcome} sends one private amendment`);
      await waitUntil(() => dom.window.document.querySelector("textarea") !== null, `${outcome} leaves the private amendment form open`);
      assert.equal(dom.window.document.querySelector("textarea").value, privateDraft,
        `${outcome} preserves the private amendment only in the mounted run form`);
      assert.equal(calls.filter(call => call.method === "amend").length, 1);
      if (outcome === "unknown") {
        const runId = activeView.runId;
        activeView = { ...activeView, phase: "unknown", issue: "binding", questionId: null };
        await signalStatus();
        assert.equal(dom.window.document.querySelector("textarea"), null,
          "a confirmed binding loss removes the private amendment from the visible form");
        activeView = { ...view(), runId, phase: "running", issue: null, questionId: null };
        await signalStatus();
        await waitUntil(() => dom.window.document.querySelector("select") !== null, "the same run restores its amendment source selector");
        const restoredSource = dom.window.document.querySelector("select");
        await act(async () => {
          restoredSource.value = "private";
          restoredSource.dispatchEvent(new dom.window.Event("change", { bubbles: true }));
        });
        await waitUntil(() => dom.window.document.querySelector("textarea") !== null, "private input is selected again after binding recovery");
        assert.equal(dom.window.document.querySelector("textarea").value, "",
          "binding loss clears the private amendment even when runId is unchanged");
        await sendAmendment();
        assert.equal(calls.filter(call => call.method === "amend").length, 1,
          "restoring the binding cannot resend the unknown private amendment");
      }
      await act(async () => { root.unmount(); });
      directAmendHandler = () => "unknown";
    }
  } finally {
    sessionStorage.clear();
    composer.scope.threadId = priorPrivateAmendmentContext.threadId;
    draft = priorPrivateAmendmentContext.draft;
  }

  const priorAskBindingContext = { threadId: composer.scope.threadId, draft, askHandler };
  try {
    for (const reason of ["binding", "repo_match"]) {
      sessionStorage.clear();
      composer.scope.threadId = reason === "binding" ? "thr_ask_binding" : "thr_ask_repo_match";
      activeView = { ...view(), questionId: null, questionsEnabled: true };
      draft = { text: "Ask from the chat draft", mentions: [], attachments: [] };
      root = await render();
      await waitUntil(() => byText("Дополнить") !== undefined, `the ask ${reason} case opens run details`);
      await amendmentSubmitButton();
      const source = dom.window.document.querySelector("select");
      await act(async () => {
        source.value = "private";
        source.dispatchEvent(new dom.window.Event("change", { bubbles: true }));
      });
      const privateDraft = `CLEAR_AFTER_ASK_${reason}`;
      const privateField = dom.window.document.querySelector("textarea");
      await act(async () => {
        Object.getOwnPropertyDescriptor(dom.window.HTMLTextAreaElement.prototype, "value").set.call(privateField, privateDraft);
        privateField.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
      });
      const askBefore = askRequestCount;
      askHandler = async () => ({ reason });
      await act(async () => { byText("Спросить").click(); });
      await waitUntil(() => byText("Отправить вопрос") !== undefined, `the neighboring ask ${reason} action is selected`);
      await act(async () => { byText("Отправить вопрос").click(); });
      await waitUntil(() => askRequestCount === askBefore + 1, `the ask RPC returns ${reason}`);
      await signalStatus();
      await act(async () => { byText("Дополнить").click(); });
      await waitUntil(() => dom.window.document.querySelector("select") !== null, `the amendment form returns after ${reason}`);
      const restoredSource = dom.window.document.querySelector("select");
      await act(async () => {
        restoredSource.value = "private";
        restoredSource.dispatchEvent(new dom.window.Event("change", { bubbles: true }));
      });
      await waitUntil(() => dom.window.document.querySelector("textarea") !== null, `private input returns after ${reason}`);
      assert.equal(activeView.runId, view().runId, `status confirms the same run after ${reason}`);
      assert.equal(dom.window.document.querySelector("textarea").value, "",
        `${reason} from Ask clears the neighboring private amendment`);
      assert.equal(calls.filter(call => call.method === "amend").length, 0, `${reason} never submits the amendment`);
      await act(async () => { root.unmount(); });
    }
  } finally {
    sessionStorage.clear();
    askHandler = priorAskBindingContext.askHandler;
    composer.scope.threadId = priorAskBindingContext.threadId;
    draft = priorAskBindingContext.draft;
  }

  question = { id: "q-revoke", revision: 1, attempt_id: "r1:3", deadline_ms: Date.now() + 60_000,
    question: "Does revocation clear the draft?", choices: [{ id: "yes", label: "Yes" }] };
  activeView = { ...view(), questionId: question.id, questionsEnabled: true };
  uiSettings.questionsVerified = true;
  root = await render(questionPopup);
  await act(async () => { await Promise.resolve(); });
  await act(async () => { byText("Свой ответ").querySelector("input").click(); });
  const revokedText = "PRIVATE_CLEAR_ON_REVOKE";
  let revokedField = dom.window.document.querySelector("textarea");
  await act(async () => {
    Object.getOwnPropertyDescriptor(dom.window.HTMLTextAreaElement.prototype, "value").set.call(revokedField, revokedText);
    revokedField.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
  });
  uiSettings.questionsVerified = false;
  activeView = { ...activeView, questionId: null, questionsEnabled: false };
  await act(async () => { root.render(h(questionPopup)); await Promise.resolve(); });
  await signalStatus();
  assert.ok(!dom.window.document.body.textContent.includes(revokedText), "revoking question permission hides private answer text");
  uiSettings.questionsVerified = true;
  activeView = { ...activeView, questionId: question.id, questionsEnabled: true };
  await act(async () => { root.render(h(questionPopup)); await Promise.resolve(); });
  await signalStatus();
  await act(async () => { await Promise.resolve(); });
  await act(async () => { byText("Свой ответ").querySelector("input").click(); });
  assert.equal(dom.window.document.querySelector("textarea").value, "",
    "re-enabling questions does not restore a private answer cleared by revocation");
  await act(async () => { root.unmount(); });

  question = { id: "q-revoke-offline", revision: 1, attempt_id: "r1:4", deadline_ms: Date.now() + 60_000,
    question: "Does local revocation clear the same question?", choices: [{ id: "yes", label: "Yes" }] };
  activeView = { ...view(), questionId: question.id, questionsEnabled: true };
  uiSettings.questionsVerified = true;
  root = await render(questionPopup);
  await act(async () => { await Promise.resolve(); });
  await act(async () => { byText("Свой ответ").querySelector("input").click(); });
  const offlineRevokedText = "PRIVATE_CLEAR_WHILE_STATUS_FAILED";
  const offlineField = dom.window.document.querySelector("textarea");
  await act(async () => {
    Object.getOwnPropertyDescriptor(dom.window.HTMLTextAreaElement.prototype, "value").set.call(offlineField, offlineRevokedText);
    offlineField.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
  });
  let failedStatusReads = 0;
  statusHandler = () => { failedStatusReads++; throw new Error("status unavailable during local revocation"); };
  uiSettings.questionsVerified = false;
  await act(async () => { root.render(h(questionPopup)); await Promise.resolve(); });
  await waitUntil(() => failedStatusReads > 0, "local revocation attempts status confirmation while the request is failing");
  assert.ok(!dom.window.document.body.textContent.includes(offlineRevokedText),
    "local privacy revocation hides the private answer even when status fails");
  assert.equal(activeView.questionId, question.id, "the synthetic run retains the same question identity during revocation");
  uiSettings.questionsVerified = true;
  await act(async () => { root.render(h(questionPopup)); await Promise.resolve(); });
  await waitUntil(() => failedStatusReads > 1, "restoring the setting retries status for the same question");
  statusHandler = () => activeView;
  await signalStatus();
  await waitUntil(() => byText("Свой ответ") !== undefined, "the same question becomes available after status recovery");
  await act(async () => { byText("Свой ответ").querySelector("input").click(); });
  assert.equal(dom.window.document.querySelector("textarea").value, "",
    "the same question has an empty draft after local revocation and status recovery");
  await act(async () => { root.unmount(); });
  statusHandler = undefined;

  question = { id: "q-size", revision: 1, attempt_id: "r1:3", deadline_ms: Date.now() + 60_000,
    question: "Check the JSON byte limit?", choices: [{ id: "all", label: "All whitespace" }] };
  activeView = { ...view(), questionId: question.id };
  root = await render(questionPopup);
  await act(async () => { await Promise.resolve(); });
  await act(async () => { byText("Свой ответ").querySelector("input").click(); });
  const setAnswerText = async value => act(async () => {
    const field = dom.window.document.querySelector("textarea");
    Object.getOwnPropertyDescriptor(dom.window.HTMLTextAreaElement.prototype, "value").set.call(field, value);
    field.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
  });
  await setAnswerText("я".repeat(2043));
  assert.match(dom.window.document.body.textContent, /4097 из 4096 Б в JSON/);
  assert.equal(byText("Отправить ответ").disabled, true, "2043 Cyrillic characters exceed the serialized JSON byte limit");
  await act(async () => { byText("All whitespace").querySelector("input").click(); });
  await act(async () => { byText("Свой ответ").querySelector("input").click(); });
  assert.equal(dom.window.document.querySelector("textarea").value, "я".repeat(2043),
    "switching answer variants preserves the private text");
  await setAnswerText("я".repeat(2042));
  assert.equal(byText("Отправить ответ").disabled, false, "2042 characters fit the serialized JSON byte limit");
  await act(async () => { byText("Отправить ответ").click(); });
  assert.deepEqual(calls.find(call => call.method === "answer")?.input.response, { text: "я".repeat(2042) });
  await act(async () => { root.unmount(); });

  question = { id: "q1", revision: 1, attempt_id: "r1:1", deadline_ms: Date.now() - 1000,
    question: "Too late?", choices: [{ id: "spaces", label: "Spaces only" }] };
  activeView = { ...view(), questionId: "q1" };
  root = await render(questionPopup);
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
  assert.match(dom.window.document.body.textContent, /Срок ответа истёк/);
  assert.equal(calls.filter(call => call.method === "answer").length, 0, "an expired question is never answered");
  assert.equal(dom.window.document.querySelector("textarea"), null);
  await act(async () => { root.unmount(); });
  sessionStorage.clear();
  for (const providerId of ["codex", "claude-code", "acp-omp", "other", "pi"]) {
    composer.selection.providerId = providerId;
    activeView = { ...view(), questionId: null };
    const supported = providerId !== "other";
    assert.equal(flowCommand.isAvailable({ composer }), supported);
    root = await render(banner);
    assert.equal(Boolean(dom.window.document.querySelector('[aria-label="Прогресс Flow"]')), supported);
    assert.equal(calls.some(call => call.method === "status"), supported);
    await act(async () => { root.unmount(); });
  }
  const savedDraft = draft;
  const onceLabel = "Только патч для этого запуска";
  const applyLabel = "Запустить и применить";
  const patchLabel = "Запустить без применения";
  const describedBy = node => (node.getAttribute("aria-describedby") ?? "").trim().split(/\s+/)
    .map(id => dom.window.document.getElementById(id));
  function closedMode(source, mode) {
    const heading = visibleNodes("section > h2", popupElement).find(node => node.textContent === "Подготовка Flow");
    const details = heading?.nextElementSibling;
    assert.ok(details?.matches("details:not([hidden]):not([open])"), "the mode starts collapsed immediately after the heading");
    // The first summary stays visible even when its own details is closed.
    const title = details.querySelector(":scope > summary:first-child");
    assert.ok(title?.id && !title.hidden && title.classList.contains("focus-visible:outline"));
    title.focus();
    assert.equal(dom.window.document.activeElement, title);
    assert.notEqual(title.getAttribute("role"), "status");
    assert.equal(title.textContent, `Режим · ${source} · ${mode}`);
    assert.doesNotMatch(visibleText(popupElement), /result\.patch|изменит файлы проекта|без изменения файлов проекта|незакоммичен/iu);
    assert.ok(!visibleNodes("label", popupElement).includes(byText(onceLabel)));
    return title;
  }
  function launchButton(method, label, title) {
    const buttons = visibleNodes("button", popupElement).filter(node => node.textContent.startsWith("Запустить"));
    assert.deepEqual(buttons.map(node => node.textContent), [label]);
    const hints = describedBy(buttons[0]);
    assert.equal(hints.length, method === "submit" ? 2 : 1);
    assert.ok(hints.includes(title), "launch describes the visible mode summary");
    if (method === "submit") assert.match(hints.find(node => node !== title)?.textContent, /весь черновик чата/iu);
    return buttons[0];
  }
  async function checkGlobalMode(source) {
    const title = closedMode(source, "Только патч");
    await act(async () => { title.click(); });
    const details = title.parentElement;
    assert.equal(details.querySelector("input"), null);
    assert.equal(byText(onceLabel), undefined, "a global patch-only setting cannot be overridden in the popup");
    assert.match(visibleText(details), /Только патч.*настройк.*result\.patch.*без изменения файлов проекта/iu);
    assert.doesNotMatch(popupElement.textContent, /изменит файлы проекта/iu);
    await act(async () => { title.click(); });
    return title;
  }
  async function proposePaths(label = "Предложить пути") {
    const propose = byText(label);
    const manual = propose.closest("details");
    if (!manual.open) await act(async () => { manual.querySelector("summary").click(); });
    assert.ok(visibleNodes("button:enabled", popupElement).includes(propose));
    await act(async () => { propose.click(); });
  }
  draft = { text: " ", mentions: [], attachments: [] };
  activeView = null;
  root = await render();
  assert.match(visibleText(popupElement), /Добавьте .*черновик чата/iu);
  const headMode = closedMode("Git HEAD", "С применением");
  assert.equal(byText("Только документация"), undefined);
  assert.ok(visibleNodes("button:enabled", popupElement).includes(byText("К черновику")));
  assert.equal(byText("Запустить"), undefined, "an empty draft offers guidance without a submit action");
  assert.ok(!calls.some(call => ["prepare", "start", "submit"].includes(call.method)));
  assert.equal(byText("Предложить пути").closest("details").open, false);
  await proposePaths();
  await act(async () => { byText("Подтверждаю").querySelector("input").click(); });
  assert.equal(launchButton("start", "Запустить с применением", headMode).disabled, false);
  uiSettings.patchOnly = true;
  inspectionOptions = { patchOnly: true };
  await act(async () => { root.render(h(popup)); });
  const forcedHeadMode = await checkGlobalMode("Git HEAD");
  assert.equal(byText("Подтверждаю"), undefined, "a changed setting invalidates the prepared confirmation");
  assert.equal(byText("Запустить с применением"), undefined);
  assert.ok(!calls.some(call => call.method === "start"));
  await proposePaths("Предложить пути заново");
  assert.equal(launchButton("start", patchLabel, forcedHeadMode).disabled, true);
  await act(async () => { byText("Подтверждаю").querySelector("input").click(); });
  await act(async () => { byText(patchLabel).click(); });
  const starts = calls.filter(call => call.method === "start" || call.method === "submit");
  assert.deepEqual(starts.map(call => call.method), ["start"]);
  assert.equal(starts[0].input.patchOnly, true);
  assert.equal(starts[0].input.patchOnce, undefined);
  assert.equal(starts[0].input.docs, undefined);
  await act(async () => { root.unmount(); });
  delete uiSettings.patchOnly;
  const previousSubmit = submitHandler;
  submitHandler = () => { throw new RpcError("invalid_input"); };
  for (const [method, workingTree] of patchOnceCases) {
    if (method === "submit") draft = savedDraft;
    uiSettings.workingTree = workingTree;
    inspectionOptions = workingTree ? { workingTree } : undefined;
    root = await render();
    const source = workingTree ? "Папка" : "Git HEAD";
    const title = closedMode(source, "С применением");
    await act(async () => { title.click(); });
    const details = title.parentElement;
    assert.match(visibleText(details), workingTree ? /незакоммиченные изменения/iu : /Git HEAD/);
    const once = byText(onceLabel).querySelector("input");
    assert.ok(visibleNodes('input[type="checkbox"]:enabled', details).includes(once));
    assert.equal(once.checked, false);
    const [writeHint] = describedBy(once);
    assert.ok(visibleNodes('[role="status"]', details).includes(writeHint));
    assert.match(writeHint.textContent, /изменит файлы проекта.*result\.patch/iu);
    if (method === "start") {
      await proposePaths();
      await act(async () => { byText("Подтверждаю").querySelector("input").click(); });
    } else launchButton(method, applyLabel, title);
    await act(async () => { once.click(); });
    assert.match(writeHint.textContent, /result\.patch.*без изменения файлов проекта/iu);
    assert.doesNotMatch(dom.window.document.body.textContent, /изменит файлы проекта/iu);
    if (method === "start") {
      assert.equal(byText(patchLabel).disabled, true, "the mode change clears confirmation");
      await act(async () => { byText("Подтверждаю").querySelector("input").click(); });
      assert.equal(calls.filter(call => call.method === "prepare").length, 1, "the checked paths stay prepared");
    }
    await act(async () => { title.click(); });
    closedMode(source, "Только патч");
    await act(async () => { title.click(); });
    assert.ok(visibleNodes("input:checked", details).includes(once), "the one-time choice survives reopening");
    await act(async () => { title.click(); });
    assert.equal(details.open, false);
    const launch = launchButton(method, patchLabel, title);
    assert.equal(launch.disabled, false, "closing the mode keeps the confirmed choice");
    await act(async () => { launch.click(); });
    const sent = calls.filter(call => call.method === "start" || call.method === "submit");
    assert.equal(sent.length, 1, "refusal cannot trigger a fallback with write access");
    assert.equal(sent[0].method, method);
    assert.equal(sent[0].input.patchOnce, true);
    assert.equal(sent[0].input.patchOnly, undefined);
    assert.equal(sent[0].input.workingTree, workingTree || undefined);
    assert.equal(sent[0].input.docs, undefined);
    await act(async () => { root.unmount(); });
  }
  for (const mode of [{}, { patchOnce: true }, { workingTree: true, patchOnly: true }]) {
    const source = mode.workingTree ? "Папка" : "Git HEAD";
    const initial = mode.patchOnly ? "Только патч" : "С применением";
    const patch = mode.patchOnly || mode.patchOnce;
    inspectionOptions = { workingTree: mode.workingTree, patchOnly: mode.patchOnly };
    Object.assign(uiSettings, inspectionOptions);
    draft = { text: "Опиши slug.py в README.md", mentions: [], attachments: [] };
    activeView = null;
    root = await render();
    const title = closedMode(source, initial);
    await act(async () => { title.click(); });
    const docs = byText("Только документация");
    assert.ok(visibleNodes("button:enabled", title.parentElement).includes(docs));
    assert.equal(docs.getAttribute("aria-pressed"), "false");
    if (mode.patchOnce) await act(async () => { byText(onceLabel).querySelector("input").click(); });
    await act(async () => { docs.click(); });
    assert.equal(docs.getAttribute("aria-pressed"), "true");
    assert.match(visibleText(title.parentElement), /исходниками.*\.md и \.mdx/);
    assert.equal(byText("Предложить пути"), undefined);
    await act(async () => { title.click(); });
    const launch = () => launchButton("submit", patch ? patchLabel : applyLabel,
      closedMode(source, `Документация · ${patch ? "Только патч" : "С применением"}`));
    if (mode.patchOnce) {
      const original = draft;
      submitHandler = input => {
        activeView = { ...view(), runId: input.requestId, phase: "input_error", issue: "input", exitCode: 3,
          active: 0, questionId: null, steps: [] };
        return "submitted";
      };
      await act(async () => { launch().click(); });
      await signalStatus();
      assert.equal(draft, original);
      assert.equal(byText("Только документация").getAttribute("aria-pressed"), "true");
      assert.equal(byText(onceLabel).querySelector("input").checked, true);
    }
    submitHandler = input => {
      draft = savedDraft;
      activeView = { ...view(), runId: input.requestId, phase: "stopped", exitCode: 2, active: 0, questionId: null,
        steps: [{ ...view().steps[0], state: "ok" }] };
      return "submitted";
    };
    await act(async () => { launch().click(); });
    await signalStatus();
    const sent = calls.filter(call => ["prepare", "start", "submit"].includes(call.method));
    assert.deepEqual(sent.map(call => call.method), mode.patchOnce ? ["submit", "submit"] : ["submit"]);
    for (const { input } of sent) {
      assert.equal(input.docs, true);
      for (const key of ["workingTree", "patchOnly", "patchOnce"]) assert.equal(input[key], mode[key]);
    }
    assert.equal(draft, savedDraft);
    assert.equal(byText("Только документация").getAttribute("aria-pressed"), "false");
    const next = launchButton("submit", mode.patchOnly ? patchLabel : applyLabel, closedMode(source, initial));
    submitHandler = () => ({ state: "not_sent", reason: "binary" });
    await act(async () => { next.click(); });
    assert.equal(submissions.at(-1).text, savedDraft.text);
    assert.equal(submissions.at(-1).docs, undefined);
    await act(async () => { root.unmount(); });
  }
  delete uiSettings.workingTree;
  delete uiSettings.patchOnly;
  inspectionOptions = undefined;
  activeView = null;
  draft = savedDraft;
  submitHandler = () => ({ state: "not_sent", reason: "binary" });
  root = await render();
  await act(async () => { byText(applyLabel).click(); });
  assert.match(visibleText(popupElement), /настройках Flow.*абсолютный путь.*sdlc/iu);
  assert.equal(draft, savedDraft, "the first launch keeps the draft until sdlc is configured");
  await act(async () => { root.unmount(); });
  submitHandler = previousSubmit;
  inspectionOptions = { workingTree: true };
  composer.isSubmittingBlocked = true;
  root = await render();
  const blockedStart = launchButton("submit", applyLabel, closedMode("Папка", "С применением"));
  assert.equal(blockedStart.disabled, true);
  assert.ok(describedBy(blockedStart).some(node => /BB.*отправк/iu.test(node.textContent)));
  assert.match(dom.window.document.body.textContent, /незакоммиченные изменения/iu);
  assert.doesNotMatch(dom.window.document.body.textContent, /Git HEAD|Ручная подготовка|Предложить пути/);
  await act(async () => { blockedStart.click(); root.unmount(); });
  assert.equal(calls.some(call => call.method === "submit"), false);
  composer.isSubmittingBlocked = false;
  inspectionOptions = { sentinelOnly: true };
  activeView = { ...view(), questionId: null };
  root = await render();
  assert.equal(byText("Отправить синтетическое уточнение").closest("details").open, false);
  assert.equal(calls.some(call => call.method === "amend"), false);
  await act(async () => { root.unmount(); });
  inspectionOptions = undefined;
  activeView = null;
  root = createRoot(dom.window.document.getElementById("root"));
  await act(async () => { root.render(h(banner)); });
  await act(async () => { await Promise.resolve(); });
  assert.equal(calls.filter(c => c.method === "submit").length, 0, "ordinary composition never starts Flow");
  assert.ok(!byText("В Flow") && !byText("Запустить"), "ordinary sending uses the agent skill, not a second send button");
  assert.ok(![...dom.window.document.querySelectorAll("summary")].some(node => node.textContent.includes("Детали Flow")),
    "an ordinary draft does not expose Flow details");
  await act(async () => { root.unmount(); });

  composer.selection.providerId = "codex";
  uiSettings.workingTree = true;
  uiSettings.patchOnly = true;
  inspectionOptions = { workingTree: true, patchOnly: true };
  await act(async () => { await flowCommand.run({ composer }); });
  assert.equal(openedPopup, "flow", "the explicit command opens the manual Flow popup");
  root = await render();
  assert.equal(calls.filter(c => c.method === "submit").length, 0, "opening the manual popup does not submit the draft");
  assert.match(visibleText(popupElement), /весь черновик чата.*Вложений: 1/iu);
  const forcedTreeMode = await checkGlobalMode("Папка");
  const before = draft;
  const diagnosticBox = [...dom.window.document.querySelectorAll("label")]
    .find(label => label.textContent.includes("Диагностический запуск")).querySelector("input");
  assert.equal(diagnosticBox.checked, false);
  assert.equal(diagnosticBox.closest("details").open, false);
  await act(async () => { diagnosticBox.closest("details").querySelector("summary").click(); });
  await act(async () => { diagnosticBox.click(); });
  const direct = launchButton("submit", patchLabel, forcedTreeMode);
  await act(async () => { direct.click(); });
  const submitted = calls.filter(c => c.method === "submit");
  assert.equal(submitted.length, 1);
  assert.deepEqual(submitted[0].input.attachments, [{ path: "note", name: "note.txt" }]);
  assert.equal(submitted[0].input.text, before.text);
  assert.equal(submitted[0].input.diagnostic, true);
  assert.equal(submitted[0].input.workingTree, true, "the popup confirms the inspected working tree mode");
  assert.equal(submitted[0].input.patchOnly, true, "the popup confirms patch-only independently of the source");
  assert.equal(submitted[0].input.patchOnce, undefined);
  assert.ok(draft === before, "unknown submission preserves the complete draft");
  assert.match(dom.window.document.body.textContent, /не подтверждён/);
  assert.ok(byText("Проверить отправку"));
  assert.ok(!byText("Запустить") || byText("Запустить").disabled);
  await act(async () => { direct.click(); });
  const beforeCheck = calls.length;
  await act(async () => { byText("Проверить отправку").click(); });
  assert.ok(calls.slice(beforeCheck).some(call => call.method === "status" && call.input.requestId === submitted[0].input.requestId));
  assert.equal(calls.some(call => call.method === "start"), false);
  assert.equal(calls.filter(c => c.method === "submit").length, 1, "unknown is not retried");
  assert.ok(draft === before, "a blocked retry preserves the complete draft");
  await act(async () => { root.unmount(); });
  composer.selection.providerId = "pi";
  delete uiSettings.workingTree;
  delete uiSettings.patchOnly;
  inspectionOptions = undefined;
  const bannerRoot = createRoot(dom.window.document.getElementById("banner"));
  async function refreshStatus() {
    await act(async () => {
      for (const listener of [...realtimeListeners]) listener({ threadId: composer.scope.threadId });
      await Promise.resolve();
    });
  }
  sessionStorage.clear();
  composer.scope.threadId = "thr_ask_persist";
  draft = { text: "ASK_PERSIST_DRAFT", mentions: [], attachments: [] };
  activeView = { ...view(), questionId: null, questionsEnabled: true };
  await act(async () => { bannerRoot.render(h(banner)); });
  await refreshStatus();
  let resolveAsk;
  askHandler = () => new Promise(resolve => { resolveAsk = resolve; });
  askRequestCount = 0;
  await act(async () => { await flowCommand.run({ composer }); });
  root = await render();
  await act(async () => { byText("Спросить").click(); });
  assert.ok(byText("Отправить вопрос"), "the run details expose the ask action");
  await act(async () => { byText("Отправить вопрос").click(); await Promise.resolve(); });
  assert.equal(openedPopup, "flow-ask");
  assert.equal(askRequestCount, 1);
  await act(async () => { root.unmount(); });
  assert.ok(byText("Готовим ответ"), "the active card keeps the pending ask available after the flow window closes");
  await act(async () => { resolveAsk({ id: "ask-persist", answer: "Ответ сохранён в памяти" }); await Promise.resolve(); });
  await waitUntil(() => Boolean(byText("Открыть ответ")), "the card exposes the completed private answer");
  root = await render(askPopup);
  assert.match(dom.window.document.getElementById("root").textContent, /Ответ сохранён в памяти/);
  await act(async () => { root.unmount(); });
  await act(async () => { byText("Открыть ответ").click(); });
  assert.equal(openedPopup, "flow-ask", "the card reopens the existing ask result");
  root = await render(askPopup);
  assert.match(dom.window.document.getElementById("root").textContent, /Ответ сохранён в памяти/);
  assert.equal(askRequestCount, 1, "closing and reopening the answer never resends the ask");
  await act(async () => { root.unmount(); });
  askHandler = async () => ({ id: "ask-test", answer: "Сводка по текущему запуску" });

  activeView = { ...view(), phase: "ready", exitCode: 0, questionId: null, questionsEnabled: true,
    report: { changedFiles: 1, passedChecks: 1, inputs: 1 } };
  statusHandler = undefined;
  await refreshStatus();
  assert.equal(activeView.phase, "ready", "the completed run has a current, confirmed status before reopening Ask");
  let resolveDelayedAskStatus;
  statusHandler = () => new Promise(resolve => { resolveDelayedAskStatus = resolve; });
  root = await render(askPopup);
  await waitUntil(() => typeof resolveDelayedAskStatus === "function", "mounting Ask requests a fresh delayed status");
  assert.equal(calls.filter(call => call.method === "status").length, 1,
    "reopening Ask starts exactly one new status request");
  assert.match(dom.window.document.getElementById("root").textContent, /Проверяем доступ к ответу/,
    "a reopened Ask hides its cached answer while ready-run status is pending");
  assert.doesNotMatch(dom.window.document.getElementById("root").textContent, /Ответ сохранён в памяти/);
  const bindingView = { ...activeView, phase: "unknown", issue: "binding", polling: false, questionId: null };
  await act(async () => { resolveDelayedAskStatus(bindingView); await Promise.resolve(); });
  activeView = { ...activeView, issue: null, phase: "ready" };
  statusHandler = () => activeView;
  await refreshStatus();
  await waitUntil(() => byText("Открыть ответ") === undefined, "binding confirmation clears the cached answer on the same run");
  assert.doesNotMatch(dom.window.document.getElementById("root").textContent, /Ответ сохранён в памяти/);
  assert.equal(askRequestCount, 1, "status confirmation never resends the completed Ask");
  await act(async () => { root.unmount(); });
  statusHandler = undefined;

  const priorLateAskContext = { threadId: composer.scope.threadId, draft, askHandler, statusHandler };
  try {
    sessionStorage.clear();
    composer.scope.threadId = "thr_late_refused_binding";
    activeView = { ...view(), questionId: null, questionsEnabled: true };
    draft = { text: "Ask from the chat draft", mentions: [], attachments: [] };
    let resolveLateRefusal;
    askHandler = () => new Promise(resolve => { resolveLateRefusal = resolve; });
    root = await render();
    await waitUntil(() => byText("Спросить") !== undefined, "the late refusal case opens run details");
    await act(async () => { byText("Спросить").click(); });
    await waitUntil(() => byText("Отправить вопрос") !== undefined, "the late refusal case selects Ask");
    await act(async () => { byText("Отправить вопрос").click(); });
    await waitUntil(() => typeof resolveLateRefusal === "function", "the first Ask remains pending");
    activeView = { ...activeView, phase: "unknown", issue: "binding", questionId: null };
    statusHandler = () => activeView;
    await signalStatus();
    await act(async () => { resolveLateRefusal("refused"); await Promise.resolve(); });
    activeView = { ...view(), runId: "00000000-0000-0000-0000-000000000001", phase: "running", issue: null,
      questionId: null, questionsEnabled: true };
    await signalStatus();
    await act(async () => { byText("Спросить").click(); });
    const retryAsk = byText("Отправить вопрос");
    assert.ok(retryAsk && !retryAsk.disabled, "a late refused result releases its own Ask lock after binding recovery");
    const askCountBeforeRetry = askRequestCount;
    askHandler = async () => ({ id: "ask-after-late-refusal", answer: "New request accepted" });
    await act(async () => { retryAsk.click(); });
    await waitUntil(() => askRequestCount === askCountBeforeRetry + 1, "the recovered same run can send a new Ask");
    await act(async () => { root.unmount(); });
  } finally {
    sessionStorage.clear();
    composer.scope.threadId = priorLateAskContext.threadId;
    draft = priorLateAskContext.draft;
    askHandler = priorLateAskContext.askHandler;
    statusHandler = priorLateAskContext.statusHandler;
  }

  for (const [index, revision] of ["same-content", "new-text", "new-mention", "new-image"].entries()) {
    const newerDraft = revision !== "same-content";
    sessionStorage.clear();
    composer.scope.threadId = ["thr_3456789abc", "thr_456789abcd", "thr_56789abcde", "thr_6789abcdef"][index];
    activeView = null;
    await act(async () => { bannerRoot.render(h(banner)); });
    await refreshStatus();
    draft = { text: "SENT_DRAFT", mentions: [], attachments: [{ type: "localImage", path: "pixel", name: "sent.png" }] };
    const sentDraft = draft;
    const beforeCount = submissions.length;
    submitHandler = input => {
      activeView = { ...view(), runId: input.requestId, phase: "starting", questionId: null, active: 0, steps: [] };
      return "submitted";
    };
    await act(async () => { await flowCommand.run({ composer }); });
    root = await render();
    await act(async () => { byText(applyLabel).click(); });
    assert.equal(submissions.length, beforeCount + 1);
    assert.equal(submissions.at(-1).patchOnly, undefined);
    assert.equal(submissions.at(-1).patchOnce, undefined);
    const sentId = submissions.at(-1).requestId;
    assert.ok(draft === sentDraft, "accepting dispatch alone does not clear an unconfirmed draft");
    await act(async () => { root.unmount(); });
    await refreshStatus();
    assert.ok(draft === sentDraft, "closing the popup before confirmation preserves the draft");
    await act(async () => { await flowCommand.run({ composer }); });
    root = await render();
    const retry = byText("Запустить");
    if (retry) await act(async () => { retry.click(); });
    assert.equal(submissions.length, beforeCount + 1, "reopening before confirmation cannot submit again");
    await act(async () => { root.unmount(); });
    const replacement = structuredClone(sentDraft);
    if (revision === "new-text") replacement.text = "NEWER_DRAFT";
    if (revision === "new-mention") replacement.mentions = [{ start: 0, end: 4, resource: { kind: "attachment", label: "note", path: "note" } }];
    if (revision === "new-image") replacement.attachments = [{ type: "localImage", path: "new-pixel", name: "newer.png" }];
    assert.ok(replacement !== sentDraft, "BB may replace the snapshot reference without an edit");
    if (!newerDraft) assert.deepEqual(replacement, sentDraft);
    draft = replacement;
    activeView = { ...view(), runId: sentId, phase: "unknown", questionId: null };
    await refreshStatus();
    assert.ok(draft === replacement, "unknown preserves a copied draft and every newer revision");
    activeView = { ...view(), runId: sentId, phase: "ready", exitCode: 0, questionId: null,
      steps: [{ ...view().steps[0], state: "ok" }] };
    await refreshStatus();
    if (newerDraft) assert.ok(draft === replacement, `confirmation preserves ${revision} without erasing any field`);
    else assert.deepEqual(draft, { text: "", mentions: [], attachments: [] }, "the mounted banner clears the confirmed unchanged PNG draft even when BB replaced its reference");
    await act(async () => { await flowCommand.run({ composer }); });
    root = await render();
    assert.equal(submissions.length, beforeCount + 1, "confirmation and reopening do not resend the original draft");
    if (!newerDraft) assert.ok(!byText("В Flow") && !byText("Запустить"), "the already-sent draft is no longer available for resending");
    await act(async () => { root.unmount(); });
  }
  const priorStartRaceContext = { threadId: composer.scope.threadId, draft, submitHandler, statusHandler };
  try {
    sessionStorage.clear();
    composer.scope.threadId = "thr_start_status_race";
    activeView = null;
    draft = { text: "SAME_START_NOTE", mentions: [], attachments: [{ type: "localFile", path: "same", name: "same.txt" }] };
    await act(async () => { bannerRoot.render(h(banner)); });
    await refreshStatus();
    submitHandler = input => {
      activeView = { ...view(), runId: input.requestId, phase: "starting", questionId: null, active: 0, steps: [] };
      return "submitted";
    };
    await act(async () => { await flowCommand.run({ composer }); });
    root = await render();
    await act(async () => { byText(applyLabel).click(); });
    await waitUntil(() => Boolean(byText("Проверить отправку")), "start A exposes its manual status check");
    const requestA = submissions.at(-1).requestId;
    const runA = { ...view(), runId: requestA, phase: "ready", exitCode: 0, questionId: null,
      steps: [{ ...view().steps[0], state: "ok" }], report: { changedFiles: 1, passedChecks: 1, inputs: 1 } };
    let resolveStatusA;
    let resolveStatusB;
    let statusReads = 0;
    statusHandler = input => {
      statusReads++;
      if (input.requestId) {
        assert.equal(input.requestId, requestA, "the manual check requests status by start A's ID");
        return new Promise(resolve => { resolveStatusA = resolve; });
      }
      return new Promise(resolve => { resolveStatusB = resolve; });
    };
    await act(async () => { byText("Проверить отправку").click(); });
    await waitUntil(() => typeof resolveStatusA === "function", "the manual status for A is delayed");
    const draftA = draft;
    activeView = { ...view(), runId: "00000000-0000-0000-0000-000000000099", phase: "running", questionId: null };
    draft = structuredClone(draftA);
    const draftB = draft;
    assert.notEqual(draftB, draftA);
    assert.deepEqual(draftB, draftA, "B owns a new but identical draft while A's status is pending");
    await refreshStatus();
    assert.equal(statusReads, 1, "the signal for B queues behind A's unresolved manual status");
    await act(async () => { resolveStatusA(runA); await Promise.resolve(); });
    await waitUntil(() => typeof resolveStatusB === "function", "the queued status for B starts after A resolves");
    await waitUntil(() => dom.window.document.getElementById("root").textContent.includes("Flow · Патч готов"),
      "the manual check receives A's ready status with steps");
    assert.ok(draft === draftB, "A's delayed ready status cannot clear B's identical draft before B is confirmed");
    statusHandler = () => activeView;
    await act(async () => { resolveStatusB(activeView); await Promise.resolve(); });
    await refreshStatus();
    assert.ok(draft === draftB, "confirming B still preserves its unsubmitted draft");
    await act(async () => { root.unmount(); });
  } finally {
    sessionStorage.clear();
    statusHandler = priorStartRaceContext.statusHandler;
    submitHandler = priorStartRaceContext.submitHandler;
    composer.scope.threadId = priorStartRaceContext.threadId;
    draft = priorStartRaceContext.draft;
  }
  for (const route of ["direct", "status", "manual"]) {
    sessionStorage.clear();
    composer.scope.threadId = `thr_amend_${route}`;
    activeView = { ...view(), questionId: null };
    draft = { text: "AMENDMENT", mentions: [], attachments: [{ type: "localFile", path: "note", name: "note.txt" }] };
    let resolveAmendment;
    amendmentHandler = () => new Promise(resolve => { resolveAmendment = resolve; });
    await act(async () => { await flowCommand.run({ composer }); });
    root = await render();
    const count = () => calls.filter(call => call.method === "amendBundle").length;
    await sendAmendment();
    const sent = calls.find(call => call.method === "amendBundle").input;
    const replacement = { ...draft, text: "NEW_TEXT", attachments: [{ type: "localFile", path: "replacement", name: "new.txt" }] };
    draft = replacement;
    await act(async () => { resolveAmendment(route === "direct" ? "queued" : "unknown"); });
    assert.ok(draft === replacement, `${route} receipt preserves new text and replacement attachment`);
    if (route !== "direct") {
      await sendAmendment();
      assert.equal(count(), 1, "unknown outcome holds the lock without resending");
      if (route === "status") {
        activeView = { ...activeView, receipt: "duplicate", receiptRequestId: sent.requestId };
        await refreshStatus();
      } else {
        receiptHandler = input => { assert.equal(input.requestId, sent.requestId); return "queued"; };
        await act(async () => { byText("Проверить отправку").click(); });
      }
      assert.ok(draft === replacement, `${route} confirmation never erases a newer draft`);
    }
    assert.equal(count(), 1, "receipt settlement does not resend");
    assert.equal((await amendmentSubmitButton()).disabled, false, `${route} confirmation releases only its lock`);
    amendmentHandler = () => "unknown";
    await sendAmendment();
    const next = calls.filter(call => call.method === "amendBundle").at(-1).input;
    assert.notEqual(next.requestId, sent.requestId);
    activeView = { ...activeView, receipt: "queued", receiptRequestId: sent.requestId };
    await refreshStatus();
    assert.equal((await amendmentSubmitButton()).disabled, true, "old status receipt cannot release a newer request lock");
    assert.equal(count(), 2);
    await act(async () => { root.unmount(); });
  }
  const amendmentRaces = [];
  for (const statusCase of ["running", "repo_scan", "delayed_repo_scan"]) {
    sessionStorage.clear();
    composer.scope.threadId = `thr_amend_stale_${statusCase}`;
    activeView = { ...view(), questionId: null };
    draft = { text: "SAME_NOTE", mentions: [{ start: 0, end: 4, resource: { kind: "attachment", label: "note", path: "note" } }],
      attachments: [{ type: "localFile", path: "note", name: "note.txt" }] };
    const oldRunDraft = draft;
    let resolveOldAmendment;
    amendmentHandler = () => new Promise(resolve => { resolveOldAmendment = resolve; });
    await act(async () => { await flowCommand.run({ composer }); });
    root = await render();
    await sendAmendment();
    activeView = statusCase === "repo_scan"
      ? { ...activeView, runId: "00000000-0000-0000-0000-000000000098", phase: "unknown", issue: "repo_scan", polling: true, questionId: null }
      : { ...activeView, runId: "00000000-0000-0000-0000-000000000098" };
    if (statusCase === "delayed_repo_scan") {
      activeView = { ...activeView, phase: "unknown", issue: "repo_scan", polling: true, questionId: null };
    }
    draft = structuredClone(oldRunDraft);
    assert.notEqual(draft, oldRunDraft);
    assert.deepEqual(draft, oldRunDraft, "the next run may have an identical draft without owning the old request");
    const newRunDraft = draft;
    if (statusCase !== "running") {
      assert.equal(activeView.phase, "unknown");
      assert.equal(activeView.issue, "repo_scan");
      assert.equal(activeView.polling, true);
      assert.equal(activeView.runId, "00000000-0000-0000-0000-000000000098");
    }
    let resolveStatusB;
    if (statusCase === "delayed_repo_scan") statusHandler = () => new Promise(resolve => { resolveStatusB = resolve; });
    await refreshStatus();
    if (statusCase === "delayed_repo_scan") {
      await waitUntil(() => typeof resolveStatusB === "function", "the B status request remains delayed");
    }
    await act(async () => { resolveOldAmendment("queued"); });
    try {
      assert.ok(draft === newRunDraft, `${statusCase}: late queued from run A cannot clear the identical draft owned by run B`);
      assert.ok(!dom.window.document.getElementById("root").textContent.includes("Уточнение принято в очередь"),
        `${statusCase}: late receipt from A cannot overwrite run B status`);
    } catch (error) { amendmentRaces.push(error); }
    if (statusCase === "delayed_repo_scan") {
      statusHandler = () => activeView;
      await act(async () => { resolveStatusB(activeView); await Promise.resolve(); });
      await refreshStatus();
      statusHandler = undefined;
      assert.ok(draft === newRunDraft, "confirming repo_scan for B still preserves its identical draft");
    }
    await act(async () => { root.unmount(); });
  }
  for (const route of ["direct", "manual", "not_sent"]) {
    sessionStorage.clear();
    composer.scope.threadId = `thr_reopen_${route}`;
    activeView = { ...view(), questionId: null };
    draft = { text: "REOPEN_NOTE", mentions: [], attachments: route === "not_sent"
      ? [{ type: "localFile", path: "missing", name: "missing.txt" }] : [] };
    let resolveReceipt;
    amendmentHandler = () => route !== "manual" ? new Promise(resolve => { resolveReceipt = resolve; }) : "unknown";
    receiptHandler = () => new Promise(resolve => { resolveReceipt = resolve; });
    await act(async () => { await flowCommand.run({ composer }); });
    root = await render();
    await sendAmendment();
    const requestId = calls.find(call => call.method === "amendBundle").input.requestId;
    if (route === "manual") await act(async () => { byText("Проверить отправку").click(); });
    await act(async () => { root.unmount(); });
    root = await render();
    assert.equal((await amendmentSubmitButton()).disabled, true, "reopened form restores the pending request lock");
    draft = { text: "NEXT_PACKAGE", mentions: [], attachments: [] };
    await refreshStatus();
    const keptDraft = draft;
    await act(async () => { resolveReceipt(route === "not_sent" ? { state: "not_sent", reason: "attachment_missing", fileIndex: 0 } : "queued"); });
    if (route !== "not_sent") activeView = { ...activeView, receipt: "queued", receiptRequestId: requestId };
    await refreshStatus();
    try {
      assert.ok(draft === keptDraft, `${route}: settlement preserves the corrected draft`);
      assert.equal((await amendmentSubmitButton()).disabled, false,
        route === "not_sent" ? "not_sent before reservation unlocks the reopened form without a receipt ID in status"
          : `${route}: matching queued unlocks the reopened form even when its old instance removed the storage key`);
      amendmentHandler = () => "unknown";
      await sendAmendment();
      const next = calls.filter(call => call.method === "amendBundle");
      assert.equal(next.length, 1, "only the new package is sent after reopening; status never resends the old one");
      assert.notEqual(next[0].input.requestId, requestId);
    } catch (error) { amendmentRaces.push(error); }
    await act(async () => { root.unmount(); });
  }
  sessionStorage.clear();
  composer.scope.threadId = "thr_two_subscribers";
  activeView = { ...view(), questionId: null };
  draft = { text: "SAME_SUBSCRIBER_NOTE", mentions: [], attachments: [] };
  const subscriberDraft = structuredClone(draft);
  await act(async () => { bannerRoot.render(h(banner)); });
  amendmentHandler = () => "unknown";
  root = await render();
  await sendAmendment();
  const subscriberRequest = calls.find(call => call.method === "amendBundle").input.requestId;
  const oldStatus = { ...activeView, receipt: "queued", receiptRequestId: subscriberRequest };
  activeView = { ...activeView, runId: "00000000-0000-0000-0000-000000000097" };
  let resolveBannerStatus;
  let statusReads = 0;
  statusHandler = () => ++statusReads === 1 ? new Promise(resolve => { resolveBannerStatus = resolve; }) : activeView;
  await refreshStatus();
  assert.equal(statusReads, 1, "simultaneous banner and popup share one in-flight status request for the full binding");
  await refreshStatus();
  assert.equal(statusReads, 1, "a second change queues behind the in-flight status request");
  draft = structuredClone(subscriberDraft);
  const subscriberCopy = draft;
  await act(async () => { resolveBannerStatus(oldStatus); });
  await waitUntil(() => statusReads === 2, "the queued change reads status B after status A settles");
  assert.equal(statusReads, 2);
  statusHandler = undefined;
  try {
    assert.ok(draft === subscriberCopy, "delayed banner status A cannot clear an identical draft after popup observes B");
  } catch (error) { amendmentRaces.push(error); }
  await act(async () => { root.unmount(); bannerRoot.render(null); });
  for (const outcome of ["unknown", "pending", "error", "manual", "unknown-first"]) {
    sessionStorage.clear();
    composer.scope.threadId = `thr_status_${outcome}`;
    activeView = { ...view(), questionId: null };
    draft = { text: "CONFIRMED_NOTE", mentions: [], attachments: [] };
    let resolveLate;
    let rejectLate;
    const late = new Promise((resolve, reject) => { resolveLate = resolve; rejectLate = reject; });
    amendmentHandler = () => outcome === "manual" ? "unknown" : late;
    receiptHandler = () => late;
    root = await render();
    await sendAmendment();
    const id = calls.find(call => call.method === "amendBundle").input.requestId;
    if (outcome === "manual") await act(async () => { byText("Проверить отправку").click(); });
    if (outcome === "unknown-first") await act(async () => { resolveLate("unknown"); });
    activeView = { ...activeView, receipt: "queued", receiptRequestId: id };
    await refreshStatus();
    assert.deepEqual(draft, { text: "", mentions: [], attachments: [] }, "status confirms receipt before the delayed response");
    if (outcome !== "unknown-first") await act(async () => {
      if (outcome === "error") rejectLate(new Error("synthetic transport failure"));
      else resolveLate(outcome === "pending" ? "pending" : "unknown");
    });
    try {
      assert.doesNotMatch(dom.window.document.getElementById("root").textContent,
        /Не удалось подтвердить квитанцию|Ожидаем квитанцию|BB не подтвердил отправку|Черновик сохранён/,
        `${outcome}: confirmed queued cannot be downgraded by an earlier or later uncertain response`);
      assert.equal(calls.filter(call => call.method === "amendBundle").length, 1, "receipt ordering never resends");
    } catch (error) { amendmentRaces.push(error); }
    await act(async () => { root.unmount(); });
  }
  if (amendmentRaces.length) throw new AggregateError(amendmentRaces, "amendment receipt lifecycle regressions");
  sessionStorage.clear();
  composer.scope.threadId = threadId;
  activeView = { ...view(), questionId: "q-card" };
  await act(async () => { bannerRoot.render(h(banner)); });
  await refreshStatus();
  const answerButton = [...dom.window.document.getElementById("banner").querySelectorAll("button")]
    .find(button => button.getAttribute("aria-label") === "Ответить на вопрос Flow");
  assert.ok(answerButton, "the active question is answerable from its card using the accessible label");
  assert.equal(answerButton.textContent, "Ответить");
  await act(async () => { answerButton.click(); });
  assert.equal(openedPopup, "flow-question", "the card opens the dedicated question window");

  const step = (stage, attempt, durationMs, extra = {}) => ({
    stage, revision: 2, attempt, check: null, state: "ok", superseded: false,
    durationMs, liveStartMs: null, ...extra,
  });
  activeView = { ...view(), revision: 2, questionId: null, active: 0,
    lastRed: { revision: 2, check: 1, candidateAttempt: 1, repair: "tests" },
    protocol: null, report: null, liveElapsedMs: null,
    timing: { startupMs: 100, elapsedMs: null, uncoveredMs: null, longest: null,
      byStage: { tests: { durationMs: 5000, partial: false }, checks: { durationMs: 1000, partial: false } } },
    steps: [step("tests", 1, 9000, { revision: 1, superseded: true }),
      step("tests", 1, 2000, { state: "red" }), step("tests", 2, 3000),
      step("checks", 1, 1000, { check: 1 })],
  };
  await act(async () => { bannerRoot.render(h(banner)); });
  await refreshStatus();
  const summary = label => [...bannerElement.querySelectorAll("summary")]
    .find(node => node.textContent.includes(label));
  const stageButton = label => visibleNodes("button")
    .find(node => node.textContent.includes(label));
  async function expandRunDetails() {
    const run = summary("Детали запуска");
    assert.ok(run, "the current banner has run details");
    if (!run.parentElement.open) await act(async () => { run.click(); });
    return run;
  }
  async function expandDiagnostics() {
    await expandRunDetails();
    const diagnostic = summary("Диагностика");
    assert.ok(diagnostic, "the current run details have diagnostics");
    if (!diagnostic.parentElement.open) await act(async () => { diagnostic.click(); });
    return diagnostic;
  }
  const runDetails = summary("Детали запуска");
  const diagnosticDetails = summary("Диагностика");
  const timingHistory = summary("История этапов");
  assert.ok(runDetails && diagnosticDetails && timingHistory, "status card exposes its collapsed detail groups");
  assert.equal(runDetails.parentElement.open, false, "run details start collapsed on first display");
  assert.equal(diagnosticDetails.parentElement.open, false, "diagnostics start collapsed on first display");
  assert.equal(timingHistory.parentElement.open, false, "stage history starts collapsed on first display");
  const stageGroups = bannerElement.querySelector('ul[aria-label="Группы этапов Flow"]');
  assert.ok(stageGroups, "compact progress exposes the stage groups as a list");
  assert.equal(stageGroups.querySelectorAll(":scope > li").length, 5, "five stage groups are visible before opening details");
  assert.equal(stageGroups.querySelectorAll("button").length, 0, "compact stage groups are not stale action buttons");

  await act(async () => { runDetails.click(); });
  assert.equal(runDetails.parentElement.open, true);
  assert.equal(diagnosticDetails.parentElement.open, false, "opening run details does not expand diagnostics");
  assert.equal(timingHistory.parentElement.open, false, "opening run details does not expand history");
  await act(async () => { diagnosticDetails.click(); timingHistory.click(); });
  assert.equal(diagnosticDetails.parentElement.open, true);
  assert.equal(timingHistory.parentElement.open, true);
  assert.ok(stageButton("Запуск проверок"), "stage controls are searched only after opening the detail groups");
  const testsStage = stageButton("Написание тестов");
  assert.ok(testsStage, "the current test stage control is visible in expanded details");
  assert.match(testsStage.textContent, /5 с/, "the stage totals both current-revision attempts, not just the latest or superseded one");
  testsStage.focus();
  assert.equal(dom.window.document.activeElement, testsStage);
  await act(async () => { testsStage.click(); });
  const details = dom.window.document.getElementById(testsStage.getAttribute("aria-controls"));
  assert.ok(details && !details.hidden && !details.closest("details:not([open])"), "activating the stage reveals attempt history");
  assert.match(details.textContent, /попытка 1.*2 с/);
  assert.match(details.textContent, /попытка 2.*3 с/);
  assert.match(visibleText(), /В работе/);
  assert.match(visibleText(), /Последняя неудачная проверка: №1/);
  assert.match(visibleText(), /автору тестов/);

  activeView = { ...activeView, liveElapsedMs: 10000,
    timing: { ...activeView.timing, byStage: { code: { durationMs: null, partial: false } } },
    steps: [step("code", 1, null, { state: "running", liveStartMs: 4000 })] };
  await refreshStatus();
  assert.match(visibleText(), /Всего ≈ 10 с/);
  assert.match(stageButton("Код").textContent, /≈ 6 с/);
  const liveStage = () => bannerElement.querySelector('[aria-label="Текущий этап Flow"]');
  assert.match(liveStage().textContent, /Код.*≈ 6 с/, "current attempt time is visible above the collapsed history");
  activeView = { ...activeView, steps: [...activeView.steps,
    step("tests", 2, null, { state: "running", liveStartMs: 7000 }),
    step("plan", 1, null, { revision: 1, state: "running", liveStartMs: 1000 })] };
  await refreshStatus();
  assert.match(liveStage().textContent, /Код.*Написание тестов.*≈ 3 с/);
  assert.doesNotMatch(liveStage().textContent, /План/);
  assert.equal(stageGroups.querySelectorAll('[aria-current="step"]').length, 1, "old revision activity never displaces current progress");
  activeView = { ...activeView, liveElapsedMs: null,
    steps: [step("code", 1, null, { state: "running" })] };
  await refreshStatus();
  assert.doesNotMatch(liveStage().textContent, /≈/);
  assert.match(stageButton("Код").textContent, /не измерено/);
  assert.ok(!stageButton("Код").textContent.includes("≈"), "no estimate without a trustworthy anchor");

  activeView = { ...activeView, phase: "unknown", exitCode: 3,
    protocol: { stage: "code", kind: "sequence", line: 9 } };
  await refreshStatus();
  assert.match(visibleText(), /Сбой протокола Pi/);
  assert.match(visibleText(), /событие №9/);
  assert.ok(!stageButton("Код").textContent.includes("✓"), "an unclosed stage is not successful");
  assert.equal(liveStage(), null);
  assert.ok(stageButton("Проверить состояние"));
  assert.equal(stageButton("Подготовить задачу"), undefined);
  activeView = { ...activeView, protocol: { stage: "code", kind: "length", line: 9 },
    analytics: { ...activeView.analytics, stopReason: "amendment_scope" } };
  await refreshStatus();
  assert.match(visibleText(), /длин/iu);
  assert.doesNotMatch(visibleText(), /подготовить задачу|отправьте|новые границы|undefined/iu);
  activeView = { ...activeView, phase: "stopped", exitCode: 2, protocol: null };
  await refreshStatus();
  assert.match(visibleText(), /Остановлен/);
  assert.match(visibleText(), /Уточнение выходит за рамки задачи/);
  assert.ok(stageButton("Подготовить задачу"));
  activeView = { ...activeView, analytics: { ...activeView.analytics, stopReason: "empty_patch" } };
  await refreshStatus();
  assert.match(bannerElement.querySelector("header").nextElementSibling.textContent, /Патч пуст.*Уточните/);
  const stoppedView = { ...activeView, analytics: { ...activeView.analytics, stopReason: null } };

  activeView = { ...docsViews.live, liveElapsedMs: 10000 };
  await refreshStatus();
  assert.match(liveStage().textContent, /волна 1\/2 · автор 2\/7.*≈ 8 с.*волна 1\/2 · автор 3\/7.*≈ 7 с/);
  assert.doesNotMatch(liveStage().textContent, /попытка/);
  await expandRunDetails();
  await act(async () => { summary("История этапов").click(); });
  assert.match(stageButton("Документация").textContent, /≈ 9 с/);
  assert.doesNotMatch(bannerElement.querySelector('[aria-label="Группы этапов Flow"]').textContent, /Тесты/);
  assert.equal(stageButton("Написание тестов"), undefined);
  activeView = docsViews.question;
  await refreshStatus();
  assert.match(liveStage().textContent, /волна 1\/2 · автор 3\/7.*Нужен ответ/);
  assert.doesNotMatch(liveStage().textContent, /автор 2\/7/);
  assert.match(stageButton("Документация").textContent, /нужен ответ/);
  assert.ok(!bannerElement.textContent.includes(privateStopText));
  activeView = docsViews.navigation;
  await refreshStatus();
  assert.match(liveStage().textContent, /Документация · сборка навигации/);
  await act(async () => { stageButton("Документация").click(); });
  const docsHistory = dom.window.document.getElementById(stageButton("Документация").getAttribute("aria-controls"));
  assert.equal(docsHistory.querySelectorAll("li").length, 11);
  assert.match(docsHistory.textContent, /автор 3\/7 · Нужен ответ.*автор 3\/7 · Готово.*волна 2\/2 · автор 1\/1.*сборка навигации/);

  for (const [state, expected] of [
    [stoppedViews.source_changed, /Исходные файлы изменились.*Проверьте версию файлов/],
    [stoppedViews.docs_plan, /План документации.*число волн/],
    [stoppedViews.docs_incomplete, /не все страницы документации/],
    [stoppedViews.docs_draft, /Черновик документации.*проверку текста/],
    [stoppedViews.repair_unchanged, /Автор вернул файлы без изменений.*истории этапов/],
    [stoppedViews.repair_private_context, /Советнику по RED.*приватные.*Добавьте условия в задачу.*без открытого вопроса/],
    [stoppedViews.repair_reviewer_missing, /после RED.*ревьюер.*Назначьте openai-codex\/gpt-6\.3-astra.*mini_review или review.*заново/],
  ]) {
    activeView = state;
    await refreshStatus();
    const notice = bannerElement.querySelector('header + [role="status"]');
    assert.ok(notice, "В карточке нет причины остановки");
    assert.match(notice.textContent, expected);
    assert.ok(!bannerElement.textContent.includes(privateStopText), "В карточку попал текст из журнала");
    assert.equal(stageButton("Подготовить задачу")?.disabled, false);
  }
  activeView = stoppedView;
  await refreshStatus();
  assert.match(visibleText(), /Причина остановки не указана/);
  assert.ok(advisorFailureView, "the advisor failure comes from the real status projection");
  activeView = advisorFailureView;
  await refreshStatus();
  await expandDiagnostics();
  assert.match(visibleText(), /Сбой протокола Pi/);
  assert.match(visibleText(), /Выбор исполнителя/);
  assert.match(visibleText(), /событие №2/);
  assert.ok(!visibleText().includes("Файлов в патче:"), "advisor failure cannot display successful result counters");
  assert.ok(advisorProcessFailureView, "the process failure comes from the real status projection");
  activeView = advisorProcessFailureView;
  await refreshStatus();
  await expandDiagnostics();
  assert.match(visibleText(), /техническ[^.]*сбо|сбо[^.]*техническ/iu,
    "the banner identifies a technical failure, not a valid unresolved decision");
  assert.match(visibleText(), /не удалось[^.]*(?:назнач|выб)[^.]*исполнител|(?:сбой|ошиб)[^.]*(?:назнач|выбор)[^.]*исполнител/iu,
    "the banner explains that assigning the repair executor failed");
  assert.ok(!visibleText().includes("Файлов в патче:"));
  activeView = appliedView;
  await refreshStatus();
  assert.match(visibleText(), /Изменения применены/);
  assert.match(visibleText(), /result\.patch/);
  assert.doesNotMatch(visibleText(), /Патч не применён/);
  assert.ok(stageButton("Скачать патч"));
  activeView = conflictView;
  await refreshStatus();
  assert.match(visibleText(), /Остановлен/);
  assert.match(visibleText(), /Конфликт при применении патча/);
  assert.match(visibleText(), /Патч не применён/);
  assert.doesNotMatch(visibleText(), /Изменения применены/);
  patchRequest = Promise.resolve(conflictPatch);
  await act(async () => { stageButton("Скачать патч").click(); });
  assert.deepEqual(savedFiles.splice(0), ["result.patch"], "the stopped run still allows downloading its verified patch");
  patchRequest = undefined;
  activeView = partialView;
  await refreshStatus();
  assert.match(visibleText(), /часть правок могла остаться/iu);
  assert.match(visibleText(), /Проверьте файлы проекта вручную/);
  assert.match(visibleText(), /Повторная отправка заблокирована/iu);
  assert.doesNotMatch(visibleText(), /Изменения применены|Патч не применён/);
  assert.equal(stageButton("Скачать патч"), undefined);
  assert.equal(stageButton("Подготовить задачу"), undefined);
  activeView = stoppedView;


  activeView = { ...activeView, phase: "ready", exitCode: 0,
    timing: { startupMs: 100, elapsedMs: 8000, uncoveredMs: null, longest: null,
      byStage: { tests: { durationMs: 5000, partial: false } } },
    steps: [step("tests", 1, 2000), step("tests", 2, 3000)],
    report: { changedFiles: 2, passedChecks: 1, inputs: 0 },
  };
  const submissionsBeforeResult = submissions.length;
  await refreshStatus();
  assert.match(visibleText(), /Всего 8 с/, "total is measured wall time, not summed stage durations");
  assert.match(visibleText(), /Файлов в патче: 2/);
  assert.match(visibleText(), /Проверок пройдено: 1/);
  assert.doesNotMatch(visibleText(), /Тесты проекта не запускались/);
  activeView = { ...activeView, report: { ...activeView.report, structureOnly: true }, analytics: { ...activeView.analytics, waitMs: 0 } };
  await refreshStatus();
  assert.match(visibleText(), /Проверена только структура\. Тесты проекта не запускались/);
  assert.match(visibleText(), /Всего 8 с/);
  assert.doesNotMatch(visibleText(), /Проверок пройдено|ожидание 0 мс/);
  assert.match(summary("Аналитика").parentElement.textContent, /Тесты проекта не запускались/);
  assert.equal(dom.window.document.getElementById("banner").querySelectorAll("img").length, 0);
  await act(async () => { bannerRoot.unmount(); });
  const restoredBanner = createRoot(dom.window.document.getElementById("banner"));
  await act(async () => { restoredBanner.render(h(banner)); });
  await refreshStatus();
  assert.match(visibleText(), /Файлов в патче: 2/, "the automatic result survives remount without a click");
  assert.equal(submissions.length, submissionsBeforeResult, "status and result recovery do not send another task");
  activeView = await readyRun.host.status({ requestId: readyRun.runId });
  assert.equal(activeView.phase, "ready");
  await refreshStatus();
  const analysis = summary("Аналитика");
  const history = summary("История этапов");
  assert.ok(analysis && history, "ready result separates analytics and stage history");
  assert.ok(analysis.isConnected && history.isConnected, "detail controls belong to the remounted banner");
  assert.equal(history.parentElement.open, false, "history starts collapsed");
  assert.equal(analysis.parentElement.open, false, "analytics starts collapsed");
  assert.match(visibleText(), /Принята попытка №1/);
  assert.match(visibleText(), /Патч не применён/);
  assert.ok(stageButton("Скачать патч"));
  assert.equal(calls.filter(call => call.method === "runReport").length, 0, "summary does not fetch report details");
  await act(async () => {
    analysis.click();
    analysis.parentElement.dispatchEvent(new dom.window.Event("toggle"));
  });
  await act(async () => {
    const response = await reportCompletion;
    assert.ok(response && !("reason" in response), JSON.stringify(response));
  });
  const reportCalls = calls.filter(call => call.method === "runReport");
  assert.equal(reportCalls.length, 1, "opening analytics calls the real bound report RPC once");
  assert.deepEqual(reportCalls[0].input, { threadId, runId: readyRun.runId });
  assert.match(analysis.parentElement.textContent, /slug\.py/);
  assert.match(analysis.parentElement.textContent, /tests\/test_slug\.py/);
  assert.match(analysis.parentElement.textContent, /Метрики Pi неполные|не измерен|нет данных/iu,
    "missing usage remains explicit rather than becoming zero");
  assert.match(analysis.parentElement.textContent, /HTTP-запросы не измеряются/);
  assert.match(analysis.parentElement.textContent, /Финальное ревью/);
  assert.equal(history.parentElement.open, false, "analytics does not expand stage history");
  assert.ok(!analysis.parentElement.textContent.includes(readyRun.host.storage), "analytics does not reveal host storage paths");

  await expandRunDetails();
  const currentHistory = summary("История этапов");
  assert.ok(currentHistory && currentHistory.isConnected, "history heading is queried from the current banner");
  await act(async () => { currentHistory.click(); });
  assert.equal(currentHistory.parentElement.open, true);
  assert.ok(currentHistory.parentElement.textContent.includes("Написание тестов"));

  // если отчёт пришёл с задержкой, его нельзя показывать в карточке следующего запуска
  await act(async () => { restoredBanner.unmount(); });
  let resolveReport;
  reportRequest = new Promise(resolve => { resolveReport = resolve; });
  const staleRoot = createRoot(bannerElement);
  await act(async () => { staleRoot.render(h(banner)); });
  await refreshStatus();
  const pendingAnalysis = summary("Аналитика");
  await act(async () => {
    pendingAnalysis.click();
    pendingAnalysis.parentElement.dispatchEvent(new dom.window.Event("toggle"));
  });
  const readyA = activeView;
  activeView = { ...activeView, runId: "00000000-0000-0000-0000-000000000099" };
  await refreshStatus();
  const staleReport = await readyRun.host.rpc("runReport", { threadId, runId: readyRun.runId });
  await act(async () => { resolveReport(staleReport); });
  assert.ok(!bannerElement.textContent.includes("tests/test_slug.py"), "late report cannot populate a newer run");
  reportRequest = undefined;

  async function holdNextStatus(nextView) {
    activeView = nextView;
    let release;
    const pending = new Promise(resolve => { release = resolve; });
    const before = calls.length;
    statusHandler = () => pending;
    await refreshStatus();
    assert.ok(calls.slice(before).some(call => call.method === "status"), "changed starts reading status B");
    return async () => {
      statusHandler = undefined;
      await act(async () => { release(nextView); });
    };
  }

  const nextView = { ...view(), runId: activeView.runId, questionId: null };
  activeView = { ...readyA, report: { ...readyA.report, inputs: 1, overview: { ...readyA.report.overview, reportNotes: 1 } } };
  await refreshStatus();
  const targetA = { threadId, runId: readyA.runId };
  const patchA = await readyRun.host.rpc("downloadPatch", targetA);
  patchRequest = Promise.resolve(patchA);
  await act(async () => { stageButton("Скачать патч").click(); });
  assert.deepEqual(savedFiles, ["result.patch"], "the confirmed patch reaches the save dialog");
  let resolveNotes;
  notesRequest = new Promise(resolve => { resolveNotes = resolve; });
  await act(async () => { stageButton("Открыть заметки отчёта").click(); });
  assert.equal(openedPopup, "flow-report-notes");
  root = await render(notesPopup);
  let resolvePatch;
  patchRequest = new Promise(resolve => { resolvePatch = resolve; });
  await act(async () => { stageButton("Скачать патч").click(); });
  assert.deepEqual(calls.find(call => call.method === "reportNotes")?.input, { ...targetA, offset: 0 });
  assert.deepEqual(calls.find(call => call.method === "downloadPatch")?.input, targetA);
  const privateNote = "Private report note from run A";
  const releaseReadyStatus = await holdNextStatus(nextView);
  await act(async () => {
    resolvePatch(patchA);
    resolveNotes({ notes: [{ state: "text", text: privateNote }], next: null });
  });
  assert.deepEqual(savedFiles, ["result.patch"], "patch A cannot reopen the save dialog while status B is pending");
  assert.ok(!dom.window.document.body.textContent.includes(privateNote), "private note A stays hidden while status B is pending");
  await releaseReadyStatus();
  await act(async () => { root.unmount(); staleRoot.unmount(); });

  activeView = { ...view(), questionId: "q-delayed" };
  const lateQuestion = { ...question, id: activeView.questionId, revision: activeView.revision,
    deadline_ms: Date.now() + 60_000, question: "Private question from run A" };
  let resolveQuestion;
  const pendingQuestion = new Promise(resolve => { resolveQuestion = resolve; });
  questionHandler = () => pendingQuestion;
  root = await render(questionPopup);
  assert.deepEqual(calls.find(call => call.method === "question")?.input,
    { threadId, runId: activeView.runId, questionId: lateQuestion.id });
  const releaseQuestionStatus = await holdNextStatus(nextView);
  await act(async () => { resolveQuestion(lateQuestion); });
  assert.ok(!dom.window.document.body.textContent.includes(lateQuestion.question), "question A stays hidden while status B is pending");
  await releaseQuestionStatus();
  await act(async () => { root.unmount(); });
  dom.window.close();
  console.log("PASS BB/UI: answers remain guarded; closing and reopening preserves pending sends and never clears a newer draft");
}
clearTimeout(watchdog);
process.exit(0);

"""Проверяем sdlc prepare, run, answer и amend во временных репозиториях Git.

Запускаем CLI с заглушкой Pi. Если после prepare изменился HEAD, run должен
остановиться до вызова Pi. После приватного ответа продолжается тот же запуск.
Если уточнение меняет границы задачи, запуск останавливается.
После применения патча файлы должны побайтово совпасть с теми, что прошли проверки.

В корне репозитория собираем CLI и передаем путь к нему в FLOW_BIN

    go build -o ./sdlc .
    FLOW_BIN="$PWD/sdlc" python3 -B -m unittest -v tests.test_flow_autonomy
"""

import base64
import io
import uuid
import zipfile
import struct
import zlib
import json
import os
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path

FLOW = os.environ.get("FLOW_BIN")
GIT = "/usr/bin/git"

SOURCE = 'def slugify(value):\n    return "-".join(value.lower().split())\n'
CODE_TEXT = 'def slugify(value):\n    return "-".join(filter(None, value.strip().lower().replace(" ", "-").split("-")))\n'
TESTS_TEXT = (
    "import unittest\n"
    "\n"
    "from slug import slugify\n"
    "\n"
    "\n"
    "class SlugifyTest(unittest.TestCase):\n"
    "    def test_trims_and_joins_on_whitespace(self):\n"
    '        self.assertEqual(slugify("  Hello  World "), "hello-world")\n'
    "\n"
    "    def test_collapses_repeated_separators(self):\n"
    '        self.assertEqual(slugify("--Hello--World--"), "hello-world")\n'
)
UNFIXED_TEXT = 'def slugify(value):\n    return "-".join(value.lower().split())\n'
CHECK_SCRIPT = (
    "import sys, unittest\n"
    "sys.path.insert(0, '.')\n"
    "suite = unittest.defaultTestLoader.discover('tests')\n"
    "result = unittest.TextTestRunner(verbosity=0).run(suite)\n"
    "sys.exit(0 if result.wasSuccessful() else 4)\n"
)
ROLES = ["explore", "plan", "plan_review", "code", "tests", "mini_review", "review"]
TASK = "Update slug.py so slugify trims and collapses separators, and add tests/test_slug.py.\n"
SENTINEL = "FLOW_PRIVATE_SENTINEL_MARKER"

# Заглушка Pi записывает запрос и отдает ответ из scenario.json потоком в режиме `--mode json`.
# Ключи с префиксом "_" управляют заглушкой
FAKE_PI = r'''#!/usr/bin/env python3
import json, os, sys, time

log = os.environ["FAKE_PI_LOG"]
if "--list-models" in sys.argv:
    print("provider model context max-out thinking images")
    print("openai-codex gpt-6.3-astra 100000 10000 yes yes")
    for role in ["explore", "plan", "plan_review", "code", "tests", "mini_review", "review", "amend_analysis", "ask"]:
        print("fixture model-" + role + " 100000 10000 yes " + ("yes" if role == "explore" else "no"))
    sys.exit(0)
import base64
images = []
for arg in sys.argv[1:]:
    if arg.startswith("@"):
        data = open(arg[1:], "rb").read()
        assert arg.startswith("@/private/tmp/flow-")
        images.append({"type": "image", "mimeType": "image/png", "data": base64.b64encode(data).decode()})
request = json.loads(sys.stdin.read())
request.setdefault("role", "format_advisor")
with open(os.path.join(log, "calls.jsonl"), "a", encoding="utf-8") as calls:
    calls.write(json.dumps({"argv": sys.argv[1:], "request": request, "images": images}) + "\n")
scenario = json.loads(open(os.path.join(log, "scenario.json"), encoding="utf-8").read())
answer = scenario.get(request["role"], {"action": "stop"})
if isinstance(answer, list):
    counter = os.path.join(log, "count-" + request["role"])
    used = int(open(counter).read()) if os.path.exists(counter) else 0
    open(counter, "w").write(str(used + 1))
    answer = answer[min(used, len(answer) - 1)]
if answer.get("_touch"):
    open(os.path.join(log, answer["_touch"]), "w").write("ready")
if answer.get("_sleep"):
    time.sleep(answer["_sleep"])
if answer.get("_wait_for"):
    deadline = time.monotonic() + 20
    while not os.path.exists(os.path.join(log, answer["_wait_for"])):
        if time.monotonic() >= deadline:
            sys.exit(9)
        time.sleep(0.02)
if answer.get("_break_pi_exec"):
    missing = "/__flow_fixture_missing_interpreter__"
    assert not os.path.exists(missing)
    replacement = sys.argv[0] + ".replacement"
    with open(replacement, "w") as broken:
        broken.write("#!" + missing + "\n")
    os.chmod(replacement, 0o755)
    os.replace(replacement, sys.argv[0])
if answer.get("_exit") is not None:
    sys.exit(answer["_exit"])

body = {key: value for key, value in answer.items() if not key.startswith("_")}
if answer.get("_select_on_final") and request["package"].get("remaining_requests") == 0:
    body = {"status": "ok", "findings": ["selection from accumulated evidence"],
            "read": ["slug.py"], "code": ["slug.py"], "tests": ["tests/test_slug.py"]}
if request["role"] == "explore" and body.get("status") == "ok" and '"tier"' in request["instruction"]:
    body.setdefault("tier", "M")
raw = answer.get("_assistant_text", json.dumps(body))
if "_raw" in answer:
    sys.stdout.write(answer["_raw"])
    sys.exit(0)

message = {
    "role": "assistant",
    "provider": sys.argv[sys.argv.index("--provider") + 1],
    "model": sys.argv[sys.argv.index("--model") + 1],
    "thinkingLevel": answer.get("_thinking", sys.argv[sys.argv.index("--thinking") + 1]),
    "content": [{"type": "text", "text": raw}],
    "stopReason": answer.get("_stop_reason", "stop"),
    "timestamp": 0,
}
if "_usage" in answer:
    message["usage"] = answer["_usage"]
if answer.get("_wrong_model"):
    message["model"] = "unconfirmed-model"
events = [
    {"type": "session", "version": 3, "id": "fixture-session", "cwd": os.getcwd()},
    {"type": "agent_start"},
    {"type": "message_start", "message": {"role": "user", "content": request["role"], "timestamp": 0}},
    {"type": "message_end", "message": {"role": "user", "content": [] if answer.get("_drop_images") else images, "timestamp": 0}},
    {"type": "message_start", "message": {"role": "assistant", "provider": message["provider"],
                                          "model": message["model"], "stopReason": "pending", "timestamp": 0}},
    {"type": "message_update", "usage": {"input": 1, "output": 1, "totalTokens": 2},
     "assistantEvent": {"type": "text_delta", "contentIndex": 0, "delta": raw}},
    {"type": "message_end", "message": message},
    {"type": "turn_end", "message": message, "toolResults": []},
    {"type": "agent_end", "messages": [message], "willRetry": False},
    {"type": "agent_settled", "aborted": False},
]
stream = answer.get("_stream")
if stream == "unsettled":
    events.pop()
elif stream == "aborted":
    events[-1] = {"type": "agent_settled", "aborted": True}
elif stream == "retry":
    events[-2:-2] = [
        {"type": "auto_retry_start", "attempt": 1, "maxAttempts": 3, "delayMs": 2000, "errorMessage": "529 overloaded"},
        {"type": "auto_retry_end", "success": True, "attempt": 2},
    ]
sys.stdout.write("".join(json.dumps(event) + "\n" for event in events))
'''


def interesting(value):
    return value


def happy_scenario(**overrides):
    scenario = {
        "explore": {"status": "ok", "findings": ["slugify joins words on whitespace"]},
        "plan": {"status": "ok", "steps": ["strip the input", "join words on whitespace"],
                 "interfaces": ["slugify(text) -> str"],
                 "acceptance": ["leading and trailing whitespace is removed"]},
        "plan_review": {"status": "approve", "reason": "plan covers the acceptance criteria"},
        "code": {"status": "ok", "files": [{"path": "slug.py", "text": CODE_TEXT}]},
        "tests": {"status": "ok", "files": [{"path": "tests/test_slug.py", "text": TESTS_TEXT}]},
        "mini_review": {"status": "approve", "reason": "the patch is limited and consistent"},
        "review": {"status": "approve", "reason": "patch matches the plan and the checks pass"},
    }
    scenario.update(overrides)
    return scenario


def base_config(**overrides):
    config = {
        "roles": {role: {"provider": "fixture", "model": "model-" + role, "thinking": "off"} for role in ROLES},
        "checks": [{"argv": ["python", "-I", "-B", "-S", "-c", CHECK_SCRIPT], "red_exit_codes": [4]}],
        "timeout": 30,
        "limits": {"files": 8, "input_bytes": 262144, "output_bytes": 2097152, "plan_retries": 1, "repair_retries": 1},
    }
    config.update(overrides)
    return config


def direct_config(**overrides):
    """Profile for the preserved direct `run` syntax: paths are configured, not prepared."""
    config = base_config(**overrides)
    config["input_paths"] = ["slug.py"]
    config["write_paths"] = {"code": ["slug.py"], "tests": ["tests/test_slug.py"]}
    return config


def git(cwd, *args):
    return subprocess.run([GIT, *args], cwd=cwd, check=True, capture_output=True)


def import_history(repo, commits):
    """Create synthetic history directly, without git add/commit or a checkout."""
    stream = b""
    for ref, message, files, mark, parent in commits:
        stream += f"commit {ref}\nmark :{mark}\n".encode()
        stream += b"committer Fixture <fixture@example.invalid> 1700000000 +0000\n"
        data = message.encode()
        stream += b"data " + str(len(data)).encode() + b"\n" + data + b"\n"
        if parent is not None:
            stream += f"from :{parent}\n".encode()
        for path, content in files.items():
            stream += b"M 100644 inline " + path.encode() + b"\n"
            stream += b"data " + str(len(content)).encode() + b"\n" + content + b"\n"
    subprocess.run([GIT, "fast-import", "--quiet"], cwd=repo, input=stream, check=True, capture_output=True)


class Repository:
    """Throwaway Git repository plus a private log, fake Pi and profile."""

    def __init__(self, root, files=None, drift=None):
        self.root = root
        self.root.mkdir(parents=True)
        self.root.chmod(0o700)
        self.repo = root / "repo"
        self.repo.mkdir(parents=True)
        git(self.repo, "init", "-q")
        baseline = files if files is not None else {"slug.py": SOURCE.encode("utf-8")}
        commits = [("refs/heads/main", "baseline", baseline, 1, None)]
        if drift is not None:
            commits.append(("refs/heads/drift", "drift", drift, 2, 1))
        import_history(self.repo, commits)
        git(self.repo, "symbolic-ref", "HEAD", "refs/heads/main")
        self.drift_sha = subprocess.run([GIT, "rev-parse", "refs/heads/drift"], cwd=self.repo,
                                        capture_output=True, text=True, check=True).stdout.strip() if drift else None

        self.log = root / "log"
        self.log.mkdir()
        self.bin = root / "bin"
        self.bin.mkdir()
        fake = self.bin / "pi"
        fake.write_text(FAKE_PI, encoding="utf-8")
        fake.chmod(0o755)
        self.counter = 0
        self.extra_path = os.environ["PATH"]

    def scenario(self, scenario):
        (self.log / "scenario.json").write_text(json.dumps(scenario), encoding="utf-8")
        (self.log / "calls.jsonl").unlink(missing_ok=True)

    def private(self, name, data):
        path = self.root / name
        path.write_text(data, encoding="utf-8")
        path.chmod(0o600)
        return path

    def config(self, config):
        return self.private("config-%d.json" % self._next(), json.dumps(config))

    def _next(self):
        self.counter += 1
        return self.counter

    def env(self):
        return dict(os.environ, PATH=str(self.bin) + (os.pathsep + self.extra_path if self.extra_path else ""),
                    FAKE_PI_LOG=str(self.log))

    def prepare(self, config=None, config_path=None, task=None, selection=None, extra=()):
        config_path = config_path or self.config(config or base_config())
        task_path = self.private("task-%d.md" % self._next(), task if task is not None else TASK)
        prepared = self.root / ("prepared-%d.json" % self._next())
        argv = [FLOW, "prepare", "--repo", str(self.repo), "--task", str(task_path),
                "--config", str(config_path), "--prepared", str(prepared)]
        if selection is not None:
            argv.append("--selection=" + str(self.private("selection-%d.json" % self._next(), json.dumps(selection))))
        argv.extend(extra)
        result = subprocess.run(argv, capture_output=True, text=True, env=self.env())
        receipt = json.loads(result.stdout) if result.stdout.strip() else None
        return result, receipt, prepared, task_path, config_path

    def run(self, out, *, prepared=None, task=None, config=None, interactive=False,
            quiet=True, timeout=120, extra=(), patch_only=True):
        """The fast-import fixture has no checkout unless a test supplies one."""
        out = self.root / out
        if prepared is None:
            argv = [FLOW, "run", "--repo", str(self.repo), "--task", str(task), "--config", str(config),
                    "--out", str(out)]
        else:
            argv = [FLOW, "run", "--repo", str(self.repo), "--task", str(task), "--config", str(config),
                    "--prepared", str(prepared), "--out", str(out)]
        if interactive:
            argv.append("--interactive")
        if patch_only:
            argv.append("--patch-only")
        if quiet:
            argv.insert(2, "--quiet")
        return subprocess.run(argv + list(extra), capture_output=True, text=True, env=self.env(), timeout=timeout)

    def run_background(self, out, *, prepared, task, config, interactive=False):
        out = self.root / out
        argv = [FLOW, "run", "--quiet", "--patch-only", "--repo", str(self.repo), "--task", str(task),
                "--config", str(config), "--prepared", str(prepared), "--out", str(out)]
        if interactive:
            argv.append("--interactive")
        return subprocess.Popen(argv, env=self.env(), stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)

    def calls(self):
        path = self.log / "calls.jsonl"
        if not path.exists():
            return []
        return [json.loads(line) for line in path.read_text(encoding="utf-8").splitlines()]

    def answer(self, out, question_id, response):
        path = self.private("answer-%d.json" % self._next(), json.dumps(response))
        return subprocess.run([FLOW, "answer", "--out", str(self.root / out), "--id", question_id, "--file", str(path)],
                              capture_output=True, text=True, env=self.env())

    def amend(self, out, amendment_id, text):
        path = self.private("amend-%d.txt" % self._next(), text)
        return subprocess.run([FLOW, "amend", "--out", str(self.root / out), "--id", amendment_id, "--file", str(path)],
                              capture_output=True, text=True, env=self.env())


def journal(out):
    return [json.loads(line) for line in (out / "journal.jsonl").read_text(encoding="utf-8").splitlines()]


def timing(out):
    return [json.loads(line) for line in (out / "timing.jsonl").read_text(encoding="utf-8").splitlines()]


def wait_for(path, timeout=30.0):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if path.exists():
            return True
        time.sleep(0.02)
    return False


def pixel_png():
    def chunk(kind, data):
        return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", 1, 1, 8, 2, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(b"\0\xff\0\0")) + chunk(b"IEND", b""))


def marks(rows):
    return {(row["revision"], row["stage"], row["attempt_id"], row["event"]): row["mono_ms"] for row in rows}


def stage_interval(rows, stage, revision=1, attempt=None):
    point = marks(rows)
    started = [row for row in rows if row["stage"] == stage and row["event"] == "started" and row["revision"] == revision]
    if attempt is not None:
        started = [row for row in started if row["attempt_id"] == attempt]
    assert len(started) == 1, (stage, attempt, started)
    start = started[0]
    end = point[(start["revision"], start["stage"], start["attempt_id"], "finished")]
    return start["mono_ms"], end


@unittest.skipUnless(FLOW, "FLOW_BIN must point at the private Go Flow binary")
class FlowAutonomyTest(unittest.TestCase):
    def setUp(self):
        base = os.environ.get("FLOW_TEST_TMP")
        self.tmp = Path(tempfile.mkdtemp(prefix="flow-autonomy-", dir=base and str(Path(base).resolve())))
        self.tmp = Path(os.path.realpath(self.tmp))
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)

    def fixture(self, name="case", files=None, drift=None, **scenario):
        repo = Repository(self.tmp / name, files=files, drift=drift)
        repo.scenario(happy_scenario(**scenario))
        return repo

    def auto_config(self):
        return direct_config()

    def bundle(self, repo, files=(), text=""):
        entries = [{"id": str(uuid.uuid4()), "name": name, "mime": mime, "size": len(data),
                    "data": base64.b64encode(data).decode()} for name, mime, data in files]
        return repo.private("bundle-%d.json" % repo._next(), json.dumps({"version": 1, "text": text, "files": entries}))

    def test_single_auto_run_and_preserved_manual_run_publish_checked_patches(self):
        repo = self.fixture(explore={"status": "ok", "findings": ["located module"],
            "read": ["slug.py"], "code": ["slug.py"], "tests": ["tests/test_slug.py"]})
        task = repo.private("task.txt", TASK)
        config = repo.config(self.auto_config())
        automatic = repo.run("automatic", task=task, config=config, extra=["--auto"])
        self.assertEqual(automatic.returncode, 0, automatic.stderr)
        auto_patch = (repo.root / "automatic/result.patch").read_bytes()
        self.assertTrue(auto_patch)
        self.assertEqual(repo.calls()[0]["request"]["role"], "explore")
        self.assertIn("path_hints", repo.calls()[0]["request"]["package"])
        repo.scenario(happy_scenario())
        manual = repo.run("manual", task=task, config=config)
        self.assertEqual(manual.returncode, 0, manual.stderr)
        self.assertEqual((repo.root / "manual/result.patch").read_bytes(), auto_patch)
        self.assertFalse((repo.repo / "slug.py").exists(), "--patch-only leaves the checkout empty")
        self.assertFalse((repo.repo / "tests").exists())

    def test_run_applies_to_the_checkout_by_default(self):
        for name, flags in [("direct", []), ("auto", ["--auto"]), ("worktree", ["--auto", "--worktree"])]:
            with self.subTest(name=name):
                explore = happy_scenario()["explore"]
                if "--auto" in flags:
                    explore.update(read=["slug.py"], code=["slug.py"], tests=["tests/test_slug.py"])
                repo = self.fixture(name, explore=explore)
                source = repo.repo / "slug.py"
                source.write_text(SOURCE + ("# local edit\n" if "--worktree" in flags else ""))
                result = repo.run("out", task=repo.private("task.txt", TASK), config=repo.config(direct_config()),
                                  extra=flags, quiet=False, patch_only=False)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual((result.stdout, result.stderr), ("", ""))
                self.assertTrue((repo.root / "out/result.patch").read_bytes())
                self.assertEqual(source.read_bytes(), CODE_TEXT.encode())
                self.assertEqual((repo.repo / "tests/test_slug.py").read_bytes(), TESTS_TEXT.encode())
                self.assertFalse((repo.repo / ".git/index").exists())

    def test_single_auto_run_refuses_invalid_input_before_any_model(self):
        cases = [
            ("incompatible", direct_config(checks=[{"argv": ["python", "-I", "-B", "-c", CHECK_SCRIPT], "red_exit_codes": []}]), None),
            ("check", direct_config(checks=[{"argv": ["flow-missing-check-binary"], "red_exit_codes": []}]), None),
            ("bundle", self.auto_config(), [("bad.png", "image/png", b"not an image")]),
        ]
        for issue, profile, files in cases:
            with self.subTest(issue=issue):
                repo = self.fixture(name=issue)
                extra = ["--auto"]
                if files:
                    extra += ["--bundle", str(self.bundle(repo, files))]
                result = repo.run("out", task=repo.private("task.txt", TASK), config=repo.config(profile), extra=extra)
                self.assertEqual(result.returncode, 3, result.stderr)
                out = repo.root / "out"
                diagnostic = json.loads((out / "input-error.json").read_text())
                self.assertEqual(diagnostic["issue"], issue)
                self.assertEqual(stat.S_IMODE((out / "input-error.json").stat().st_mode), 0o600)
                self.assertFalse((out / "journal.jsonl").exists())
                self.assertFalse((out / "result.patch").exists())
                self.assertEqual(repo.calls(), [])

    def test_single_auto_run_checks_exact_first_request_size(self):
        repo = self.fixture(explore={"_exit": 9})
        task = repo.private("task.txt", "Improve word normalization")
        profile = self.auto_config()
        result = repo.run("measure", task=task, config=repo.config(profile), extra=["--auto"])
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(len(repo.calls()), 1, "measure an actual first Explorer request")
        rows = [r for r in journal(repo.root / "measure") if r["stage"] == "explore" and r["event"] == "finished"]
        self.assertEqual(len(rows), 1)
        size = rows[0]["input_bytes"]
        self.assertGreater(size, 0)
        for limit in [size - 1, size]:
            with self.subTest(limit=limit):
                repo.scenario(happy_scenario(explore={"_exit": 9}))
                profile["limits"]["input_bytes"] = limit
                out = "limit-%d" % limit
                result = repo.run(out, task=task, config=repo.config(profile), extra=["--auto"])
                if limit < size:
                    self.assertEqual(result.returncode, 3, result.stderr)
                    self.assertEqual(json.loads((repo.root / out / "input-error.json").read_text())["issue"], "limit")
                    self.assertFalse((repo.root / out / "journal.jsonl").exists())
                    self.assertEqual(repo.calls(), [])
                else:
                    self.assertEqual(len(repo.calls()), 1, "the exact byte boundary permits the first model call")
                    self.assertFalse((repo.root / out / "input-error.json").exists())

    def test_auto_russian_task_finds_module_without_paths(self):
        repo = self.fixture(files={**{"a/%04d.txt" % i: b"unrelated" for i in range(120)}, "slug.py": SOURCE.encode(), "tests/test_slug.py": TESTS_TEXT.encode()})
        result, receipt, prepared, task, config = repo.prepare(config=base_config(automatic={"roots": ["."], "aliases": {"слаг": ["slugify"]}}), task="Исправь слаг slugify: убери повторные разделители", extra=["--auto"])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(receipt["ready"], receipt)
        self.assertEqual(receipt["write_paths"], {"code": [], "tests": []})
        self.assertEqual(repo.calls(), [])
        repo.scenario(happy_scenario(explore={"status": "ok", "findings": ["located module"],
            "read": ["slug.py"], "code": ["slug.py"], "tests": ["tests/test_slug.py"]}))
        run = repo.run("out", prepared=prepared, task=task, config=config)
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertFalse((repo.repo / "slug.py").exists(), "--patch-only leaves the checkout empty")
        self.assertTrue((repo.root / "out/result.patch").is_file())

    def test_auto_bundle_delivers_document_code_and_actual_image(self):
        repo = self.fixture()
        def chunk(kind, data):
            return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))
        image = b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", 1, 1, 8, 2, 0, 0, 0)) + chunk(b"IDAT", zlib.compress(b"\0\xff\0\0")) + chunk(b"IEND", b"")
        archive = io.BytesIO()
        with zipfile.ZipFile(archive, "w") as z:
            z.writestr("[Content_Types].xml", '<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"/>')
            z.writestr("_rels/.rels", '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"/>')
            z.writestr("word/document.xml", '<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>DOCUMENT_MARKER</w:t></w:r></w:p></w:body></w:document>')
        bundle = self.bundle(repo, [("pixel.png", "image/png", image), ("note.py", "text/plain", b"CODE_MARKER"),
                                   ("note.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", archive.getvalue())])
        result, receipt, prepared, task, config = repo.prepare(config=self.auto_config(), task="Исправь slugify", extra=["--auto", "--bundle=" + str(bundle)])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(receipt["ready"], receipt)
        repo.scenario(happy_scenario(explore={"status": "ok", "findings": ["located module"],
            "read": ["slug.py"], "code": ["slug.py"], "tests": ["tests/test_slug.py"]}))
        run = repo.run("out", prepared=prepared, task=task, config=config, extra=["--bundle=" + str(bundle)])
        self.assertEqual(run.returncode, 0, run.stderr)
        calls = repo.calls()
        self.assertTrue(calls)
        request = json.dumps(calls[0]["request"])
        self.assertIn("DOCUMENT_MARKER", request)
        self.assertIn("CODE_MARKER", request)
        self.assertEqual(len(calls[0]["images"]), 1)
        delivered = base64.b64decode(calls[0]["images"][0]["data"])
        self.assertTrue(delivered.startswith(b"\x89PNG"))
        self.assertEqual([c["request"]["role"] for c in calls if c.get("images")], ["explore"],
                         "only explore receives the image")
        plan_request = next(c["request"] for c in calls if c["request"]["role"] == "plan")
        self.assertIn("located module", json.dumps(plan_request), "plan receives explore findings as text")
        compressed = b""
        offset = 8
        while offset < len(delivered):
            size = struct.unpack(">I", delivered[offset:offset + 4])[0]
            if delivered[offset + 4:offset + 8] == b"IDAT":
                compressed += delivered[offset + 8:offset + 8 + size]
            offset += size + 12
        self.assertIn(b"\xff\0\0", zlib.decompress(compressed), "the delivered pixel is red, not an arbitrary valid PNG")
        self.assertNotIn("DOCUMENT_MARKER", (repo.root / "out/journal.jsonl").read_text())
        repo.scenario(happy_scenario(explore={"status": "ok", "findings": ["ok"], "read": ["slug.py"],
            "code": ["slug.py"], "tests": ["tests/test_slug.py"], "_drop_images": True}))
        run = repo.run("missing-proof", prepared=prepared, task=task, config=config, extra=["--bundle=" + str(bundle)])
        self.assertNotEqual(run.returncode, 0, "image argv alone is not delivery evidence")
        self.assertFalse((repo.root / "missing-proof/result.patch").exists())

    def test_text_only_explore_refuses_png_before_any_call(self):
        repo = self.fixture()
        profile = self.auto_config()
        profile["roles"]["explore"] = {"provider": "fixture", "model": "model-plan", "thinking": "off"}
        bundle = self.bundle(repo, [("pixel.png", "image/png", pixel_png())])
        result, receipt, prepared, task, config = repo.prepare(config=profile, task="Исправь slugify",
                                                              extra=["--auto", "--bundle=" + str(bundle)])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(receipt["ready"], receipt)
        run = repo.run("out", prepared=prepared, task=task, config=config, extra=["--bundle=" + str(bundle)])
        self.assertNotEqual(run.returncode, 0, run.stderr)
        self.assertEqual(repo.calls(), [], "a text-only explorer refuses the image before any model call")
        rows = journal(repo.root / "out")
        self.assertEqual(rows[-1].get("reason_code"), "images_unsupported")
        self.assertFalse((repo.root / "out/result.patch").exists())

    def test_auto_rejects_entire_invalid_bundle_and_accepts_current_materials(self):
        repo = self.fixture()
        traversal = io.BytesIO()
        with zipfile.ZipFile(traversal, "w") as archive:
            archive.writestr("../escape.txt", "PRIVATE_ESCAPE")
        for name, mime, data in [("bad.png", "image/png", b"not an image"), ("bad.zip", "application/zip", b"PK broken"),
                                 ("escape.zip", "application/zip", traversal.getvalue())]:
            with self.subTest(name=name):
                bundle = self.bundle(repo, [("good.txt", "text/plain", b"VALID_PRIVATE_MARKER"), (name, mime, data)])
                result, receipt, prepared, _, _ = repo.prepare(config=self.auto_config(), task="Исправь slugify", extra=["--auto", "--bundle=" + str(bundle)])
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertFalse(receipt["ready"], receipt)
                self.assertEqual(receipt["issue"], "bundle")
                self.assertEqual(receipt["attachment"], 2)
                self.assertFalse(prepared.exists())
                self.assertEqual(repo.calls(), [])
                self.assertNotIn("VALID_PRIVATE_MARKER", result.stdout + result.stderr)
        bundle = self.bundle(repo, [("good.txt", "text/plain", b"first")])
        _, receipt, prepared, task, config = repo.prepare(config=self.auto_config(), task="Исправь slugify", extra=["--auto", "--bundle=" + str(bundle)])
        self.assertTrue(receipt["ready"], receipt)
        bundle.write_text(bundle.read_text().replace(base64.b64encode(b"first").decode(), base64.b64encode(b"other").decode()))
        repo.scenario(happy_scenario(explore={"status": "ok", "findings": ["located module"],
            "read": ["slug.py"], "code": ["slug.py"], "tests": ["tests/test_slug.py"]}))
        run = repo.run("changed", prepared=prepared, task=task, config=config, extra=["--bundle=" + str(bundle)])
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertIn("other", json.dumps(repo.calls()[0]["request"]))

    def test_two_bundle_amendments_are_applied_fifo_once(self):
        repo = self.fixture()
        process, out = self.start_amendment_run(repo, {"effect": "report", "paths": []})
        self.addCleanup(lambda: process.poll() is None and process.kill())
        for ident, text in [("fifo-1", "FIRST_PRIVATE_NOTE"), ("fifo-2", "SECOND_PRIVATE_NOTE")]:
            bundle = self.bundle(repo, text=text)
            argv = [FLOW, "amend", "--out", str(out), "--id", ident, "--bundle", str(bundle)]
            result = subprocess.run(argv, capture_output=True, text=True, env=repo.env(), timeout=20)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertEqual(json.loads(result.stdout)["status"], "queued")
            duplicate = subprocess.run(argv, capture_output=True, text=True, env=repo.env(), timeout=20)
            self.assertEqual(json.loads(duplicate.stdout)["status"], "duplicate")
            conflict_bundle = self.bundle(repo, text="Conflicting bytes")
            conflict = subprocess.run([FLOW, "amend", "--out", str(out), "--id", ident, "--bundle", str(conflict_bundle)],
                                      capture_output=True, text=True, env=repo.env(), timeout=20)
            self.assertEqual(conflict.returncode, 0, conflict.stderr)
            self.assertEqual(json.loads(conflict.stdout)["status"], "duplicate", "an existing ID never queues replacement bytes")
        _, stderr = process.communicate(timeout=60)
        self.assertEqual(process.returncode, 0, stderr)
        rows = journal(out)
        analyzed = [r["amendment_id"] for r in rows if r["stage"] == "amendment" and r.get("status") == "analyzed"]
        self.assertEqual(analyzed, ["fifo-1", "fifo-2"])
        self.assertEqual(rows[-1]["amendment_ids"], analyzed)
        self.assertFalse(any(r["stage"] == "revision" for r in rows))
        self.assertNotIn("FIRST_PRIVATE_NOTE", (out / "journal.jsonl").read_text())

    def test_ask_is_private_and_does_not_consume_amendment_queue(self):
        repo = self.fixture()
        scenario = self.amendment_scenario({"effect": "report", "paths": []})
        scenario["ask"] = {"status": "ok", "answer": "План сохраняет сигнатуру slugify. PRIVATE_ANSWER",
                           "_usage": {"input": 3, "output": 4, "totalTokens": 7}}
        repo.scenario(scenario)
        _, receipt, prepared, task, config = repo.prepare()
        process = repo.run_background("out", prepared=prepared, task=task, config=config)
        self.addCleanup(lambda: process.poll() is None and process.kill())
        self.assertTrue(wait_for(repo.log / "review-ready"))
        out = repo.root / "out"
        bundle = self.bundle(repo, [("question.txt", "text/plain", b"QUESTION_ATTACHMENT")], text="Меняется ли сигнатура?")
        argv = [FLOW, "ask", "--out", str(out), "--id", "ask-1", "--bundle", str(bundle), "--config", str(config)]
        answer = subprocess.run(argv, capture_output=True, text=True, env=repo.env(), timeout=20)
        self.assertEqual(answer.returncode, 0, answer.stdout + answer.stderr)
        self.assertEqual(json.loads(answer.stdout), {"id": "ask-1", "answer": scenario["ask"]["answer"]})
        ask_usage = out / ".ask-ask-1.json"
        usage = json.loads(ask_usage.read_text())
        self.assertEqual(usage["id"], "ask-1")
        self.assertEqual(usage["pi_usage"]["calls"], 1)
        self.assertEqual(usage["pi_usage"]["tokens"], 7, "the fake Pi reports totalTokens=7")
        self.assertEqual(usage["pi_usage"]["models"], [{"model": "model-explore", "calls": 1,
                                                          "measured": 1, "tokens": 7}])
        journal_before_repeat = (out / "journal.jsonl").read_bytes()
        again = subprocess.run(argv, capture_output=True, text=True, env=repo.env(), timeout=20)
        self.assertNotEqual(again.returncode, 0)
        self.assertEqual((out / "journal.jsonl").read_bytes(), journal_before_repeat,
                         "ask telemetry stays outside workflow evidence")
        note_bundle = self.bundle(repo, text="Report note")
        note = subprocess.run([FLOW, "amend", "--out", str(out), "--id", "after-ask", "--bundle", str(note_bundle)],
                              capture_output=True, text=True, env=repo.env(), timeout=20)
        self.assertEqual(note.returncode, 0, note.stdout + note.stderr)
        _, stderr = process.communicate(timeout=60)
        self.assertEqual(process.returncode, 0, stderr)
        rows = journal(out)
        self.assertFalse(any(r["stage"] == "revision" for r in rows))
        self.assertEqual(rows[-1]["amendment_ids"], ["after-ask"])
        self.assertEqual([c["request"]["role"] for c in repo.calls()].count("ask"), 1)
        self.assertIn("QUESTION_ATTACHMENT", json.dumps(next(c for c in repo.calls() if c["request"]["role"] == "ask")))
        self.assertNotIn("PRIVATE_ANSWER", (out / "journal.jsonl").read_text())

    def test_exact_repeated_question_stops_same_continuation_without_answering_itself(self):
        repeated = {"status": "question", "question": "Which whitespace should be trimmed?",
                    "choices": [{"id": "all", "label": "All whitespace"}]}
        repo = self.fixture(explore=[repeated, repeated])
        _, _, prepared, task, config = repo.prepare(config=base_config(question_timeout=30))
        out = repo.root / "out"
        process = repo.run_background("out", prepared=prepared, task=task, config=config, interactive=True)
        self.addCleanup(lambda: process.poll() is None and process.kill())
        self.assertTrue(wait_for(out / "question.json"))
        question = json.loads((out / "question.json").read_text())
        self.assertEqual(repo.answer("out", question["id"], {"choiceId": "all"}).returncode, 0)
        _, stderr = process.communicate(timeout=60)
        self.assertEqual(process.returncode, 2, stderr)
        rows = journal(out)
        self.assertEqual(rows[-1]["reason_code"], "question_repeated")
        self.assertEqual([call["request"]["role"] for call in repo.calls()], ["explore", "explore"],
                         "an identical question is rejected without another automatic answer")
        self.assertFalse((out / "result.patch").exists())

    def test_latest_answer_is_question_response_without_duplicate_decision(self):
        questions = [
            {"status": "question", "question": "First choice?", "choices": [{"id": "a", "label": "A"}]},
            {"status": "question", "question": "Second choice?", "choices": [{"id": "b", "label": "B"}]},
            {"status": "ok", "findings": ["both answers received"]},
        ]
        repo = self.fixture(explore=questions)
        _, _, prepared, task, config = repo.prepare(config=base_config(question_timeout=30))
        out = repo.root / "out"
        process = repo.run_background("out", prepared=prepared, task=task, config=config, interactive=True)
        self.addCleanup(lambda: process.poll() is None and process.kill())
        self.assertTrue(wait_for(out / "question.json"))
        first = json.loads((out / "question.json").read_text())
        self.assertEqual(repo.answer("out", first["id"], {"choiceId": "a"}).returncode, 0)
        deadline = time.monotonic() + 10
        second = first
        while time.monotonic() < deadline:
            try:
                second = json.loads((out / "question.json").read_text())
            except FileNotFoundError:
                time.sleep(0.01)
                continue
            if second["id"] != first["id"]:
                break
            time.sleep(0.01)
        self.assertNotEqual(second["id"], first["id"])
        self.assertEqual(second["question"], "Second choice?")
        self.assertEqual(repo.answer("out", second["id"], {"choiceId": "b"}).returncode, 0)
        _, stderr = process.communicate(timeout=60)
        self.assertEqual(process.returncode, 0, stderr)
        explores = [call["request"]["package"] for call in repo.calls() if call["request"]["role"] == "explore"]
        self.assertEqual(explores[-1]["question_response"]["id"], second["id"])
        self.assertEqual(explores[-1]["question_response"]["response"], {"choiceId": "b"})
        self.assertFalse(any(item["id"] == second["id"] for item in explores[-1]["decisions"]))
        self.assertTrue(any(item["id"] == first["id"] and item["response"] == {"choiceId": "a"}
                            for item in explores[-1]["decisions"]))

    def test_mini_reject_repairs_then_replays_before_strong_review(self):
        broken = CODE_TEXT + "# MINI_REVIEW_REPAIR_MARKER\n"
        scenario = happy_scenario(
            code=[{"status": "ok", "files": [{"path": "slug.py", "text": broken}]},
                  {"status": "ok", "files": [{"path": "slug.py", "text": CODE_TEXT}]}],
            mini_review=[{"status": "reject", "reason": "Trim and collapse separators", "repair_paths": ["slug.py"]},
                         {"status": "approve", "reason": "repaired candidate is focused"}],
        )
        repo = self.fixture(**scenario)
        _, _, prepared, task, config = repo.prepare()
        result = repo.run("out", prepared=prepared, task=task, config=config)
        self.assertEqual(result.returncode, 0, result.stderr)
        calls = repo.calls()
        roles = [call["request"]["role"] for call in calls]
        self.assertEqual(roles[:3], ["explore", "plan", "plan_review"])
        self.assertCountEqual(roles[3:5], ["code", "tests"], "the two initial authors may complete in either order")
        self.assertEqual(roles[-4:], ["mini_review", "code", "mini_review", "review"])
        mini_calls = [call for call in calls if call["request"]["role"] == "mini_review"]
        for call in mini_calls:
            package = call["request"]["package"]
            self.assertNotIn("candidate_attempt", package)
            self.assertNotIn("acceptance", package, "mini review cannot receive its own verdict in advance")
        repair = calls[6]["request"]["package"]["repair"]
        self.assertEqual(repair["status"], "mini_reject")
        first_patch = mini_calls[0]["request"]["package"]["patch"]
        fresh_patch = mini_calls[1]["request"]["package"]["patch"]
        strong_patch = calls[-1]["request"]["package"]["patch"]
        result_patch = (repo.root / "out/result.patch").read_bytes().decode()
        self.assertIn("MINI_REVIEW_REPAIR_MARKER", first_patch)
        self.assertNotIn("MINI_REVIEW_REPAIR_MARKER", fresh_patch)
        self.assertEqual(fresh_patch, strong_patch)
        self.assertEqual(strong_patch, result_patch)
        replay = calls[-1]["request"]["package"]["acceptance"]
        self.assertEqual(replay, {"revision": 1, "candidate_attempt": 2, "replay": "ok", "mini_review": "approve"})
        self.assertNotIn("candidate_attempt", calls[-1]["request"]["package"])
        rows = journal(repo.root / "out")
        accepted = [row for row in rows if row.get("event") == "finished" and row.get("stage") == "mini_review"]
        self.assertEqual([row["status"] for row in accepted], ["reject", "approve"])
        replay_rows = [row for row in rows if row.get("stage") == "replay" and row.get("event") == "finished"]
        self.assertEqual([(row["revision"], row.get("candidate_attempt"), row["status"]) for row in replay_rows],
                         [(1, 1, "ok"), (1, 2, "ok")])
        self.assertTrue((repo.root / "out/result.patch").read_bytes())

    def test_ask_after_contract_analysis_includes_amended_text_and_document(self):
        repo = self.fixture()
        scenario = happy_scenario(review=[
            {"status": "approve", "reason": "initial candidate", "_touch": "before-contract", "_wait_for": "release-first"},
            {"status": "approve", "reason": "revised candidate", "_touch": "after-contract", "_wait_for": "release-final"},
        ])
        scenario["amend_analysis"] = [
            {"status": "question", "question": "Change the signature?", "choices": [{"id": "no", "label": "Keep it"}]},
            {"status": "ok", "effect": "contract", "paths": ["slug.py"], "checkIds": [],
             "_touch": "decision-pending", "_wait_for": "confirm-decision"},
        ]
        scenario["ask"] = {"status": "ok", "answer": "Уточнение учтено в текущем плане."}
        repo.scenario(scenario)
        _, receipt, prepared, task, config = repo.prepare(config=base_config(question_timeout=30))
        self.assertTrue(receipt["ready"], receipt)
        process = repo.run_background("out", prepared=prepared, task=task, config=config, interactive=True)
        self.addCleanup(lambda: process.poll() is None and process.kill())
        try:
            self.assertTrue(wait_for(repo.log / "before-contract"), "the initial candidate reaches review")
            document = io.BytesIO()
            with zipfile.ZipFile(document, "w") as archive:
                archive.writestr("[Content_Types].xml", '<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"/>')
                archive.writestr("_rels/.rels", '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"/>')
                archive.writestr("word/document.xml", '<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>AMENDED_DOCUMENT_7F28_MARKER</w:t></w:r></w:p></w:body></w:document>')
            amendment_text = "CONTRACT_TEXT_7F28: сохранить сигнатуру и убрать повторные разделители"
            materials = self.bundle(repo, [("clarification.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", document.getvalue())], text=amendment_text)
            out = repo.root / "out"
            amendment = subprocess.run([FLOW, "amend", "--out", str(out), "--id", "contract-before-ask", "--bundle", str(materials)],
                                       capture_output=True, text=True, env=repo.env(), timeout=20)
            self.assertEqual(amendment.returncode, 0, amendment.stdout + amendment.stderr)
            self.assertEqual(json.loads(amendment.stdout)["status"], "queued")
            (repo.log / "release-first").touch()
            self.assertTrue(wait_for(out / "question.json"))
            pending = json.loads((out / "question.json").read_text())
            self.assertEqual(pending["question"], "Change the signature?")
            self.assertEqual(repo.answer("out", pending["id"], {"text": SENTINEL}).returncode, 0)
            self.assertTrue(wait_for(repo.log / "decision-pending"))
            self.assertIn(SENTINEL, json.dumps(repo.calls()[-1]["request"]))
            analysis_packages = [call["request"]["package"] for call in repo.calls()
                                 if call["request"]["role"] == "amend_analysis"]
            current_context = [package for package in analysis_packages
                               if amendment_text in json.dumps(package, ensure_ascii=False)]
            self.assertTrue(current_context)
            latest = current_context[-1]
            self.assertEqual(json.dumps(latest, ensure_ascii=False).count(amendment_text), 1,
                             "the current clarification text appears once in its analysis context")
            self.assertNotIn(latest["amendment"]["id"],
                             [item["id"] for item in latest.get("prior_amendments", [])])
            before = subprocess.run([FLOW, "ask", "--out", str(out), "--id", "before-decision", "--bundle",
                                     str(self.bundle(repo, text="What changed?")), "--config", str(config)],
                                    capture_output=True, text=True, env=repo.env(), timeout=20)
            self.assertEqual(before.returncode, 0, before.stderr)
            self.assertEqual(repo.calls()[-1]["request"]["role"], "ask")
            self.assertNotIn(SENTINEL, json.dumps(repo.calls()[-1]))
            self.assertFalse(any(row["stage"] == "revision" for row in journal(out)))
            (repo.log / "confirm-decision").touch()
            self.assertTrue(wait_for(repo.log / "after-contract"), "the revised candidate reaches review before publication")
            rows_before = journal(out)
            analyzed = [r for r in rows_before if r["stage"] == "amendment" and r.get("status") == "analyzed"]
            self.assertEqual([(r["amendment_id"], r["effect"], r["compatible"]) for r in analyzed], [("contract-before-ask", "contract", True)])
            self.assertFalse(any(r["stage"] == "publish" for r in rows_before))
            inbox_before = (out / ".amend-inbox.json").read_bytes()
            question = self.bundle(repo, text="Какие новые требования уже учтены?")
            answer = subprocess.run([FLOW, "ask", "--out", str(out), "--id", "ask-after-contract", "--bundle", str(question), "--config", str(config)],
                                   capture_output=True, text=True, env=repo.env(), timeout=20)
            self.assertEqual(answer.returncode, 0, answer.stdout + answer.stderr)
            self.assertEqual(json.loads(answer.stdout), {"id": "ask-after-contract", "answer": scenario["ask"]["answer"]})
            self.assertEqual((out / ".amend-inbox.json").read_bytes(), inbox_before, "asking does not reserve or modify an amendment")
            self.assertEqual(journal(out), rows_before, "asking does not modify the workflow evidence")
            ask_calls = [c["request"] for c in repo.calls() if c["request"]["role"] == "ask"]
            self.assertEqual(len(ask_calls), 2)
            package = ask_calls[-1]["package"]
            self.assertEqual(package["amendment"]["decision"]["response"], {"text": SENTINEL})
            self.assertNotIn(SENTINEL, json.dumps(package.get("decisions")))
            self.assertNotIn(SENTINEL, (out / "journal.jsonl").read_text())
            request = json.dumps(ask_calls[-1], ensure_ascii=False)
            for material in [amendment_text, "AMENDED_DOCUMENT_7F28_MARKER"]:
                with self.subTest(material=material):
                    self.assertIn(material, request)
        finally:
            (repo.log / "release-first").touch()
            (repo.log / "confirm-decision").touch()
            (repo.log / "release-final").touch()
            _, stderr = process.communicate(timeout=60)
        self.assertEqual(process.returncode, 0, stderr)
        self.assertEqual(journal(out)[-1]["answers"], 1)
        self.assertEqual(journal(repo.root / "out")[-1]["amendment_ids"], ["contract-before-ask"])

    def test_auto_does_not_expand_scope_or_transfer_secret_sources(self):
        secret = b"def slugify(value):\n    password = 'abcdefghijklmnop123456'\n"
        repo = self.fixture(files={"slug.py": secret, ".env": b"PRIVATE_HOST_STATE"})
        for i, target in enumerate(["slug.py", ".env", "unknown_feature"]):
            with self.subTest(target=target):
                result, receipt, prepared, task, config = repo.prepare(config=self.auto_config(), task="Исправь " + target, extra=["--auto"])
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertTrue(receipt["ready"], receipt)
                self.assertEqual(repo.calls(), [])
                repo.scenario(happy_scenario(explore={"status": "ok", "findings": ["selected"],
                    "read": [target], "code": [target], "tests": ["tests/test_slug.py"]}))
                run = repo.run("refused-%d" % i, prepared=prepared, task=task, config=config)
                self.assertEqual(run.returncode, 2, run.stderr)
                self.assertFalse((repo.root / ("refused-%d" % i) / "result.patch").exists())
                self.assertEqual([c["request"]["role"] for c in repo.calls()], ["explore"])
                self.assertNotIn("abcdefghijklmnop123456", json.dumps(repo.calls()))
                self.assertNotIn("PRIVATE_HOST_STATE", json.dumps(repo.calls()))
                repo.scenario(happy_scenario())

    def test_explorer_repeated_requests_finish_with_selection_without_empty_loop(self):
        for action in [{"status": "search", "queries": ["slugify"]},
                       {"status": "read", "paths": ["slug.py"]}]:
            with self.subTest(action=action["status"]):
                repo = self.fixture(name=action["status"], files={"slug.py": SOURCE.encode(), "other.txt": b"unrelated"},
                                    explore={**action, "_select_on_final": True})
                result, receipt, prepared, task, config = repo.prepare(
                    config=base_config(automatic={"roots": ["."]}), extra=["--auto"])
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertTrue(receipt["ready"], receipt)
                self.assertEqual(repo.calls(), [], "discovery starts inside run, not prepare")
                run = repo.run("out", prepared=prepared, task=task, config=config)
                self.assertEqual(run.returncode, 0, run.stderr)
                calls = [c["request"] for c in repo.calls() if c["request"]["role"] == "explore"]
                self.assertLessEqual(len(calls), 4, "identical requests must not consume the full exploration budget")
                self.assertEqual(calls[-1]["package"]["remaining_requests"], 0)
                self.assertTrue((repo.root / "out/result.patch").is_file(), "the final selection continues the workflow")

    def test_ask_sees_two_answers_before_plan_and_after_revision_change(self):
        repo = self.fixture()
        plan = happy_scenario()["plan"]
        scenario = happy_scenario(plan=[
            {"status": "question", "question": "First product choice?", "choices": [{"id": "a", "label": "First"}]},
            {"status": "question", "question": "Second product choice?", "choices": [{"id": "b", "label": "Second"}]},
            {**plan, "_touch": "revised-plan-pending", "_wait_for": "release-plan"},
        ])
        scenario["amend_analysis"] = {"status": "ok", "effect": "contract", "paths": ["slug.py"], "checkIds": [],
                                      "_wait_for": "release-answers"}
        scenario["ask"] = {"status": "ok", "answer": "Both product decisions are available."}
        repo.scenario(scenario)
        _, receipt, prepared, task, config = repo.prepare(config=base_config(question_timeout=30))
        out = repo.root / "out"
        process = repo.run_background("out", prepared=prepared, task=task, config=config, interactive=True)
        def ask_and_check(ident):
            question = self.bundle(repo, text="What did I choose?")
            answer = subprocess.run([FLOW, "ask", "--out", str(out), "--id", ident, "--bundle", str(question),
                                     "--config", str(config)], capture_output=True, text=True, env=repo.env(), timeout=20)
            self.assertEqual(answer.returncode, 0, answer.stdout + answer.stderr)
            request = [c["request"] for c in repo.calls() if c["request"]["role"] == "ask"][-1]
            decisions = request["package"].get("decisions", [])
            self.assertEqual(len(decisions), 2, "successful answers are available without an approved plan")
            self.assertEqual([d["response"] for d in decisions], [{"text": "FIRST_CHOICE_7F28"}, {"text": "SECOND_CHOICE_7F28"}])
            self.assertIsNone(request["package"].get("approved_plan"), "an old plan cannot masquerade as current")
            return request["package"]["revision"]
        try:
            self.assertTrue(wait_for(out / "question.json"))
            first = json.loads((out / "question.json").read_text())
            self.assertEqual(repo.answer("out", first["id"], {"text": "FIRST_CHOICE_7F28"}).returncode, 0)
            deadline = time.monotonic() + 30
            while time.monotonic() < deadline:
                if (out / "question.json").exists():
                    second = json.loads((out / "question.json").read_text())
                    if second["id"] != first["id"]:
                        break
                time.sleep(0.02)
            else:
                self.fail("second product question was not published")
            for i in range(2):
                self.assertEqual(repo.amend("out", "decision-delta-%d" % i, "Clarify the product contract %d" % i).returncode, 0)
            self.assertEqual(repo.answer("out", second["id"], {"text": "SECOND_CHOICE_7F28"}).returncode, 0)
            self.assertEqual(ask_and_check("immediate-answer"), 1)
            (repo.log / "release-answers").touch()
            self.assertTrue(wait_for(repo.log / "revised-plan-pending"))
            self.assertEqual(ask_and_check("after-revision"), 3)
            self.assertEqual(len([r for r in journal(out) if r["stage"] == "revision"]), 2)
            self.assertFalse(any(r["stage"] == "plan_review" for r in journal(out)))
            self.assertNotIn("SECOND_CHOICE_7F28", (out / "journal.jsonl").read_text())
        finally:
            (repo.log / "release-answers").touch()
            (repo.log / "release-plan").touch()
            _, stderr = process.communicate(timeout=90)
        self.assertEqual(process.returncode, 0, stderr)

    @unittest.skipUnless(sys.platform == "darwin", "macOS sandbox contract")
    def test_node_preflight_and_real_isolated_tests_red_then_green(self):
        source = b"module.exports = value => value;\n"
        fixed = "module.exports = value => value.trim();\n"
        tests = (
            "const test = require('node:test');\n"
            "const assert = require('node:assert/strict');\n"
            "const fs = require('node:fs');\n"
            "const {spawnSync} = require('node:child_process');\n"
            "const trim = require('./main.cjs');\n"
            "test('trim', () => assert.equal(trim(' x '), 'x'));\n"
            "test('sandbox', () => {\n"
            "  assert.equal(process.env.OPENSSL_CONF, '/dev/null');\n"
            "  assert.ok(require('node:os').hostname().length > 0);\n"
            "  assert.throws(() => fs.readFileSync('/etc/hosts'));\n"
            "  assert.throws(() => fs.readFileSync('/etc/ssl/openssl.cnf'));\n"
            "  assert.ok(spawnSync(process.execPath, ['-e', 'process.exit(0)']).error);\n"
            "});\n"
        )
        repo = self.fixture(files={"main.cjs": source},
            red_advisor={"author": "code", "repair_paths": ["main.cjs"]},
            code=[{"status": "ok", "files": [{"path": "main.cjs", "text": source.decode()}]},
                  {"status": "ok", "files": [{"path": "main.cjs", "text": fixed}]}],
            tests={"status": "ok", "files": [{"path": "main.test.cjs", "text": tests}]})
        config = self.red_profile()
        config["checks"] = [{"argv": ["node", "--test", "--test-isolation=none"], "red_exit_codes": [1]}]
        selection = {"input_paths": ["main.cjs"], "write_paths": {"code": ["main.cjs"], "tests": ["main.test.cjs"]}, "scenario": "default"}
        result, receipt, prepared, task, profile = repo.prepare(config=config, selection=selection, task="Trim main.cjs and add main.test.cjs")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(receipt["ready"], "the trusted direct Node preflight must run in its actual sandbox")
        self.assertEqual(repo.calls(), [])
        run = repo.run("out", prepared=prepared, task=task, config=profile)
        self.assertEqual(run.returncode, 0, run.stderr)
        checks = [r for r in journal(repo.root / "out") if r["stage"] == "check:1" and r["event"] == "finished"]
        self.assertEqual([(r["status"], r["exit_code"]) for r in checks], [("red", 1), ("ok", 0)])
        self.assertTrue((repo.root / "out/result.patch").is_file())
        repair = next(c["request"]["package"]["repair"] for c in repo.calls()
                      if "repair" in c["request"]["package"])
        self.assertIn("argv", repair["check"])
        self.assertEqual(repair["check"]["argv"], ["node", "--test", "--test-isolation=none"])
        self.assertEqual(repair["check"]["exit_code"], 1)
        self.assertNotIn("stdout", repair["check"])
        self.assertNotIn("stderr", repair["check"])
        advisor = next(c["request"] for c in repo.calls() if c["request"]["role"] == "red_advisor")
        self.assertEqual(advisor["package"]["check"], {"id": "check:1", "exit_code": 1})
        for call in repo.calls():
            package = call["request"]["package"]
            if "checks" in package:
                for check in package["checks"]:
                    self.assertNotIn("stdout", check, "raw Node output is not sent to models")
                    self.assertNotIn("stderr", check)
        for argv in [["node", "--test"], ["node", "--test", "--test-isolation=none", "--eval", "0"]]:
            with self.subTest(argv=argv):
                result, refused, _, _, _ = repo.prepare(config=base_config(checks=[{"argv": argv, "red_exit_codes": []}]), selection=selection)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertFalse(refused["ready"])
                self.assertEqual(refused["issue"], "incompatible")

    @unittest.skipUnless(sys.platform == "darwin", "macOS sandbox contract")
    def test_node_zero_discovered_tests_cannot_publish_candidate(self):
        source = "module.exports = value => value;\n"
        tests = (
            "const test = require('node:test');\n"
            "const assert = require('node:assert/strict');\n"
            "const trim = require('./main.cjs');\n"
            "test('trim', () => assert.equal(trim(' x '), 'x'));\n"
        )
        repo = self.fixture(files={"main.cjs": source.encode()},
            code={"status": "ok", "files": [{"path": "main.cjs", "text": source + "\n"}]},
            tests={"status": "ok", "files": [{"path": "verify.cjs", "text": tests}]})
        config = base_config(checks=[{"argv": ["node", "--test", "--test-isolation=none"], "red_exit_codes": [1]}])
        selection = {"input_paths": ["main.cjs"], "write_paths": {"code": ["main.cjs"], "tests": ["verify.cjs"]}, "scenario": "default"}
        result, receipt, prepared, task, profile = repo.prepare(config=config, selection=selection,
            task="Trim main.cjs and add the regression in verify.cjs")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(receipt["ready"], "an empty compatibility probe is still allowed")
        self.assertEqual(repo.calls(), [])
        run = repo.run("out", prepared=prepared, task=task, config=profile)
        self.assertNotEqual(run.returncode, 0, "Node exit zero without discovered tests cannot verify a candidate")
        out = repo.root / "out"
        self.assertFalse((out / "result.patch").exists())
        checks = [r for r in journal(out) if r["stage"] == "check:1" and r["event"] == "finished"]
        self.assertTrue(checks, "the actual candidate check must run after preflight")
        self.assertFalse(any(r["status"] == "ok" for r in checks))
        self.assertNotIn("review", [c["request"]["role"] for c in repo.calls()])

    @unittest.skipUnless(sys.platform == "darwin", "macOS sandbox contract")
    def test_node_uses_last_complete_summary_with_trailing_exit_output(self):
        source = "module.exports = value => value;\n"
        fixed = "module.exports = value => value.trim();\n"
        trailer = "NODE_EXIT_OUTPUT_PRIVATE_MARKER"
        early_summary = "\n".join(["ℹ tests 1", "ℹ suites 0", "ℹ pass 1", "ℹ fail 0",
                                   "ℹ cancelled 0", "ℹ skipped 0", "ℹ todo 0", "ℹ duration_ms 1"])
        for name, body, succeeds in [
            ("exit-output", "test('trim', () => assert.equal(trim(' x '), 'x'));\n"
             + "process.on('exit', () => console.log(" + json.dumps(trailer) + "));\n", True),
            ("early-summary", "console.log(" + json.dumps(early_summary) + ");\n"
             + "test('trim', {skip: true}, () => assert.equal(trim(' x '), 'x'));\n", False),
        ]:
            with self.subTest(case=name):
                tests = ("const test = require('node:test');\n"
                         "const assert = require('node:assert/strict');\n"
                         "const trim = require('./main.cjs');\n" + body)
                repo = self.fixture(name=name, files={"main.cjs": source.encode()},
                    code={"status": "ok", "files": [{"path": "main.cjs", "text": fixed}]},
                    tests={"status": "ok", "files": [{"path": "main.test.cjs", "text": tests}]})
                config = base_config(checks=[{"argv": ["node", "--test", "--test-isolation=none"], "red_exit_codes": [1]}])
                selection = {"input_paths": ["main.cjs"], "write_paths": {"code": ["main.cjs"], "tests": ["main.test.cjs"]}, "scenario": "default"}
                result, receipt, prepared, task, profile = repo.prepare(config=config, selection=selection,
                    task="Trim main.cjs and test main.test.cjs")
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertTrue(receipt["ready"], "empty preflight remains a compatibility probe")
                run = repo.run("out", prepared=prepared, task=task, config=profile)
                out = repo.root / "out"
                checks = [r for r in journal(out) if r["stage"] == "check:1" and r["event"] == "finished"]
                self.assertEqual(len(checks), 1)
                if succeeds:
                    self.assertEqual(run.returncode, 0, "ordinary exit output must not invalidate passing tests")
                    self.assertEqual(checks[0]["status"], "ok")
                    self.assertEqual(checks[0]["exit_code"], 0)
                    self.assertTrue((out / "result.patch").is_file())
                else:
                    self.assertNotEqual(run.returncode, 0, "an earlier successful summary cannot override zero actually passed tests")
                    self.assertEqual(checks[0]["status"], "unknown")
                    self.assertEqual(checks[0]["summary"], "Node did not confirm any passing tests")
                    self.assertFalse((out / "result.patch").exists())
                for call in repo.calls():
                    package = call["request"]["package"]
                    reports = package.get("checks", [])
                    for report in reports:
                        self.assertNotIn("stdout", report, "raw Node output must not reach models")
                        self.assertNotIn("stderr", report)

    def test_auto_prepare_accounts_for_first_explorer_path_hints(self):
        config = base_config(automatic={"roots": ["."]}, limits={"files": 8, "input_bytes": 4096,
            "output_bytes": 2097152, "plan_retries": 1, "repair_retries": 1})
        small = self.fixture(name="small-index")
        result, receipt, prepared, _, _ = small.prepare(config=config, task="Improve word normalization", extra=["--auto"])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(receipt["ready"], "the same task and profile fit with a small index")
        self.assertTrue(prepared.exists())
        self.assertEqual(small.calls(), [])
        files = {"modules/module_%03d_%s.py" % (i, "x" * 64): SOURCE.encode() for i in range(90)}
        large = self.fixture(name="large-index", files=files)
        result, receipt, prepared, _, _ = large.prepare(config=config, task="Improve word normalization", extra=["--auto"])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(receipt["ready"], "path hints make the actual first Explorer request exceed 4096 bytes")
        self.assertEqual(receipt["issue"], "limit")
        self.assertFalse(prepared.exists())
        self.assertEqual(large.calls(), [], "oversized discovery must be refused before any model call")

    # Результат prepare

    def test_prepare_reports_new_paths_and_a_ready_receipt(self):
        repo = self.fixture()
        result, receipt, prepared, _, _ = repo.prepare()

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(receipt["version"], 1)
        self.assertTrue(receipt["ready"], receipt)
        self.assertEqual(receipt["issue"], "")
        self.assertEqual(receipt["scenario"], "default")
        self.assertRegex(receipt["head"], r"^[a-f0-9]{40}$")
        self.assertEqual(receipt["new_paths"], ["tests/test_slug.py"])
        self.assertEqual(receipt["write_paths"], {"code": ["slug.py"], "tests": ["tests/test_slug.py"]})
        self.assertEqual(receipt["input_paths"], ["slug.py"])
        self.assertGreater(receipt["input_bytes"], 0)
        self.assertNotIn("digest", receipt)
        self.assertEqual(stat.S_IMODE(prepared.stat().st_mode), 0o600)
        self.assertEqual(repo.calls(), [], "preparation never starts a role")

    def test_prepare_refuses_ambiguous_paths_without_starting_roles(self):
        files = {"slug.py": SOURCE.encode("utf-8"),
                 "test_slug.py": b"import unittest\n",
                 "tests/test_slug.py": b"import unittest\n"}
        repo = self.fixture(files=files)
        result, receipt, prepared, _, _ = repo.prepare(task="Update slug.py.\n")

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(receipt["ready"])
        self.assertEqual(receipt["issue"], "paths")
        self.assertNotIn("digest", receipt)
        self.assertFalse(prepared.exists(), "no confirmation is possible for an ambiguous selection")
        self.assertEqual(repo.calls(), [])

        unknown, receipt, prepared, _, _ = repo.prepare(task="Update missing.py.\n")
        self.assertEqual(unknown.returncode, 0, unknown.stderr)
        self.assertFalse(receipt["ready"], "an unknown path is never suggested automatically")
        self.assertNotIn("missing.py", receipt["write_paths"]["code"] + receipt["write_paths"]["tests"])
        self.assertEqual(receipt["issue"], "paths")
        self.assertFalse(prepared.exists())
        self.assertEqual(repo.calls(), [])

    def test_prepared_run_publishes_a_patch_that_replays_to_the_checked_bytes(self):
        repo = self.fixture()
        (repo.repo / "slug.py").write_bytes(SOURCE.encode())
        _, receipt, prepared, task, config = repo.prepare()
        self.assertEqual((repo.repo / "slug.py").read_bytes(), SOURCE.encode())
        self.assertFalse((repo.repo / "tests").exists())

        result = repo.run("out", prepared=prepared, task=task, config=config, patch_only=False)

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "")
        out = repo.root / "out"
        patch = (out / "result.patch").read_bytes()
        self.assertTrue(patch)
        replay = repo.root / "replay"
        replay.mkdir()
        (replay / "slug.py").write_text(SOURCE, encoding="utf-8")
        subprocess.run([GIT, "apply", "--no-index", "--whitespace=nowarn", "-p1", "-"],
                       cwd=replay, input=patch, check=True, capture_output=True)
        self.assertEqual((replay / "slug.py").read_text(encoding="utf-8"), CODE_TEXT)
        self.assertEqual((replay / "tests/test_slug.py").read_text(encoding="utf-8"), TESTS_TEXT)
        for name in ("slug.py", "tests/test_slug.py"):
            self.assertEqual((repo.repo / name).read_bytes(), (replay / name).read_bytes())

        rows = journal(out)
        self.assertEqual([row["stage"] for row in rows if row["event"] == "started" and row["stage"] in ROLES],
                         ROLES, "one fresh attempt per role, in order")
        calls = repo.calls()
        roles = [call["request"]["role"] for call in calls]
        self.assertEqual(sorted(roles), sorted(ROLES), "one call per role")
        self.assertEqual(roles[:3], ["explore", "plan", "plan_review"])
        self.assertEqual(set(roles[3:5]), {"code", "tests"}, "authors start together")
        for call in calls:
            role = call["request"]["role"]
            argv = call["argv"]
            self.assertEqual(argv[argv.index("--provider") + 1], "fixture")
            self.assertEqual(argv[argv.index("--model") + 1], "model-" + role)

    def test_prepared_run_refuses_stale_head_and_accepts_fresh_preparation(self):
        repo = self.fixture(drift={"slug.py": (SOURCE + "# moved on\n").encode("utf-8")})
        _, receipt, prepared, task, config = repo.prepare()

        git(repo.repo, "update-ref", "refs/heads/main", repo.drift_sha)
        stale = repo.run("out-head", prepared=prepared, task=task, config=config)
        self.assertEqual(stale.returncode, 3, stale.stderr)
        self.assertFalse((repo.root / "out-head").exists(), "a drifted HEAD never reaches the journal")
        self.assertEqual(repo.calls(), [])

        _, fresh, fresh_prepared, fresh_task, fresh_config = repo.prepare()
        accepted = repo.run("out-ok", prepared=fresh_prepared, task=fresh_task, config=fresh_config)
        self.assertEqual(accepted.returncode, 0, accepted.stderr)
        self.assertTrue((repo.root / "out-ok" / "result.patch").is_file())

    # Доверенные проверки до запуска ролей

    def test_incompatible_check_stops_both_entrypoints_before_roles(self):
        repo = self.fixture()
        incompatible = base_config(checks=[{"argv": ["python", "-I", "-B", "-c", CHECK_SCRIPT], "red_exit_codes": []}])
        result, receipt, prepared, _, config = repo.prepare(config=incompatible)

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(receipt["ready"])
        self.assertEqual(receipt["issue"], "incompatible")
        self.assertFalse(prepared.exists(), "an incompatible probe never yields a confirmable receipt")
        self.assertEqual(repo.calls(), [])

        missing = base_config(checks=[{"argv": ["flow-missing-check-binary"], "red_exit_codes": []}])
        result, receipt, _, _, _ = repo.prepare(config=missing)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(receipt["issue"], "check")
        self.assertEqual(repo.calls(), [])

        direct = repo.run("out-direct", task=repo.private("task-direct.md", TASK),
                          config=repo.config(direct_config(checks=incompatible["checks"])))
        self.assertEqual(direct.returncode, 3, direct.stderr)
        self.assertFalse((repo.root / "out-direct").exists())
        self.assertEqual(repo.calls(), [], "the preserved direct run also refuses before stages")

    def test_red_check_repairs_with_delta_only(self):
        repo = self.fixture(red_advisor={"author": "code", "repair_paths": ["slug.py"]},
                            code=[{"status": "ok", "files": [{"path": "slug.py", "text": UNFIXED_TEXT}]},
                                  {"status": "ok", "files": [{"path": "slug.py", "text": CODE_TEXT}]}])
        _, receipt, prepared, task, config = repo.prepare(config=self.red_profile())

        result = repo.run("out", prepared=prepared, task=task, config=config)

        self.assertEqual(result.returncode, 0, result.stderr)
        rows = journal(repo.root / "out")
        checks = [row for row in rows if row["stage"] == "check:1" and row["event"] == "finished"]
        self.assertEqual([row["status"] for row in checks], ["red", "ok"], "only a configured RED exit repairs")
        self.assertEqual([row["candidate_attempt"] for row in checks], [1, 2])

        calls = repo.calls()
        usage = rows[-1]["pi_usage"]
        self.assertEqual(usage["calls"], len(calls))
        self.assertEqual(usage["repair_usage"], {"calls": 1, "measured": 0, "tokens": 0})
        self.assertEqual(usage["advisors"], 1, "RED advisor counts as a call, not a workflow stage")
        self.assertEqual(usage["corrections"], 0)
        self.assertEqual(usage["tokens"], 0)
        self.assertTrue(usage["partial"])
        repaired = [call for call in calls if call["request"]["role"] == "code"][-1]
        package = repaired["request"]["package"]
        self.assertIn("repair", package)
        self.assertEqual(package["repair"]["status"], "red")
        check = package["repair"]["check"]
        self.assertTrue({"argv", "exit_code", "stdout", "stderr"} <= check.keys(), check)
        self.assertEqual(check["argv"], base_config()["checks"][0]["argv"])
        self.assertEqual(check["exit_code"], 4)
        self.assertEqual(check["stdout"], "")
        self.assertIn("AssertionError", check["stderr"])
        advisor = next(c["request"] for c in calls if c["request"]["role"] == "red_advisor")
        self.assertEqual(advisor["package"]["check"], {"id": "check:1", "exit_code": 4})

        self.assertEqual([file["path"] for file in package["implementation"]["files"]],
                         ["tests/test_slug.py"],
                         "a repair gets exactly the changed and new texts relative to the baseline")
        self.assertNotIn("baseline", package["implementation"], "the candidate never re-sends the baseline")
        self.assertEqual(len(package["baseline"]["files"]), 1, "the baseline is handed over once in the package")
        self.assertEqual(package["write_paths"], ["slug.py"])
        self.assertNotIn("tests", [call["request"]["role"] for call in calls if "repair" in call["request"]["package"]])

    def red_profile(self, authorized=True, role="review"):
        profile = base_config()
        if authorized:
            profile["roles"][role] = {"provider": "openai-codex", "model": "gpt-6.3-astra", "thinking": "medium"}
        return profile

    def test_joint_red_selects_only_the_authorized_owner_and_rechecks(self):
        bad_tests = TESTS_TEXT.replace('"hello-world")', '"incorrect")', 1)
        for owner, initial, repaired, target in [
            ("code", UNFIXED_TEXT, CODE_TEXT, "slug.py"),
            ("tests", bad_tests, TESTS_TEXT, "tests/test_slug.py"),
        ]:
            with self.subTest(owner=owner):
                repo = self.fixture(name=owner, **{
                    owner: [{"status": "ok", "files": [{"path": target, "text": initial}]},
                            {"status": "ok", "files": [{"path": target, "text": repaired}]}],
                    "red_advisor": {"author": owner, "repair_paths": [target]},
                })
                # Если red_advisor уже может видеть изменения, разрешенное вложение
                # не должно блокировать его вызов. Само вложение ему не передаем
                bundle = self.bundle(repo, [("note.txt", "text/plain", b"ATTACHMENT_NOT_FOR_ADVISOR"),
                    ("pixel.png", "image/png", base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"))])
                profile = self.red_profile(role="review" if owner == "code" else "mini_review")
                _, receipt, prepared, task, config = repo.prepare(config=profile, extra=["--bundle", str(bundle)])
                self.assertTrue(receipt["ready"], receipt)
                result = repo.run("out", prepared=prepared, task=task, config=config, extra=["--bundle", str(bundle)])
                self.assertEqual(result.returncode, 0, result.stderr)
                calls = repo.calls()
                advice = [c for c in calls if c["request"]["role"] == "red_advisor"]
                self.assertEqual(len(advice), 1)
                self.assertEqual(advice[0]["argv"][advice[0]["argv"].index("--model") + 1], "gpt-6.3-astra")
                self.assertEqual(advice[0]["argv"][advice[0]["argv"].index("--thinking") + 1], "medium")
                payload = json.dumps(advice[0]["request"])
                self.assertNotIn("ATTACHMENT_NOT_FOR_ADVISOR", payload)
                self.assertNotIn(str(repo.root), payload)
                self.assertEqual(advice[0]["images"], [])
                pack = advice[0]["request"]["package"]
                self.assertIn("implementation", pack)
                self.assertIn("plan", pack)
                self.assertNotIn("stdout", pack["check"])
                self.assertNotIn("stderr", pack["check"])
                repairs = [c["request"] for c in calls if "repair" in c["request"]["package"]]
                self.assertEqual([r["role"] for r in repairs], [owner])
                self.assertEqual(repairs[0]["package"]["write_paths"], [target])
                rows = journal(repo.root / "out")
                checks = [r for r in rows if r["stage"] == "check:1" and r["event"] == "finished"]
                self.assertEqual([r["status"] for r in checks], ["red", "ok"])
                self.assertIn("review", [c["request"]["role"] for c in calls])
                replay = repo.root / "replay"
                replay.mkdir()
                (replay / "slug.py").write_text(SOURCE)
                subprocess.run([GIT, "apply", "--no-index", "-p1", "-"], cwd=replay,
                               input=(repo.root / "out/result.patch").read_bytes(), check=True, capture_output=True)
                self.assertEqual((replay / "slug.py").read_text(), CODE_TEXT)
                self.assertEqual((replay / "tests/test_slug.py").read_text(), TESTS_TEXT)

    def test_joint_red_without_authorized_candidate_recipient_never_transfers(self):
        repo = self.fixture(code={"status": "ok", "files": [{"path": "slug.py", "text": UNFIXED_TEXT}]},
                            red_advisor={"author": "code", "repair_paths": ["slug.py"]})
        _, receipt, prepared, task, config = repo.prepare(config=self.red_profile(False))
        self.assertTrue(receipt["ready"], receipt)
        result = repo.run("out", prepared=prepared, task=task, config=config)
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("red_advisor", [c["request"]["role"] for c in repo.calls()])
        self.assertEqual(journal(repo.root / "out")[-1].get("reason_code"), "repair_reviewer_missing")
        self.assertFalse((repo.root / "out/result.patch").exists())

    def test_joint_red_ambiguous_or_foreign_owner_stops_without_repair(self):
        for index, advice in enumerate([
            {"author": "both", "repair_paths": ["slug.py", "tests/test_slug.py"]},
            {"author": "tests", "repair_paths": ["slug.py"]},
            {"author": "code", "repair_paths": ["outside.py"]},
            {"author": "code", "repair_paths": []},
        ]):
            with self.subTest(advice=advice):
                repo = self.fixture(name=str(index), code={"status": "ok", "files": [{"path": "slug.py", "text": UNFIXED_TEXT}]}, red_advisor=advice)
                _, receipt, prepared, task, config = repo.prepare(config=self.red_profile())
                self.assertTrue(receipt["ready"], receipt)
                result = repo.run("out", prepared=prepared, task=task, config=config)
                self.assertNotEqual(result.returncode, 0)
                calls = repo.calls()
                self.assertEqual([c["request"]["role"] for c in calls].count("red_advisor"), 1)
                self.assertFalse(any("repair" in c["request"]["package"] for c in calls))
                self.assertEqual(journal(repo.root / "out")[-1].get("reason_code"), "repair_unresolved")
                self.assertFalse((repo.root / "out/result.patch").exists())

    def test_red_advisor_process_failure_is_unknown_without_repair_or_retry(self):
        for issue, answer in [
            ("exit", {"_exit": 9}),
            ("timeout", {"_sleep": 3, "author": "code", "repair_paths": ["slug.py"]}),
            ("output_limit", {"_raw": "PRIVATE_ADVISOR_OUTPUT" * 16000}),
            ("launch", {"author": "code", "repair_paths": ["slug.py"]}),
        ]:
            with self.subTest(issue=issue):
                scenario = {"code": {"status": "ok", "files": [{"path": "slug.py", "text": UNFIXED_TEXT}]},
                            "red_advisor": answer}
                if issue == "launch":
                    scenario["code"]["_touch"] = "code-started"
                    scenario["tests"] = {**happy_scenario()["tests"], "_wait_for": "code-started", "_break_pi_exec": True}
                repo = self.fixture(name=issue, **scenario)
                if issue == "launch":
                    repo.extra_path = ""
                    for name, executable in [("python", sys.executable), ("python3", sys.executable),
                                             ("node", shutil.which("node")), ("git", GIT)]:
                        self.assertTrue(executable, name)
                        (repo.bin / name).symlink_to(Path(executable).resolve())
                    self.assertEqual(repo.env()["PATH"], str(repo.bin))
                    self.assertEqual(shutil.which("pi", path=repo.env()["PATH"]), str(repo.bin / "pi"))
                    self.assertFalse(Path("/__flow_fixture_missing_interpreter__").exists())

                profile = self.red_profile()
                if issue == "timeout":
                    profile["timeout"] = 1
                _, receipt, prepared, task, config = repo.prepare(config=profile)
                self.assertTrue(receipt["ready"], receipt)
                result = repo.run("out", prepared=prepared, task=task, config=config)
                calls = repo.calls()
                if issue == "launch":
                    self.assertTrue((repo.bin / "pi").is_file())
                    self.assertTrue(os.access(repo.bin / "pi", os.X_OK))
                    self.assertEqual((repo.bin / "pi").read_text(), "#!/__flow_fixture_missing_interpreter__\n")
                    self.assertEqual(shutil.which("pi", path=repo.env()["PATH"]), str(repo.bin / "pi"))
                    self.assertEqual(set(path.name for path in repo.bin.iterdir()), {"pi", "python", "python3", "node", "git"})
                self.assertEqual([c["request"]["role"] for c in calls].count("red_advisor"), 0 if issue == "launch" else 1)
                self.assertFalse(any("repair" in c["request"]["package"] for c in calls))
                self.assertNotIn("review", [c["request"]["role"] for c in calls])
                out = repo.root / "out"
                self.assertFalse((out / "result.patch").exists())
                self.assertNotIn("PRIVATE_ADVISOR_OUTPUT", (out / "journal.jsonl").read_text() + result.stdout + result.stderr)
                terminal = journal(out)[-1]
                self.assertEqual(result.returncode, 3, result.stderr)
                self.assertEqual((terminal["stage"], terminal["event"], terminal["status"]), ("run", "finished", "unknown"))
                self.assertEqual(terminal.get("reason_code"), "pi_process")

    def test_cancellation_during_red_advice_is_not_an_advisor_process_failure(self):
        repo = self.fixture(
            code={"status": "ok", "files": [{"path": "slug.py", "text": UNFIXED_TEXT}]},
            red_advisor={"author": "code", "repair_paths": ["slug.py"],
                         "_touch": "advisor-started", "_wait_for": "never-release"})
        _, receipt, prepared, task, config = repo.prepare(config=self.red_profile())
        self.assertTrue(receipt["ready"], receipt)
        process = repo.run_background("out", prepared=prepared, task=task, config=config)
        self.addCleanup(lambda: process.poll() is None and process.kill())
        self.assertTrue(wait_for(repo.log / "advisor-started"))
        process.terminate()
        process.communicate(timeout=15)
        self.assertNotEqual(process.returncode, 0)
        calls = repo.calls()
        self.assertEqual([c["request"]["role"] for c in calls].count("red_advisor"), 1)
        self.assertFalse(any("repair" in c["request"]["package"] for c in calls))
        terminal = journal(repo.root / "out")[-1]
        self.assertEqual(terminal["status"], "unknown")
        self.assertNotEqual(terminal.get("reason_code"), "pi_process")
        self.assertNotEqual(terminal.get("protocol_source"), "red_advisor")
        self.assertFalse((repo.root / "out/result.patch").exists())

    def test_other_role_process_failure_keeps_its_own_diagnostic(self):
        repo = self.fixture(explore={"_exit": 9})
        _, receipt, prepared, task, config = repo.prepare()
        self.assertTrue(receipt["ready"], receipt)
        result = repo.run("out", prepared=prepared, task=task, config=config)
        self.assertEqual(result.returncode, 3, result.stderr)
        self.assertEqual([c["request"]["role"] for c in repo.calls()], ["explore"])
        rows = journal(repo.root / "out")
        failure = next(row for row in rows if row["stage"] == "explore" and row["event"] == "finished")
        self.assertEqual(failure["reason_code"], "pi_process")
        self.assertEqual(rows[-1]["status"], "unknown")
        self.assertFalse(any(row.get("protocol_source") == "red_advisor" for row in rows))
        self.assertFalse((repo.root / "out/result.patch").exists())

    def test_red_advisor_protocol_failure_is_unknown_without_retry_or_patch(self):
        repo = self.fixture(
            code={"status": "ok", "files": [{"path": "slug.py", "text": UNFIXED_TEXT}]},
            red_advisor={"_raw": '{"type":"session"}\nPRIVATE_ADVISOR_STREAM\n'})
        _, receipt, prepared, task, config = repo.prepare(config=self.red_profile())
        self.assertTrue(receipt["ready"], receipt)
        result = repo.run("out", prepared=prepared, task=task, config=config)
        calls = repo.calls()
        self.assertEqual([c["request"]["role"] for c in calls].count("red_advisor"), 1)
        self.assertFalse(any("repair" in c["request"]["package"] for c in calls))
        self.assertNotIn("review", [c["request"]["role"] for c in calls])
        out = repo.root / "out"
        self.assertFalse((out / "result.patch").exists())
        rows = journal(out)
        self.assertFalse(any(r["stage"] == "red_advisor" for r in rows), "the advisor is not a new workflow stage")
        self.assertNotIn("PRIVATE_ADVISOR_STREAM", (out / "journal.jsonl").read_text() + result.stdout + result.stderr)
        self.assertEqual(result.returncode, 3, result.stderr)
        terminal = rows[-1]
        self.assertEqual((terminal["stage"], terminal["event"], terminal["status"]), ("run", "finished", "unknown"))
        self.assertEqual(terminal.get("reason_code"), "pi_event_protocol")
        self.assertEqual(terminal.get("protocol_source"), "red_advisor")
        self.assertEqual(terminal.get("protocol_kind"), "json")
        self.assertEqual(terminal.get("protocol_line"), 2)

    def test_tests_only_revision_repairs_tests_without_asking_for_code_access(self):
        bad_tests = TESTS_TEXT.replace('"hello-world")', '"incorrect")', 1)
        repo = self.fixture(
            tests=[{"status": "ok", "files": [{"path": "tests/test_slug.py", "text": text}]}
                   for text in [TESTS_TEXT, bad_tests, TESTS_TEXT]],
            review=[{"status": "approve", "reason": "initial candidate", "_touch": "review-ready", "_wait_for": "release-review"},
                    {"status": "approve", "reason": "revised tests checked"}],
            amend_analysis={"status": "ok", "effect": "tests", "paths": ["tests/test_slug.py"], "checkIds": []},
            red_advisor={"author": "code", "repair_paths": ["slug.py"]})
        _, receipt, prepared, task, config = repo.prepare(config=self.red_profile())
        self.assertTrue(receipt["ready"], receipt)
        process = repo.run_background("out", prepared=prepared, task=task, config=config)
        self.addCleanup(lambda: process.poll() is None and process.kill())
        try:
            self.assertTrue(wait_for(repo.log / "review-ready"))
            amendment = repo.amend("out", "tests-only", "Add another test without changing production")
            self.assertEqual(amendment.returncode, 0, amendment.stderr)
        finally:
            (repo.log / "release-review").touch()
            _, stderr = process.communicate(timeout=60)
        self.assertEqual(process.returncode, 0, stderr)
        calls = repo.calls()
        self.assertEqual([c["request"]["role"] for c in calls].count("code"), 1)
        self.assertNotIn("red_advisor", [c["request"]["role"] for c in calls])
        repairs = [c["request"] for c in calls if "repair" in c["request"]["package"]]
        self.assertEqual([r["role"] for r in repairs], ["tests"])
        self.assertEqual(repairs[0]["package"]["write_paths"], ["tests/test_slug.py"])
        check = repairs[0]["package"]["repair"]["check"]
        self.assertTrue({"argv", "exit_code", "stdout", "stderr"} <= check.keys(), check)
        self.assertEqual(check["argv"], base_config()["checks"][0]["argv"])
        self.assertEqual(check["exit_code"], 4)
        self.assertEqual(check["stdout"], "")
        self.assertIn("AssertionError", check["stderr"])

        reviews = [call for call in calls if call["request"]["role"] == "review"]
        self.assertEqual(len(reviews), 2)
        revised_review = reviews[-1]["request"]["package"]
        review_argv = reviews[-1]["argv"]
        self.assertIn("--system-prompt", review_argv)
        system_prompt = review_argv[review_argv.index("--system-prompt") + 1]
        self.assertIn("Use an amendment's decision", system_prompt)
        self.assertIn("Do not copy private input into summaries or artifacts.", system_prompt)
        self.assertEqual(revised_review["amendment"]["text"],
                         "Add another test without changing production",
                         "the strong role receives the analyzed amendment in its next package")
        self.assertIn("previous_plan", revised_review,
                      "strong review on a tests-only revision retains the approved plan as boundary context")
        self.assertEqual(revised_review["previous_plan"]["interfaces"], ["slugify(text) -> str"])
        self.assertEqual(revised_review["previous_plan"]["acceptance"],
                         ["leading and trailing whitespace is removed"])

        self.assertTrue((repo.root / "out/result.patch").exists())

    def test_format_correction_is_bounded_and_independent_of_red_permission(self):
        for malformed, failure in [({"status": "unexpected"}, "pi_role_schema"),
                                   ({"_assistant_text": "not JSON PRIVATE_RESPONSE_MARKER"}, "pi_assistant_response")]:
            for repeated in [False, True]:
                with self.subTest(repeated=repeated):
                    repo = self.fixture(name=failure + str(repeated), explore=[malformed, malformed if repeated else happy_scenario()["explore"]],
                                        format_advisor={"action": "correct"})
                    _, receipt, prepared, task, config = repo.prepare()
                    self.assertTrue(receipt["ready"], receipt)
                    result = repo.run("out", prepared=prepared, task=task, config=config)
                    calls = repo.calls()
                    self.assertEqual([c["request"]["role"] for c in calls].count("explore"), 2)
                    advisory = [c for c in calls if c["request"]["role"] == "format_advisor"]
                    self.assertEqual(len(advisory), 1)
                    self.assertEqual(advisory[0]["request"]["failure"], failure)
                    self.assertNotIn("PRIVATE_RESPONSE_MARKER", json.dumps(advisory))
                    self.assertNotIn("task", advisory[0]["request"])
                    usage = journal(repo.root / "out")[-1]["pi_usage"]
                    self.assertEqual(usage["calls"], len(calls))
                    self.assertEqual(usage["advisors"], 1)
                    self.assertEqual(usage["corrections"], 1)
                    self.assertEqual(usage["measured"], 0)
                    self.assertEqual(usage["tokens"], 0)
                    self.assertTrue(usage["partial"])
                    self.assertEqual(result.returncode == 0, not repeated)
                    self.assertEqual((repo.root / "out/result.patch").exists(), not repeated)

    # Вопросы ролей

    def question_scenario(self, text="Which whitespace class should be trimmed? " + SENTINEL):
        return happy_scenario(explore=[
            {"status": "question", "question": text,
             "choices": [{"id": "spaces", "label": "Spaces only"}, {"id": "all", "label": "All whitespace"}]},
            {"status": "ok", "findings": ["answer received"]},
        ])

    def test_question_answer_continues_the_same_run_and_stays_private(self):
        repo = self.fixture()
        repo.scenario(self.question_scenario())
        _, receipt, prepared, task, config = repo.prepare(config=base_config(question_timeout=30))
        out = repo.root / "out"
        process = repo.run_background("out", prepared=prepared, task=task, config=config, interactive=True)

        self.assertTrue(wait_for(out / "question.json"), "an interactive prepared run publishes the pending question")
        question = json.loads((out / "question.json").read_text(encoding="utf-8"))
        self.assertEqual(stat.S_IMODE((out / "question.json").stat().st_mode), 0o600)
        self.assertEqual(question["revision"], 1)
        self.assertRegex(question["attempt_id"], r"^r1:[1-9][0-9]*$")
        self.assertIn("choices", question)
        self.assertIn(SENTINEL, question["question"])

        answer = repo.answer("out", question["id"], {"text": "trim every whitespace class"})
        self.assertEqual(answer.returncode, 0, answer.stdout + answer.stderr)
        duplicate = repo.answer("out", question["id"], {"choiceId": "spaces"})
        self.assertEqual(duplicate.returncode, 2, "a consumed question never continues the run twice")

        stdout, stderr = process.communicate(timeout=60)
        self.assertEqual(process.returncode, 0, stderr)
        self.assertNotIn(SENTINEL, stdout)
        self.assertNotIn(SENTINEL, stderr)
        self.assertNotIn(SENTINEL, answer.stdout)

        rows = journal(out)
        finished = [row for row in rows if row["stage"] == "explore" and row["event"] == "finished"]
        self.assertEqual(finished[0]["status"], "question")
        self.assertEqual(finished[0]["question_id"], question["id"])
        continued = [row for row in rows if row["stage"] == "explore" and row["event"] == "started"][1]
        self.assertEqual(continued["continuation_of"], finished[0]["attempt_id"])
        terminal = rows[-1]
        self.assertEqual((terminal["status"], terminal["answers"]), ("ok", 1))
        self.assertGreaterEqual(terminal["wait_ms"], 0)
        self.assertNotIn(SENTINEL, (out / "journal.jsonl").read_text(encoding="utf-8"))
        for call in repo.calls():
            self.assertNotIn(SENTINEL, " ".join(call["argv"]), "private text must not travel in argv")

    def test_expired_question_stops_and_late_answer_is_refused(self):
        repo = self.fixture()
        repo.scenario(self.question_scenario())
        _, receipt, prepared, task, config = repo.prepare(config=base_config(question_timeout=1))
        process = repo.run_background("out", prepared=prepared, task=task, config=config, interactive=True)
        out = repo.root / "out"
        self.assertTrue(wait_for(out / "question.json"))
        question = json.loads((out / "question.json").read_text(encoding="utf-8"))

        _, stderr = process.communicate(timeout=60)
        self.assertEqual(process.returncode, 2, stderr)
        rows = journal(out)
        self.assertEqual(rows[-1]["status"], "stopped")
        self.assertEqual(rows[-1]["reason_code"], "question_expired")
        self.assertFalse((out / "result.patch").exists())

        late = repo.answer("out", question["id"], {"choiceId": "all"})
        self.assertEqual(late.returncode, 2, "an expired question is not answered retroactively")
        self.assertEqual([call["request"]["role"] for call in repo.calls()], ["explore"])

    # Уточнения задачи

    def amendment_scenario(self, effect):
        scenario = happy_scenario(review={"status": "approve", "reason": "ok", "_touch": "review-ready", "_sleep": 3})
        scenario["amend_analysis"] = {"status": "ok", "effect": effect["effect"], "paths": effect["paths"],
                                      "checkIds": effect.get("checkIds", [])}
        return scenario

    def start_amendment_run(self, repo, effect):
        repo.scenario(self.amendment_scenario(effect))
        _, receipt, prepared, task, config = repo.prepare()
        process = repo.run_background("out", prepared=prepared, task=task, config=config)
        self.assertTrue(wait_for(repo.log / "review-ready"), "the run is waiting on review")
        return process, repo.root / "out"

    def test_rework_usage_and_final_refusal(self):
        initial = happy_scenario()
        reject = {"status": "reject", "reason": "Missing acceptance case"}
        partial_tests = {"status": "ok", "files": [{"path": "tests/test_slug.py",
                                                    "text": TESTS_TEXT.split("    def test_collapses")[0]}]}
        repo = self.fixture(
            plan=[{**initial["plan"], "_usage": {"totalTokens": 100}},
                  {**initial["plan"], "_usage": {"totalTokens": 11}}],
            plan_review=[reject, initial["plan_review"]],
            tests=[partial_tests, {**initial["tests"], "_usage": {"totalTokens": 13}}],
            mini_review=[{**reject, "repair_paths": ["tests/test_slug.py"]}, initial["mini_review"]],
            review=reject)
        _, _, prepared, task, config = repo.prepare()
        result = repo.run("out", prepared=prepared, task=task, config=config)
        out = repo.root / "out"
        rows = journal(out)
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertEqual(rows[-1]["reason_code"], "review_reject")
        self.assertFalse((out / "result.patch").exists())
        self.assertEqual([(r["stage"], r["event"]) for r in rows if r.get("plan_rework")], [("plan", "started")])
        self.assertEqual([r["stage"] for r in rows if r["event"] == "started" and r.get("repair")], ["tests"])
        self.assertEqual(rows[-1]["pi_usage"]["repair_usage"], {"calls": 2, "measured": 2, "tokens": 24})
        self.assertEqual([c["request"]["role"] for c in repo.calls()].count("review"), 1)

    def test_amendment_recovery_is_bounded_per_package(self):
        report = {"status": "ok", "effect": "report", "paths": [], "checkIds": []}
        unknown = {**report, "effect": "unknown"}
        malformed = {"_assistant_text": "not JSON"}
        read = {"status": "read", "paths": ["context.py"]}
        question = {"status": "question", "question": "Keep the signature?", "choices": [{"id": "yes", "label": "Keep"}]}
        for name, responses, reason in [
            ("corrected", [malformed, {**report, "_usage": {"totalTokens": 17}}], None),
            ("twice", [malformed, malformed], "amendment_format"),
            ("unknown", [unknown], "amendment_unknown"),
            ("path", [{**unknown, "paths": ["outside.py"], "extra": True}], "amendment_scope"),
            ("check", [{**unknown, "checkIds": ["other"]}], "amendment_scope"),
            ("blocked", [{"status": "read", "paths": [".env"]}], "amendment_scope"),
            ("read", [read, report], None),
            ("full-budget", [read], "amendment_scope"),
            ("malformed-full-budget", [{**read, "extra": True}], "amendment_scope"),
            ("existing-path", [{**read, "paths": ["slug.py"]}, report], None),
            ("request-limit", [{**read, "paths": ["slug.py", "tests/test_slug.py", "slug.py"], "extra": True}],
             "amendment_scope"),
            ("read-loop", [read, read], "amendment_scope"),
            ("malformed-read-loop", [read, {**read, "extra": True}], "amendment_scope"),
            ("format-loop", [malformed, read, malformed], "amendment_format"),
            ("question-loop", [question, question], "amendment_unknown"),
        ]:
            with self.subTest(name=name):
                repo = self.fixture(name, files={"slug.py": SOURCE.encode(), "context.py": b"CONTEXT_ONLY = 71",
                                                 "tests/test_slug.py": TESTS_TEXT.encode()},
                    explore={"status": "ok", "findings": ["module"], "read": ["slug.py"],
                             "code": ["slug.py"], "tests": ["tests/test_slug.py"]},
                    review={"status": "approve", "reason": "ok", "_touch": "ready", "_wait_for": "go"},
                    amend_analysis=responses + [report] if reason == "amendment_scope" else responses)
                profile = base_config(question_timeout=5, automatic={"roots": ["."]})
                if name in {"full-budget", "malformed-full-budget", "existing-path", "request-limit"}:
                    profile["limits"]["files"] = 2
                _, receipt, prepared, task, config = repo.prepare(config=profile, extra=["--auto"])
                self.assertTrue(receipt["ready"], receipt)
                out = repo.root / "out"
                process = repo.run_background("out", prepared=prepared, task=task, config=config, interactive=True)
                try:
                    self.assertTrue(wait_for(repo.log / "ready"))
                    self.assertEqual(repo.amend("out", "clarify", "Clarify the report").returncode, 0)
                    (repo.log / "go").touch()
                    if name == "question-loop":
                        self.assertTrue(wait_for(out / "question.json"))
                        ident = json.loads((out / "question.json").read_text())["id"]
                        self.assertEqual(repo.answer("out", ident, {"choiceId": "yes"}).returncode, 0)
                    _, stderr = process.communicate(timeout=30)
                finally:
                    if process.poll() is None:
                        process.kill()
                        process.communicate()
                rows = journal(out)
                self.assertEqual(process.returncode, 2 if reason else 0, (stderr, rows[-1]))
                self.assertEqual(rows[-1].get("reason_code"), reason)
                self.assertEqual((out / "result.patch").exists(), reason is None)
                calls = [c["request"] for c in repo.calls() if c["request"]["role"] == "amend_analysis"]
                self.assertEqual(len(calls), len(responses))
                if name == "existing-path":
                    self.assertEqual(calls[-1]["package"]["amendment"]["read_only_context"], [])
                if read in responses[:-1]:
                    self.assertEqual(calls[-1]["package"]["amendment"]["read_only_context"],
                                     [{"path": "context.py", "text": "CONTEXT_ONLY = 71"}])
                if malformed in responses:
                    self.assertEqual(rows[-1]["pi_usage"]["corrections"], 1)
                    errors = [row["format_error"] for row in rows if "format_error" in row]
                    self.assertEqual(sum(error["count"] for error in errors), responses.count(malformed))
                    self.assertEqual({error["model"] for error in errors}, {"model-explore"})
                if name == "corrected":
                    self.assertEqual(rows[-1]["pi_usage"]["repair_usage"], {"calls": 1, "measured": 1, "tokens": 17})

    def test_report_amendment_is_private_and_keeps_the_patch(self):
        repo = self.fixture()
        process, out = self.start_amendment_run(repo, {"effect": "report", "paths": []})

        amendment = repo.amend("out", "report-1", "Report-only note: " + SENTINEL)
        self.assertEqual(amendment.returncode, 0, amendment.stdout + amendment.stderr)
        self.assertEqual(json.loads(amendment.stdout)["status"], "queued")

        _, stderr = process.communicate(timeout=60)
        self.assertEqual(process.returncode, 0, stderr)
        rows = journal(out)
        analyzed = [row for row in rows if row["stage"] == "amendment" and row.get("status") == "analyzed"]
        self.assertEqual([row["effect"] for row in analyzed], ["report"])
        self.assertTrue(analyzed[0]["compatible"])
        self.assertFalse(any(row["stage"] == "revision" for row in rows), "a report amendment never moves the revision")
        terminal = rows[-1]
        self.assertEqual((terminal["status"], terminal["amendment_status"], terminal["forwarded"]), ("ok", "applied", False))
        report = out / "report-amendment-report-1.json"
        self.assertTrue(report.is_file())
        self.assertEqual(stat.S_IMODE(report.stat().st_mode), 0o600)
        self.assertIn(SENTINEL, report.read_text(encoding="utf-8"))
        self.assertNotIn(SENTINEL, (out / "journal.jsonl").read_text(encoding="utf-8"))
        self.assertNotIn(SENTINEL, amendment.stdout + amendment.stderr)
        patch = (out / "result.patch").read_bytes()
        self.assertTrue(patch)
        self.assertIn("+" + CODE_TEXT.splitlines()[1], patch.decode())

        second = repo.amend("out", "report-2", "Another note " + SENTINEL)
        self.assertEqual(second.returncode, 2, "clarifications close after publication")

    def test_report_amendment_with_image_keeps_visual_findings_private(self):
        repo = self.fixture()
        scenario = self.amendment_scenario({"effect": "report", "paths": []})
        scenario["amend_analysis"]["image_findings"] = "VISUAL_NOTE"
        repo.scenario(scenario)
        _, receipt, prepared, task, config = repo.prepare()
        self.assertTrue(receipt["ready"], receipt)
        process = repo.run_background("out", prepared=prepared, task=task, config=config)
        self.addCleanup(lambda: process.poll() is None and process.kill())
        self.assertTrue(wait_for(repo.log / "review-ready"), "the run is waiting on review")
        out = repo.root / "out"
        bundle = self.bundle(repo, [("pixel.png", "image/png", pixel_png())], text="Report-only image note")
        amendment = subprocess.run([FLOW, "amend", "--out", str(out), "--id", "report-image-1", "--bundle", str(bundle)],
                                   capture_output=True, text=True, env=repo.env(), timeout=20)
        self.assertEqual(amendment.returncode, 0, amendment.stdout + amendment.stderr)
        self.assertEqual(json.loads(amendment.stdout)["status"], "queued")
        _, stderr = process.communicate(timeout=60)
        self.assertEqual(process.returncode, 0, stderr)
        analysis_calls = [c for c in repo.calls() if c["request"]["role"] == "amend_analysis"]
        self.assertTrue(analysis_calls)
        self.assertEqual(len(analysis_calls[-1]["images"]), 1, "amend_analysis receives the new PNG")
        reports = list(out.glob("report-amendment-*.json"))
        self.assertEqual(len(reports), 1, reports)
        report = reports[0]
        self.assertEqual(stat.S_IMODE(report.stat().st_mode), 0o600)
        self.assertEqual(json.loads(report.read_text(encoding="utf-8"))["analysis"]["image_findings"], "VISUAL_NOTE")
        self.assertNotIn("VISUAL_NOTE", (out / "journal.jsonl").read_text(encoding="utf-8"))
        self.assertNotIn("VISUAL_NOTE", amendment.stdout + amendment.stderr + stderr)

    def test_same_question_in_two_report_amendments_stops_within_revision(self):
        repeated = {"status": "question", "question": "Keep the report wording?",
                    "choices": [{"id": "keep", "label": "Keep"}]}
        report = {"status": "ok", "effect": "report", "paths": [], "checkIds": []}
        repo = self.fixture()
        scenario = happy_scenario(
            review={"status": "approve", "reason": "ok", "_touch": "review-ready", "_wait_for": "release-review"},
            amend_analysis=[repeated, report, repeated, report])
        repo.scenario(scenario)
        _, _, prepared, task, config = repo.prepare(config=base_config(question_timeout=5))
        out = repo.root / "out"
        process = repo.run_background("out", prepared=prepared, task=task, config=config, interactive=True)
        self.addCleanup(lambda: process.poll() is None and process.kill())
        self.assertTrue(wait_for(repo.log / "review-ready"))
        for ident, text in [("same-question-1", "First report note"), ("same-question-2", "Second report note")]:
            queued = repo.amend("out", ident, text)
            self.assertEqual(queued.returncode, 0, queued.stderr)
        (repo.log / "release-review").touch()
        self.assertTrue(wait_for(out / "question.json"))
        first = json.loads((out / "question.json").read_text())
        self.assertEqual(repo.answer("out", first["id"], {"choiceId": "keep"}).returncode, 0)
        deadline = time.monotonic() + 10
        second = None
        while time.monotonic() < deadline and process.poll() is None:
            try:
                candidate = json.loads((out / "question.json").read_text())
                if candidate["id"] != first["id"]:
                    second = candidate
                    break
            except (FileNotFoundError, json.JSONDecodeError):
                pass
            time.sleep(0.01)
        if second is not None:
            # Отвечаем на повторный вопрос, чтобы проверить причину остановки
            # и не оставить процесс ждать ответа
            self.assertEqual(repo.answer("out", second["id"], {"choiceId": "keep"}).returncode, 0)
        _, stderr = process.communicate(timeout=20)
        rows = journal(out)
        self.assertEqual(process.returncode, 2, stderr)
        self.assertEqual(rows[-1].get("reason_code"), "question_repeated")
        analysis_rows = [row for row in rows if row.get("stage") == "amend_analysis" and row.get("event") == "finished"]
        self.assertGreaterEqual(len(analysis_rows), 2)
        self.assertEqual({row["revision"] for row in analysis_rows}, {1},
                         "both report amendment analyses belong to the same revision")
        self.assertFalse(any(row["stage"] == "revision" for row in rows), "report-only amendments do not advance the revision")
        self.assertIsNone(second, "the second report amendment cannot reopen the identical question")
        self.assertNotIn("First report note", (out / "journal.jsonl").read_text())
        self.assertNotIn("Second report note", (out / "journal.jsonl").read_text())

    def test_scope_amendment_stops_and_the_slot_closes(self):
        repo = self.fixture()
        process, out = self.start_amendment_run(repo, {"effect": "scope", "paths": ["outside/other.py"]})

        amendment = repo.amend("out", "scope-1", "Extend the task " + SENTINEL)
        self.assertEqual(amendment.returncode, 0, amendment.stdout + amendment.stderr)

        _, stderr = process.communicate(timeout=60)
        self.assertEqual(process.returncode, 2, stderr)
        rows = journal(out)
        analyzed = [row for row in rows if row["stage"] == "amendment" and row.get("status") == "analyzed"]
        self.assertEqual([row["effect"] for row in analyzed], ["scope"])
        self.assertFalse(analyzed[0]["compatible"])
        self.assertEqual(rows[-1]["status"], "stopped")
        self.assertEqual(rows[-1]["reason_code"], "amendment_scope")
        self.assertFalse((out / "result.patch").exists())
        self.assertNotIn(SENTINEL, (out / "journal.jsonl").read_text(encoding="utf-8"))

        second = repo.amend("out", "scope-2", "Retry " + SENTINEL)
        self.assertEqual(second.returncode, 2, "a stopped run keeps the slot closed")

    # Расход токенов и время работы

    def test_pi_usage_counts_final_response_once_and_keeps_missing_usage_unknown(self):
        for measured in [False, True]:
            with self.subTest(measured=measured):
                scenario = happy_scenario()
                if measured:
                    for answer in scenario.values():
                        answer["_usage"] = {"input": 3, "output": 4, "totalTokens": 7}
                repo = self.fixture(name=str(measured), **scenario)
                _, receipt, prepared, task, config = repo.prepare()
                self.assertTrue(receipt["ready"], receipt)
                self.assertEqual(repo.calls(), [], "prepare never invokes Pi")
                result = repo.run("out", prepared=prepared, task=task, config=config)
                self.assertEqual(result.returncode, 0, result.stderr)
                usage = journal(repo.root / "out")[-1]["pi_usage"]
                self.assertEqual(len(repo.calls()), 7)
                self.assertEqual({key: usage[key] for key in ["calls", "advisors", "corrections", "measured", "tokens", "partial"]},
                                 {"calls": 7, "advisors": 0, "corrections": 0, "measured": 7 if measured else 0,
                                  "tokens": 49 if measured else 0, "partial": not measured})
                self.assertEqual(sum(model["calls"] for model in usage["models"]), 7)
                self.assertEqual(sum(model["tokens"] for model in usage["models"]), 49 if measured else 0)

    def test_length_response_counts_call_but_not_unfinished_usage(self):
        repo = self.fixture(explore={"_stop_reason": "length", "_usage": {"totalTokens": 19}})
        _, _, prepared, task, config = repo.prepare()
        result = repo.run("out", prepared=prepared, task=task, config=config)
        self.assertEqual(result.returncode, 3, result.stderr)
        self.assertEqual(len(repo.calls()), 1, "truncated response is not retried")
        usage = journal(repo.root / "out")[-1]["pi_usage"]
        self.assertEqual((usage["calls"], usage["measured"], usage["tokens"], usage["partial"]), (1, 0, 0, True))
        self.assertFalse((repo.root / "out/result.patch").exists())

    def test_parallel_questions_record_role_end_before_queued_question_opens(self):
        question = {"status": "question", "question": "Continue this author?",
                    "choices": [{"id": "yes", "label": "Continue"}]}
        repo = self.fixture(code=[{**question, "_touch": "code-question"}, happy_scenario()["code"]],
                            tests=[{**question, "_touch": "tests-question"}, happy_scenario()["tests"]])
        _, receipt, prepared, task, config = repo.prepare(config=base_config(question_timeout=30))
        self.assertTrue(receipt["ready"], receipt)
        out = repo.root / "out"
        process = repo.run_background("out", prepared=prepared, task=task, config=config, interactive=True)
        self.addCleanup(lambda: process.poll() is None and process.kill())
        self.assertTrue(wait_for(repo.log / "code-question"))
        self.assertTrue(wait_for(repo.log / "tests-question"))
        self.assertTrue(wait_for(out / "question.json"))
        first = json.loads((out / "question.json").read_text())
        # Задерживаем ответ, чтобы в замерах отличить ожидание от работы обеих ролей
        time.sleep(0.3)
        answer = repo.answer("out", first["id"], {"choiceId": "yes"})
        self.assertEqual(answer.returncode, 0, answer.stderr)
        deadline = time.monotonic() + 10
        second = first
        while time.monotonic() < deadline:
            if (out / "question.json").exists():
                second = json.loads((out / "question.json").read_text())
                if second["id"] != first["id"]:
                    break
            time.sleep(0.01)
        self.assertNotEqual(second["id"], first["id"], "the queued question opens after the first answer")
        answer = repo.answer("out", second["id"], {"choiceId": "yes"})
        self.assertEqual(answer.returncode, 0, answer.stderr)
        _, stderr = process.communicate(timeout=60)
        self.assertEqual(process.returncode, 0, stderr)
        rows = journal(out)
        points = marks(timing(out))
        questions = [row for row in rows if row.get("status") == "question" and row["event"] == "finished"]
        self.assertEqual({row["stage"] for row in questions}, {"code", "tests"})
        first_end = points[(1, questions[0]["stage"], questions[0]["attempt_id"], "finished")]
        for row in questions:
            end = row.get("role_end_ms")
            self.assertIs(type(end), int, "parallel author completion has a measured work endpoint")
            start = points[(1, row["stage"], row["attempt_id"], "started")]
            finished = points[(1, row["stage"], row["attempt_id"], "finished")]
            self.assertLessEqual(start, end)
            self.assertLessEqual(end, finished)
        self.assertLessEqual(questions[1]["role_end_ms"], first_end + 150,
                             "queued author's work ends before waiting for the first answer")
        self.assertGreaterEqual(rows[-1]["wait_ms"], 250)
        self.assertEqual(rows[-1]["answers"], 2)

    def test_pi_usage_does_not_confirm_unknown_identity(self):
        repo = self.fixture(explore={"_wrong_model": True, "_usage": {"totalTokens": 19}})
        _, _, prepared, task, config = repo.prepare()
        result = repo.run("out", prepared=prepared, task=task, config=config)
        self.assertEqual(result.returncode, 3, result.stderr)
        self.assertEqual(len(repo.calls()), 1, "unknown identity is never retried")
        usage = journal(repo.root / "out")[-1]["pi_usage"]
        self.assertEqual(usage, {"calls": 1, "advisors": 0, "corrections": 0,
                                 "measured": 0, "tokens": 0, "partial": True, "models": [],
                                 "repair_usage": {"calls": 0, "measured": 0, "tokens": 0}})

    def test_journal_metrics_and_wall_time_without_double_counting(self):
        repo = self.fixture(
            code={"status": "ok", "files": [{"path": "slug.py", "text": CODE_TEXT}], "_sleep": 0.4},
            tests={"status": "ok", "files": [{"path": "tests/test_slug.py", "text": TESTS_TEXT}], "_sleep": 0.6},
        )
        _, receipt, prepared, task, config = repo.prepare()
        result = repo.run("out", prepared=prepared, task=task, config=config)
        self.assertEqual(result.returncode, 0, result.stderr)
        out = repo.root / "out"

        rows = journal(out)
        for row in rows:
            if row["event"] != "finished" or row["stage"] not in ROLES:
                continue
            self.assertGreater(row["input_bytes"], 0, row["stage"])
            self.assertGreater(row["output_bytes"], 0, row["stage"])
        terminal = rows[-1]
        self.assertEqual((terminal["wait_ms"], terminal["answers"]), (0, 0), "a run without questions measures a real zero")
        self.assertEqual(terminal["status"], "ok")

        sidecar = timing(out)
        self.assertTrue(sidecar)
        code = stage_interval(sidecar, "code")
        tests = stage_interval(sidecar, "tests")
        overlap = min(code[1], tests[1]) - max(code[0], tests[0])
        union = max(code[1], tests[1]) - min(code[0], tests[0])
        self.assertGreaterEqual(overlap, 250, "code and tests really run in parallel")
        self.assertLess(union, (code[1] - code[0]) + (tests[1] - tests[0]) - 250,
                        "parallel durations are not added together")
        run = stage_interval(sidecar, "run")
        self.assertGreaterEqual(run[1] - run[0], 0)
        self.assertNotIn(SENTINEL, (out / "timing.jsonl").read_text(encoding="utf-8"))

    # Остановка без повторного запроса

    def test_unknown_stream_is_not_retried(self):
        repo = self.fixture(explore={"_raw": "{\"status\":\"ok\",\"findings\":[\"bare json\"]}"})
        _, receipt, prepared, task, config = repo.prepare()

        result = repo.run("out", prepared=prepared, task=task, config=config)

        self.assertEqual(result.returncode, 3, result.stderr)
        self.assertEqual([call["request"]["role"] for call in repo.calls()], ["explore"], "an unknown outcome is not repeated")
        rows = journal(repo.root / "out")
        self.assertEqual(rows[-1]["status"], "unknown")
        self.assertIn("pi_event_protocol", rows[-1]["summary"])
        failed = next(r for r in rows if r["stage"] == "explore" and r["event"] == "finished")
        self.assertEqual(failed.get("protocol_kind"), "termination")
        self.assertEqual(failed.get("protocol_line"), 1)
        self.assertFalse((repo.root / "out" / "result.patch").exists())

    def test_writer_outside_allowlist_is_refused_before_review(self):
        repo = self.fixture(code={"status": "ok", "files": [{"path": "tests/test_slug.py", "text": TESTS_TEXT}]})
        _, receipt, prepared, task, config = repo.prepare()

        result = repo.run("out", prepared=prepared, task=task, config=config)

        self.assertEqual(result.returncode, 3, result.stderr)
        roles = [call["request"]["role"] for call in repo.calls()]
        self.assertNotIn("review", roles)
        self.assertFalse((repo.root / "out" / "result.patch").exists())
        self.assertEqual(journal(repo.root / "out")[-1]["status"], "unknown")


if __name__ == "__main__":
    unittest.main()

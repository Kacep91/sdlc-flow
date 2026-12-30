"""Регрессии OSS CI: подсказки старта и переносимая обвязка примера."""

import ast
import contextlib
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from tests import test_flow_autonomy as flow


ROOT = Path(__file__).resolve().parents[1]
EXAMPLE = ROOT / "examples" / "oss-ci"
SHA_A = "a" * 40
SHA_B = "b" * 40
CATALOG_SOURCE = '''CATALOG = {"007": "Bond", "7": "Seven"}


def lookup(sku: str) -> str | None:
    key = str(int(sku)) if sku.isdigit() else sku
    return CATALOG.get(key)
'''
CATALOG_FIXED = '''CATALOG = {"007": "Bond", "7": "Seven"}


def lookup(sku: str) -> str | None:
    return CATALOG.get(sku)
'''
CATALOG_HELPER_SOURCE = r'''"""Каталог товаров: поставщик присылает артикулы строками, ведущие нули значимы."""

from __future__ import annotations

_IMPORT = """\
sku,name
007,Bond
7,Seven
"""


def _import_products(raw: str) -> dict[str, str]:
    rows = raw.strip().splitlines()
    if not rows or rows[0] != "sku,name":
        raise ValueError("bad catalog import")
    products = {}
    for row in rows[1:]:
        sku, name = row.split(",", 1)
        products[sku] = name
    return products


_PRODUCTS = _import_products(_IMPORT)


def _legacy_key(sku: str) -> str:
    # Раньше числовые артикулы приходили из таблицы числами и теряли нули.
    if sku.isdigit():
        return str(int(sku))
    return sku


def lookup(sku: str) -> str | None:
    return _PRODUCTS.get(_legacy_key(sku))
'''
CATALOG_HELPER_FIXED = CATALOG_HELPER_SOURCE.replace(
    "def _legacy_key(sku: str) -> str:\\n"
    "    # Раньше числовые артикулы приходили из таблицы числами и теряли нули.\\n"
    "    if sku.isdigit():\\n"
    "        return str(int(sku))\\n"
    "    return sku\\n\\n\\n",
    "",
).replace("_PRODUCTS.get(_legacy_key(sku))", "_PRODUCTS.get(sku)")
MODEL = ("fixture", "model-code", "off")
CATALOG_TESTS = '''import unittest

from catalog import lookup


class CatalogTests(unittest.TestCase):
    def test_leading_zero_sku(self):
        self.assertEqual(lookup("007"), "Bond")

    def test_plain_sku(self):
        self.assertEqual(lookup("7"), "Seven")

    def test_unknown_sku(self):
        self.assertIsNone(lookup("0007"))
        self.assertIsNone(lookup("x"))
'''
TASK = 'Исправь lookup в catalog.py: "007" должен возвращать "Bond", "7" — "Seven", "0007" и "x" — None. Добавь тесты в tests/test_catalog.py.\n'


def load_example_ci():
    names = ("profile", "probe")
    saved = {name: sys.modules.get(name) for name in names}
    for name in names:
        sys.modules.pop(name, None)
    sys.path.insert(0, str(EXAMPLE))
    try:
        import ci
        import probe
        return ci, probe
    finally:
        sys.path.remove(str(EXAMPLE))
        for name, saved_module in saved.items():
            if saved_module is None:
                sys.modules.pop(name, None)
            else:
                sys.modules[name] = saved_module


ci, probe = load_example_ci()


def profile_data():
    result = subprocess.run(
        [sys.executable, "-B", str(EXAMPLE / "profile.py"), *MODEL],
        capture_output=True, text=True, check=True, timeout=30,
    )
    return json.loads(result.stdout)


def catalog_scenario():
    scenario = flow.happy_scenario(
        code={"status": "ok", "files": [{"path": "catalog.py", "text": CATALOG_FIXED}]},
        tests={"status": "ok", "files": [{"path": "tests/test_catalog.py", "text": CATALOG_TESTS}]},
    )
    scenario["explore"].update(read=["catalog.py"], code=["catalog.py"], tests=["tests/test_catalog.py"])
    return scenario


def target(call):
    args = call["argv"]
    return tuple(args[args.index(flag) + 1] for flag in ("--provider", "--model", "--thinking"))


def patch_section(path, created=False, added=("value = 1",), removed=("value = 0",)):
    before, after = "baseline/" + path, "tree/" + path
    lines = ["diff --git %s %s" % (before, after)]
    if created:
        lines += ["new file mode 100644", "index %s..%s" % (SHA_A, SHA_B),
                  "--- /dev/null", "+++ " + after]
        lines += ["@@ -0,0 +1,%d @@" % len(added)] + ["+" + line for line in added]
    else:
        lines += ["index %s..%s 100644" % (SHA_A, SHA_B), "--- " + before, "+++ " + after]
        lines += ["@@ -1,%d +1,%d @@" % (len(removed), len(added))]
        lines += ["-" + line for line in removed] + ["+" + line for line in added]
    return "\n".join(lines) + "\n"


@unittest.skipUnless(flow.FLOW, "FLOW_BIN must point at the private Go Flow binary")
class OssCiHintsTest(unittest.TestCase):
    def setUp(self):
        flow.FlowAutonomyTest.setUp(self)
        self.cwd = self.tmp / "другая папка"
        self.cwd.mkdir()
        self.state = self.tmp / "state"
        with patch.dict(os.environ, clear=True, HOME=str(self.tmp), PATH="/usr/bin:/bin",
                        XDG_STATE_HOME=str(self.state), XDG_CONFIG_HOME=str(self.tmp / "config"),
                        SDLC_CONFIG="", GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1"):
            self.repo = flow.Repository(self.tmp / "проект", files={"catalog.py": CATALOG_SOURCE.encode()})
            self.env = self.repo.env()
        (self.repo.bin / "python3").symlink_to(sys.executable)
        self.env["PATH"] = str(self.repo.bin)
        self.task = self.repo.private("task.txt", TASK)
        self.config_path = self.repo.private("profile.json", json.dumps(profile_data()))
        self.scenario = catalog_scenario()

    def start(self, *args, stdin=""):
        return subprocess.run(
            [Path(flow.FLOW).resolve(), "start", str(self.repo.repo), *args],
            cwd=self.cwd, env=self.env, input=stdin, text=True, capture_output=True, timeout=60,
        )

    def test_explore_hints_show_only_existing_file_and_new_test_stays_writable(self):
        self.repo.scenario(self.scenario)
        out = self.tmp / "out"
        result = self.start("--task", str(self.task), "--out", str(out), "--config", str(self.config_path),
                            "--committed", "--patch-only")
        self.assertEqual(result.returncode, 0, result.stderr)
        calls = [call["request"] for call in self.repo.calls()]
        package = calls[0]["package"]
        self.assertEqual(calls[0]["role"], "explore")
        self.assertEqual(package["path_hints"], ["catalog.py"])
        self.assertIs(package["all_hints_shown"], True)
        self.assertEqual(package["write_paths"], {"code": ["catalog.py"], "tests": ["tests/test_catalog.py"]})
        patch_path = out / "result.patch"
        self.assertTrue(patch_path.is_file())
        patch = patch_path.read_text(encoding="utf-8")
        self.assertIn("tests/test_catalog.py", patch)
        self.assertIn(CATALOG_FIXED.splitlines()[-1], patch)

    def test_intermediate_read_asks_for_source_and_new_test_reports_absence_and_continues(self):
        scenario = catalog_scenario()
        scenario["explore"] = [
            {"status": "read", "paths": ["catalog.py", "tests/test_catalog.py"]},
            scenario["explore"],
        ]
        self.repo.scenario(scenario)
        out = self.tmp / "mixed-read"
        result = self.start("--task", str(self.task), "--out", str(out), "--config", str(self.config_path),
                            "--committed", "--patch-only")
        self.assertEqual(result.returncode, 0, result.stderr)
        explores = [call["request"] for call in self.repo.calls() if call["request"]["role"] == "explore"]
        self.assertEqual(len(explores), 2)
        response = explores[1]["package"]["history"][-1]
        self.assertEqual([item["path"] for item in response["files"]], ["catalog.py"])
        self.assertEqual(response["files"][0]["text"], CATALOG_SOURCE)
        reported = {key: value for key, value in response.items() if key != "request"}
        self.assertIn("tests/test_catalog.py", json.dumps(reported, ensure_ascii=False))
        patch_path = out / "result.patch"
        self.assertTrue(patch_path.is_file())
        self.assertIn(CATALOG_FIXED.splitlines()[-1], patch_path.read_text(encoding="utf-8"))

    def test_read_only_new_test_reports_absence_keeps_budget_and_continues(self):
        scenario = catalog_scenario()
        scenario["explore"] = [
            {"status": "read", "paths": ["tests/test_catalog.py"]},
            {"status": "read", "paths": ["catalog.py"]},
            scenario["explore"],
        ]
        self.repo.scenario(scenario)
        out = self.tmp / "absent-read"
        result = self.start("--task", str(self.task), "--out", str(out), "--config", str(self.config_path),
                            "--committed", "--patch-only")
        self.assertEqual(result.returncode, 0, result.stderr)
        explores = [call["request"] for call in self.repo.calls() if call["request"]["role"] == "explore"]
        self.assertEqual(len(explores), 3)
        absent = explores[1]["package"]
        self.assertEqual(absent["history"][-1]["files"], [])
        reported = {key: value for key, value in absent["history"][-1].items() if key != "request"}
        self.assertIn("tests/test_catalog.py", json.dumps(reported, ensure_ascii=False))
        self.assertGreater(absent["remaining_requests"], 0)
        source = explores[2]["package"]["history"][-1]["files"]
        self.assertEqual([item["path"] for item in source], ["catalog.py"])
        self.assertEqual(source[0]["text"], CATALOG_SOURCE)
        self.assertTrue((out / "result.patch").is_file())

    def test_unknown_read_path_outside_write_paths_stops_with_discovery_scope(self):
        scenario = catalog_scenario()
        scenario["explore"] = [
            {"status": "read", "paths": ["catalog.py", "missing.py"]},
            scenario["explore"],
        ]
        self.repo.scenario(scenario)
        out = self.tmp / "unknown-read"
        result = self.start("--task", str(self.task), "--out", str(out), "--config", str(self.config_path),
                            "--committed", "--patch-only")
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertEqual(flow.journal(out)[-1]["reason_code"], "discovery_scope")
        self.assertEqual([call["request"]["role"] for call in self.repo.calls()], ["explore"])
        self.assertFalse((out / "result.patch").exists())


class CiExampleTest(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(os.path.realpath(tempfile.mkdtemp(prefix="oss-ci-test-")))
        self.addCleanup(lambda: shutil.rmtree(self.tmp, ignore_errors=True))
        self.ctx = {
            "platform": "local",
            "workflow_id": "catalog-local",
            "run_id": "1",
            "run_attempt": "1",
            "base_sha": "c" * 40,
        }

    def candidate_row(self, **changes):
        row = dict(
            self.ctx,
            schema_version=1,
            producer_job_id="generate",
            task_sha256="d" * 64,
            profile_sha256="e" * 64,
            binary_sha256="f" * 64,
            status="candidate_ready",
            reason_code=None,
            patch_sha256="1" * 64,
            verification="structure_only",
        )
        row.update(changes)
        return row

    def run_finish(self, generation, verification=None, generation_ok=True, verification_ok=True, ctx=None):
        args = SimpleNamespace(generation_ok=generation_ok, verification_ok=verification_ok)
        saved = {name: os.environ.get(name) for name in (ci.GENERATION, ci.VERIFICATION)}
        for name in saved:
            os.environ.pop(name, None)
        if generation is not None:
            os.environ[ci.GENERATION] = generation
        if verification is not None:
            os.environ[ci.VERIFICATION] = verification
        stream = io.StringIO()
        try:
            with contextlib.redirect_stdout(stream):
                code = ci.finish(args, ctx if ctx is not None else self.ctx)
        finally:
            for name, value in saved.items():
                if value is None:
                    os.environ.pop(name, None)
                else:
                    os.environ[name] = value
        return code, json.loads(stream.getvalue())

    @staticmethod
    def pid_alive(pid):
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return False
        except PermissionError:
            return True
        return True

    @unittest.skipUnless(flow.FLOW, "FLOW_BIN is required")
    def test_generate_timeout_kills_slow_pi_and_returns_incomplete_without_patch(self):
        limit = 3
        repo = flow.Repository(self.tmp / "timeout-repo", files={"catalog.py": CATALOG_SOURCE.encode()})
        (repo.bin / "python3").symlink_to(sys.executable)
        marker = self.tmp / "slow-pi.pid"
        script = (
            "#!/usr/bin/env python3\nimport os, sys, time\n"
            "if '--list-models' in sys.argv:\n"
            "    print('provider model context max-out thinking images')\n"
            "    print('openai-codex gpt-6.3-astra 100000 10000 yes yes')\n"
            "    for role in ['explore','plan','plan_review','code','tests','mini_review','review','amend_analysis','ask']:\n"
            "        print('fixture model-' + role + ' 100000 10000 yes ' + ('yes' if role == 'explore' else 'no'))\n"
            "    sys.exit(0)\n"
            "with open(" + repr(str(marker)) + ", 'w') as handle:\n"
            "    handle.write(str(os.getpid()))\n"
            "time.sleep(8)\n"
        )
        pi = repo.bin / "pi"
        pi.write_text(script, encoding="utf-8")
        pi.chmod(0o700)
        profile = repo.private("profile.json", json.dumps(profile_data()))
        task = repo.private("task.txt", TASK)
        base = flow.git(repo.repo, "rev-parse", "HEAD").stdout.decode().strip()
        ctx = {**self.ctx, "base_sha": base}
        bundle = self.tmp / "bundle"
        args = SimpleNamespace(repo=repo.repo, binary=Path(flow.FLOW).resolve(), task=task,
                               profile=profile, bundle=bundle, env_file=None)
        env = {"PATH": str(repo.bin), "HOME": str(self.tmp)}
        with patch.dict(os.environ, env, clear=True), patch.object(ci, "GENERATION_TIMEOUT", limit):
            ci.generate(args, ctx)
        self.assertTrue(marker.is_file(), "fake Pi did not start before timeout")
        pid = int(marker.read_text())
        self.assertFalse(self.pid_alive(pid), "fake Pi survived generation timeout")
        self.assertFalse((bundle / "result.patch").exists())
        row = json.loads((bundle / "receipt.json").read_bytes())
        self.assertEqual((row["status"], row["reason_code"]), ("incomplete", "unconfirmed_run"))
        self.assertIsNone(row["patch_sha256"])
        self.assertIsNone(row["verification"])

    def test_probe_static_validation_accepts_happy_and_rejects_executable_tests(self):
        self.assertIsInstance(probe.validate_candidate(CATALOG_SOURCE.encode(), CATALOG_FIXED.encode()), ast.Module)
        self.assertIsInstance(probe.validate_candidate(CATALOG_HELPER_SOURCE.encode(),
                                                       CATALOG_HELPER_FIXED.encode()), ast.Module)
        self.assertIsInstance(probe.validate_tests(CATALOG_TESTS.encode()), ast.Module)
        candidate_bad = {
            "top-level side effect": CATALOG_FIXED + "\nprint('side effect')\n",
            "early exit": CATALOG_FIXED + "\nraise SystemExit(0)\n",
            "redefinition": CATALOG_FIXED + "\ndef lookup(sku):\n    return None\n",
            "invalid bytes": None,
            "invalid syntax": "def lookup(:\n",
        }
        for name, source in candidate_bad.items():
            with self.subTest(candidate=name):
                with self.assertRaises(ValueError):
                    probe.validate_candidate(CATALOG_SOURCE.encode(),
                                             b"\xff" if source is None else source.encode())
        assertion = 'self.assertEqual(lookup("007"), "Bond")'
        tests_bad = {
            "wrong assertion": CATALOG_TESTS.replace(assertion, 'self.assertEqual(lookup("7"), "Bond")'),
            "empty assertion": CATALOG_TESTS.replace(assertion, "pass"),
            "early exit": CATALOG_TESTS + "\nraise SystemExit(0)\n",
            "redefinition": CATALOG_TESTS.replace("from catalog import lookup",
                                                   "from catalog import lookup\nlookup = lambda sku: 'Bond'"),
            "empty file": "",
        }
        for name, source in tests_bad.items():
            with self.subTest(tests=name):
                with self.assertRaises(ValueError):
                    probe.validate_tests(source.encode())

    def test_probe_candidate_runs_all_allowed_tests_and_baseline_only_required(self):
        root = self.tmp / "probe-run"
        (root / "tests").mkdir(parents=True)
        (root / "baseline.py").write_bytes(CATALOG_SOURCE.encode())
        (root / "catalog.py").write_bytes(CATALOG_FIXED.encode())
        tests = root / "tests" / "test_catalog.py"
        bad = CATALOG_TESTS.replace('self.assertEqual(lookup("7"), "Seven")',
                                    'self.assertEqual(lookup("7"), "Bond")')
        self.assertNotEqual(bad, CATALOG_TESTS)

        def run(variant):
            result = subprocess.run(
                [sys.executable, "-B", str(EXAMPLE / "probe.py"), str(root), "regression",
                 str(root / "baseline.py"), variant],
                capture_output=True, text=True, timeout=30,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            return json.loads(result.stdout)

        tests.write_text(bad, encoding="utf-8")
        self.assertEqual(run("baseline"), {"id": probe.TEST_ID, "failure": "AssertionError: 'Seven' != 'Bond'"})
        self.assertEqual(run("candidate"), {"id": probe.TEST_ID, "failure": probe.CANDIDATE_TEST_FAILURE})
        tests.write_text(CATALOG_TESTS, encoding="utf-8")
        self.assertEqual(run("candidate"), {"id": probe.TEST_ID, "failure": None})
        tests.write_text(CATALOG_TESTS + "\nraise SystemExit(0)\n", encoding="utf-8")
        self.assertEqual(run("candidate"), probe.REJECTED)

    def test_generation_diagnostic_prints_only_whitelisted_stage_and_reason(self):
        out = self.tmp / "diag"
        out.mkdir()
        rows = [
            {"stage": "run", "event": "started", "attempt_id": "run", "revision": 1, "apply_changes": False},
            {"stage": "code", "event": "finished", "attempt_id": "r1:1", "revision": 1,
             "reason_code": "pi_role_schema", "summary": "private task text"},
            {"stage": "run", "event": "finished", "attempt_id": "run", "revision": 1,
             "status": "error", "reason_code": "flow_error"},
        ]

        def emit(*args):
            stream = io.StringIO()
            with contextlib.redirect_stderr(stream):
                ci.generation_diagnostic(out, *args)
            return stream.getvalue()

        (out / "journal.jsonl").write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")
        self.assertEqual(emit(3, "flow_error"), "stage=code reason_code=pi_role_schema\n")
        self.assertEqual(emit(None, "unconfirmed_run"), "stage=run reason_code=timeout\n")
        rows[1].update(stage="private stage", reason_code="private reason")
        (out / "journal.jsonl").write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")
        self.assertEqual(emit(3, "flow_error"), "stage=run reason_code=flow_error\n")

    def test_verify_distinguishes_candidate_rejection_from_environment_failure(self):
        repo = flow.Repository(self.tmp / "verify-repo", files={"catalog.py": CATALOG_SOURCE.encode()})
        base = flow.git(repo.repo, "rev-parse", "HEAD").stdout.decode().strip()
        ctx = {**self.ctx, "base_sha": base}
        patch_bytes = b"candidate patch\n"
        row = self.candidate_row(**ctx, patch_sha256=ci.digest(patch_bytes))
        bundle = self.tmp / "verify-bundle"
        bundle.mkdir()
        (bundle / "receipt.json").write_bytes(ci.encoded(row) + b"\n")
        (bundle / "result.patch").write_bytes(patch_bytes)
        args = SimpleNamespace(repo=repo.repo, bundle=bundle, image=ci.IMAGE, env_file=None)
        baseline, candidate = self.tmp / "verify-baseline", self.tmp / "verify-candidate"
        baseline.mkdir()
        candidate.mkdir()

        def raises(error):
            def action(*args, **kwargs):
                raise error
            return action

        def run_verify(container=None, materialize=None):
            saved = os.environ.get(ci.GENERATION)
            os.environ[ci.GENERATION] = ci.encoded(row).decode()
            out, err = io.StringIO(), io.StringIO()
            action = container or raises(AssertionError("container must not run"))
            try:
                with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                    with patch.object(ci, "materialize", side_effect=materialize or (lambda *a: (baseline, candidate))), \
                            patch.object(ci, "container", side_effect=action):
                        ci.verify(args, ctx)
            finally:
                if saved is None:
                    os.environ.pop(ci.GENERATION, None)
                else:
                    os.environ[ci.GENERATION] = saved
            return json.loads(out.getvalue()), err.getvalue()

        data, diag = run_verify(container=lambda *a, **k: ci.encoded(probe.REJECTED) + b"\n")
        self.assertEqual((data["status"], data["reason_code"]), ("ci_failed", "candidate_rejected"))
        self.assertEqual(diag, "stage=response reason_code=candidate_rejected\n")
        code, result = self.run_finish(ci.encoded(row).decode(), ci.encoded(data).decode(), ctx=ctx)
        self.assertEqual((code, result["status"], result["reason_code"]), (1, "ci_failed", "candidate_rejected"))

        data, diag = run_verify(container=raises(OSError("docker unavailable")))
        self.assertEqual((data["status"], data["reason_code"]), ("ci_error", "verification_incomplete"))
        self.assertEqual(diag, "stage=docker reason_code=verification_incomplete\n")
        code, result = self.run_finish(ci.encoded(row).decode(), ci.encoded(data).decode(), ctx=ctx)
        self.assertEqual((code, result["status"], result["reason_code"]), (3, "ci_error", "verification_incomplete"))

        data, diag = run_verify(materialize=raises(probe.CandidateRejected("bad patch")))
        self.assertEqual((data["status"], data["reason_code"]), ("ci_failed", "candidate_rejected"))
        self.assertEqual(diag, "stage=patch reason_code=candidate_rejected\n")
        with self.assertRaises(probe.CandidateRejected):
            with tempfile.TemporaryDirectory(dir=self.tmp) as temp:
                ci.materialize(repo.repo, base, b"bad patch\n", Path(temp))

    def test_verify_rejects_malformed_and_unapplicable_patch_as_candidate_rejected(self):
        repo = flow.Repository(self.tmp / "patch-form", files={"catalog.py": CATALOG_SOURCE.encode()})
        base = flow.git(repo.repo, "rev-parse", "HEAD").stdout.decode().strip()
        work = self.tmp / "patch-source"
        (work / "baseline").mkdir(parents=True)
        (work / "tree" / "tests").mkdir(parents=True)
        (work / "baseline" / "catalog.py").write_bytes(CATALOG_SOURCE.encode())
        (work / "tree" / "catalog.py").write_bytes(CATALOG_FIXED.encode())
        (work / "tree" / "tests" / "test_catalog.py").write_bytes(CATALOG_TESTS.encode())
        valid = subprocess.run(
            ["/usr/bin/git", "diff", "--no-index", "--no-prefix", "--no-color", "--no-renames",
             "--full-index", "--", "baseline", "tree"],
            cwd=work, capture_output=True,
        ).stdout
        self.assertTrue(valid)

        def passing_container(root, image, mode, requests=b""):
            name = Path(root).name
            if mode == "behavior":
                values = ci.OLD if name == "baseline" else ci.NEW
                ids = [json.loads(line)["id"] for line in requests.splitlines()]
                return b"".join(ci.encoded({"id": key, "value": values[key]}) + b"\n" for key in ids)
            failure = ci.OLD_FAILURE if name == "baseline" else None
            return ci.encoded({"id": ci.TEST_ID, "failure": failure}) + b"\n"

        def unexpected(*args, **kwargs):
            raise AssertionError("container must not run for rejected patch")

        bundle = self.tmp / "patch-bundle"
        bundle.mkdir()

        def run_patch(patch_bytes, container, git_impl=None, target_repo=repo, target_base=base):
            ctx = {**self.ctx, "base_sha": target_base}
            row = self.candidate_row(**ctx, patch_sha256=ci.digest(patch_bytes))
            (bundle / "receipt.json").write_bytes(ci.encoded(row) + b"\n")
            (bundle / "result.patch").write_bytes(patch_bytes)
            args = SimpleNamespace(repo=target_repo.repo, bundle=bundle, image=ci.IMAGE, env_file=None)
            saved = os.environ.get(ci.GENERATION)
            os.environ[ci.GENERATION] = ci.encoded(row).decode()
            out, err = io.StringIO(), io.StringIO()
            try:
                with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                    with contextlib.ExitStack() as stack:
                        stack.enter_context(patch.object(ci, "container", container))
                        if git_impl is not None:
                            stack.enter_context(patch.object(ci, "git", git_impl))
                        ci.verify(args, ctx)
            finally:
                if saved is None:
                    os.environ.pop(ci.GENERATION, None)
                else:
                    os.environ[ci.GENERATION] = saved
            return row, json.loads(out.getvalue()), err.getvalue()

        row, data, diag = run_patch(valid, passing_container)
        self.assertEqual((data["status"], data["reason_code"]), ("passed", None))
        self.assertEqual(diag, "")
        code, result = self.run_finish(ci.encoded(row).decode(), ci.encoded(data).decode(), ctx={key: row[key] for key in self.ctx})
        self.assertEqual((code, result["status"], result["verification"]), (0, "verified", "project_ci"))

        header = re.search(rb"@@ -(\d+),(\d+) \+(\d+),(\d+) @@", valid)
        self.assertIsNotNone(header)
        bad_count = (valid[:header.start()]
                     + b"@@ -%s,%d +%s,%d @@" % (header[1], int(header[2]) + 1, header[3], int(header[4]))
                     + valid[header.end():])
        removed = next(line for line in valid.splitlines(keepends=True)
                       if line.startswith(b"-") and not line.startswith(b"---"))
        bad_context = valid.replace(removed, b"-    return CATALOG.get('missing')\n", 1)
        missing_tests = valid.split(b"diff --git tree/tests/test_catalog.py")[0]
        tests_section = valid[valid.index(b"diff --git tree/tests/test_catalog.py"):]
        source_lines = CATALOG_SOURCE.splitlines(keepends=True)
        context = "".join(" " + line for line in source_lines).encode()
        noop_catalog = (
            b"diff --git baseline/catalog.py tree/catalog.py\n"
            b"index " + b"1" * 40 + b".." + b"2" * 40 + b" 100644\n"
            b"--- baseline/catalog.py\n+++ tree/catalog.py\n"
            + ("@@ -1,%d +1,%d @@\n" % (len(source_lines), len(source_lines))).encode() + context
        )
        wrong_paths = noop_catalog + tests_section
        existing = flow.Repository(
            self.tmp / "patch-existing",
            files={"catalog.py": CATALOG_SOURCE.encode(), "tests/test_catalog.py": b"import unittest\n"},
        )
        existing_base = flow.git(existing.repo, "rev-parse", "HEAD").stdout.decode().strip()
        real_git = ci.git

        def failing_read_tree(root, *args, data=None):
            if "read-tree" in args:
                raise OSError("private git stderr")
            return real_git(root, *args, data=data)

        for name, patch_bytes, kwargs in [
            ("wrong hunk count", bad_count, {}),
            ("wrong removed context", bad_context, {}),
            ("missing changed path", missing_tests, {}),
            ("wrong changed paths", wrong_paths, {}),
            ("new file already exists", valid, {"target_repo": existing, "target_base": existing_base}),
        ]:
            with self.subTest(name=name):
                bad_row, data, diag = run_patch(patch_bytes, unexpected, **kwargs)
                self.assertEqual((data["status"], data["reason_code"]), ("ci_failed", "candidate_rejected"))
                self.assertEqual(diag, "stage=patch reason_code=candidate_rejected\n")
                code, result = self.run_finish(ci.encoded(bad_row).decode(), ci.encoded(data).decode(),
                                               ctx={key: bad_row[key] for key in self.ctx})
                self.assertEqual((code, result["status"], result["reason_code"]),
                                 (1, "ci_failed", "candidate_rejected"))
        fail_row, data, diag = run_patch(valid, passing_container, git_impl=failing_read_tree)
        self.assertEqual((data["status"], data["reason_code"]), ("ci_error", "verification_incomplete"))
        self.assertEqual(diag, "stage=patch reason_code=verification_incomplete\n")
        self.assertNotIn("private git stderr", diag)
        code, result = self.run_finish(ci.encoded(fail_row).decode(), ci.encoded(data).decode(),
                                       ctx={key: fail_row[key] for key in self.ctx})
        self.assertEqual((code, result["status"], result["reason_code"]),
                         (3, "ci_error", "verification_incomplete"))

    def test_responses_reject_no_result_missing_duplicate_and_extra_cases(self):
        ids = {"leading-zero", "plain"}
        good = (ci.encoded({"id": "leading-zero", "value": "Bond"}) + b"\n"
                + ci.encoded({"id": "plain", "value": "Seven"}) + b"\n")
        self.assertEqual(ci.responses(good, ids, "value"), {"leading-zero": "Bond", "plain": "Seven"})
        cases = {
            "early exit 0 without result": (b"", ids),
            "missing case": (ci.encoded({"id": "leading-zero", "value": "Bond"}) + b"\n", ids),
            "duplicate case": (good + ci.encoded({"id": "leading-zero", "value": "Bond"}) + b"\n", ids),
            "extra case": (good + ci.encoded({"id": "extra", "value": None}) + b"\n", ids),
            "wrong type": (good.replace(b'"Seven"', b"7"), ids),
            "no trailing newline": (good.rstrip(b"\n"), ids),
            "zero cases": (good, set()),
        }
        for name, (data, expected) in cases.items():
            with self.subTest(name=name):
                with self.assertRaises(ValueError):
                    ci.responses(data, expected, "value")

    def test_project_checks_require_complete_truthful_probe_results(self):
        baseline, candidate = self.tmp / "baseline", self.tmp / "candidate"
        baseline.mkdir()
        candidate.mkdir()

        def containers(old=ci.OLD, new=ci.NEW, red=ci.OLD_FAILURE, green=None, empty=False):
            def fake(root, image, mode, requests=b""):
                if empty:
                    return b""
                name = Path(root).name
                if mode == "behavior":
                    values = old if name == "baseline" else new
                    ids = [json.loads(line)["id"] for line in requests.splitlines()]
                    return b"".join(ci.encoded({"id": key, "value": values[key]}) + b"\n" for key in ids)
                failure = red if name == "baseline" else green
                return ci.encoded({"id": ci.TEST_ID, "failure": failure}) + b"\n"
            return fake

        with patch.object(ci, "container", containers()):
            self.assertEqual(ci.project_checks(baseline, candidate, ci.IMAGE), ("passed", None))
        for name, fake, expected in [
            ("old code already passes", containers(old=ci.NEW), ("ci_failed", "regression_not_reproduced")),
            ("wrong old failure", containers(red="AssertionError: 'x' != 'Bond'"), ("ci_failed", "regression_not_reproduced")),
            ("candidate behavior wrong", containers(new=ci.OLD), ("ci_failed", "candidate_check_failed")),
            ("candidate fails generated test", containers(green="AssertionError: boom"), ("ci_failed", "candidate_check_failed")),
            ("candidate extra test fails", containers(green=probe.CANDIDATE_TEST_FAILURE),
             ("ci_failed", "candidate_check_failed")),
        ]:
            with self.subTest(name=name), patch.object(ci, "container", fake):
                self.assertEqual(ci.project_checks(baseline, candidate, ci.IMAGE), expected)
        with patch.object(ci, "container", containers(empty=True)):
            with self.assertRaises(ValueError):
                ci.project_checks(baseline, candidate, ci.IMAGE)
        with patch.object(ci, "container", lambda *a, **k: ci.encoded(probe.REJECTED) + b"\n"):
            with self.assertRaises(probe.CandidateRejected):
                ci.probe_responses(baseline, ci.IMAGE, "behavior", set(ci.CASES), "value")
        def docker_fail(*a, **k):
            raise OSError("docker unavailable")
        with patch.object(ci, "container", docker_fail):
            with self.assertRaises(ci.DockerCheckError):
                ci.probe_responses(baseline, ci.IMAGE, "behavior", set(ci.CASES), "value")

    def test_patch_paths_reject_extra_files_pretest_gitattributes_and_incomplete_patch(self):
        valid = patch_section(ci.CODE_PATH) + patch_section(ci.TEST_PATH, created=True, added=("import unittest",))
        self.assertEqual(ci.patch_paths(valid.encode()), {ci.CODE_PATH, ci.TEST_PATH})
        for name, patch_text in [
            ("pretest package.json", valid + patch_section("package.json", added=('"pretest": "false"',))),
            ("gitattributes", valid + patch_section(".gitattributes", created=True, added=("* -text",))),
            ("gitattributes changed", patch_section(ci.CODE_PATH) + patch_section(ci.TEST_PATH, created=True)
             + patch_section(".gitattributes", added=("*.py -text",))),
            ("missing tests", patch_section(ci.CODE_PATH)),
            ("duplicate section", valid + patch_section(ci.TEST_PATH, created=True, added=("x = 1",))),
        ]:
            with self.subTest(name=name):
                with self.assertRaises(ValueError):
                    ci.patch_paths(patch_text.encode())

    def test_receipt_binds_sha_attempt_patch_and_verification(self):
        row = self.candidate_row()
        raw = ci.encoded(row)
        self.assertEqual(ci.receipt(self.ctx, raw), row)
        for name, changes in [
            ("stale attempt", {"run_attempt": "2"}),
            ("stale run", {"run_id": "2"}),
            ("other base sha", {"base_sha": "9" * 40}),
            ("other workflow", {"workflow_id": "other"}),
            ("missing patch hash", {"patch_sha256": None}),
            ("missing verification", {"verification": None}),
            ("wrong verification", {"verification": "project_ci"}),
            ("bad hash", {"task_sha256": "d" * 63}),
            ("extra field", {"extra": True}),
        ]:
            with self.subTest(name=name):
                with self.assertRaises(ValueError):
                    ci.receipt(self.ctx, ci.encoded(self.candidate_row(**changes)))

    def test_finish_requires_verified_matching_check_for_candidate(self):
        row = self.candidate_row()
        generation = ci.encoded(row).decode()
        check = {
            "generation_sha256": ci.digest(ci.encoded(row)),
            "patch_sha256": row["patch_sha256"],
            "status": "passed",
            "reason_code": None,
        }
        code, result = self.run_finish(generation, ci.encoded(check).decode())
        self.assertEqual((code, result["status"], result["reason_code"], result["verification"]),
                         (0, "verified", None, "project_ci"))
        for name, verification, changes in [
            ("no verification flag", ci.encoded(check).decode(), {"verification_ok": False}),
            ("no verification env", None, {}),
            ("swapped patch", ci.encoded({**check, "patch_sha256": "2" * 64}).decode(), {}),
            ("swapped generation", ci.encoded({**check, "generation_sha256": "0" * 64}).decode(), {}),
            ("wrong reason", ci.encoded({**check, "status": "ci_failed", "reason_code": "other"}).decode(), {}),
        ]:
            with self.subTest(name=name):
                code, result = self.run_finish(generation, verification, **changes)
                self.assertEqual((code, result["status"], result["reason_code"]),
                                 (3, "ci_error", "verification_incomplete"))
        code, result = self.run_finish(generation, ci.encoded({**check, "status": "ci_failed",
                                                               "reason_code": "regression_not_reproduced"}).decode())
        self.assertEqual((code, result["status"], result["reason_code"]),
                         (1, "ci_failed", "regression_not_reproduced"))
        needs = ci.encoded(self.candidate_row(status="needs_input", reason_code="question_wait_disabled",
                                              patch_sha256=None, verification=None)).decode()
        code, result = self.run_finish(needs, None, generation_ok=True, verification_ok=True)
        self.assertEqual((code, result["status"], result["reason_code"]),
                         (2, "needs_input", "question_wait_disabled"))
        code, result = self.run_finish(generation, ci.encoded(check).decode(), generation_ok=False)
        self.assertEqual((code, result["status"], result["reason_code"], result["verification"]),
                         (3, "incomplete", "unconfirmed_generation", None))

    def test_verify_rejects_substituted_patch_and_stale_attempt_without_container(self):
        repo = flow.Repository(self.tmp / "repo")
        base = flow.git(repo.repo, "rev-parse", "HEAD").stdout.decode().strip()
        ctx = {**self.ctx, "base_sha": base}
        row = self.candidate_row(**ctx)
        bundle = self.tmp / "bundle"
        bundle.mkdir()
        (bundle / "receipt.json").write_bytes(ci.encoded(row) + b"\n")
        (bundle / "result.patch").write_bytes(b"tampered patch\n")
        args = SimpleNamespace(repo=repo.repo, bundle=bundle, image=ci.IMAGE, env_file=None)
        calls = []
        stale = self.candidate_row(**{**ctx, "run_attempt": "2"})
        with patch.object(ci, "container", lambda *a, **k: calls.append(a)):
            stream = io.StringIO()
            saved = os.environ.get(ci.GENERATION)
            os.environ[ci.GENERATION] = ci.encoded(row).decode()
            try:
                with contextlib.redirect_stdout(stream):
                    ci.verify(args, ctx)
            finally:
                if saved is None:
                    os.environ.pop(ci.GENERATION, None)
                else:
                    os.environ[ci.GENERATION] = saved
            result = json.loads(stream.getvalue())
            self.assertEqual((result["status"], result["reason_code"]), ("ci_error", "verification_incomplete"))
            self.assertEqual(calls, [])
            os.environ[ci.GENERATION] = ci.encoded(stale).decode()
            try:
                with self.assertRaises(ValueError):
                    ci.verify(args, ctx)
            finally:
                if saved is None:
                    os.environ.pop(ci.GENERATION, None)
                else:
                    os.environ[ci.GENERATION] = saved
            self.assertEqual(calls, [])


if __name__ == "__main__":
    unittest.main()

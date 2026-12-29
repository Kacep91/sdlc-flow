"""Запускаем CLI из FLOW_BIN с изолированными заглушками Pi и Claude"""

import json
import unittest

from tests import test_flow_autonomy as flow
from tests import test_subscription_routes as routes


STRUCTURE = {"argv": ["sdlc", "structure"], "red_exit_codes": [1]}
TEST_PATH = "tests/test_slug.py"
REJECTION = {"status": "reject", "reason": "Remove the debug marker", "repair_paths": ["slug.py"]}


def code(text):
    return {"status": "ok", "files": [{"path": "slug.py", "text": text}]}


def red_config():
    profile = flow.direct_config()
    profile["roles"]["review"] = {"provider": "openai-codex", "model": "gpt-6.3-astra", "thinking": "medium"}
    return profile


def requests(repo, role):
    return [c["request"] for c in repo.calls() if c["request"]["role"] == role]


@unittest.skipUnless(flow.FLOW, "FLOW_BIN must point at the private Go Flow binary")
class FlowQualityTest(unittest.TestCase):
    setUp = flow.FlowAutonomyTest.setUp
    fixture = flow.FlowAutonomyTest.fixture

    def run_flow(self, repo, profile, expected=0, automatic=False):
        result = repo.run("out", task=repo.private("task.md", flow.TASK), config=repo.config(profile),
                          extra=["--auto"] if automatic else [])
        out = repo.root / "out"
        self.assertEqual(result.returncode, expected, result.stderr)
        self.assertEqual((out / "result.patch").exists(), expected == 0)
        return flow.journal(out)

    def test_authors_and_reviewers_can_share_one_model(self):
        repo = self.fixture()
        profile = flow.direct_config()
        roles = ("code", "tests", "mini_review", "review")
        for role in roles:
            profile["roles"][role] = profile["roles"]["code"]
        self.run_flow(repo, profile)
        for role in roles:
            calls = [c["argv"] for c in repo.calls() if c["request"]["role"] == role]
            self.assertEqual([args[args.index("--model") + 1] for args in calls], ["model-code"], role)

    def test_actual_authors_and_prior_rejection_after_fallback_and_correction(self):
        repo = routes.Fixture(self.tmp / "fallback")
        quota = {"_stop_reason": "error", "_error_message": routes.weekly("2030-01-01T00:00:00Z")}
        repo.scenario(flow.happy_scenario(
            code=[code(flow.CODE_TEXT + "# debug\n"), quota, {"_assistant_text": "bad"}, code(flow.CODE_TEXT)],
            mini_review=[REJECTION, {"status": "approve", "reason": "fixed"}]))
        rows = self.run_flow(repo, routes.v2_config(format_correction="direct"))
        first, second = [r["package"] for r in requests(repo, "mini_review")]
        final = requests(repo, "review")[0]["package"]
        primary = {"role": "code", "provider": "command-code", "model": "z-ai/glm-5.3-flash"}
        fallback = {"role": "code", "provider": "opencode-go", "model": "glm-5.3-flash"}
        tests = {"role": "tests", "provider": "command-code", "model": "deepseek/deepseek-v4.1-flash"}
        self.assertEqual(first["authors"], [primary, tests])
        self.assertEqual(second["authors"], [primary, fallback, tests])
        self.assertEqual(final["authors"], second["authors"])
        self.assertNotIn("prior_rejection", first)
        self.assertEqual(second["prior_rejection"], {k: REJECTION[k] for k in ("reason", "repair_paths")})
        self.assertNotIn("acceptance", second)
        self.assertNotIn("prior_rejection", final)
        self.assertNotIn(REJECTION["reason"], json.dumps(final))
        self.assertEqual(final["acceptance"], {"revision": 1, "candidate_attempt": 2, "replay": "ok", "mini_review": "approve"})
        self.assertEqual(routes.role_calls(repo, "code")[-2:], [("opencode-go", "glm-5.3-flash", "low")] * 2)
        self.assertEqual(rows[-1]["pi_usage"]["corrections"], 1)
        self.assertEqual(rows[-1]["pi_usage"]["advisors"], 0)

    def test_empty_patch_stops_before_checks_even_after_repair(self):
        for repair in (False, True):
            with self.subTest(repair=repair):
                repo = self.fixture(str(repair), files={"slug.py": flow.SOURCE.encode(), TEST_PATH: flow.TESTS_TEXT.encode()},
                                    code=[code(flow.CODE_TEXT), code(flow.SOURCE)] if repair else code(flow.SOURCE),
                                    mini_review=REJECTION)
                profile = flow.direct_config()
                profile["input_paths"].append(TEST_PATH)
                rows = self.run_flow(repo, profile, 2)
                self.assertEqual(rows[-1]["reason_code"], "empty_patch")
                for stage in ("check:1", "replay", "mini_review"):
                    self.assertEqual(sum(r["stage"] == stage and r["event"] == "started" for r in rows), int(repair))
                self.assertFalse(requests(repo, "review"))

    def test_unchanged_repair_never_rechecks_or_publishes_the_same_candidate(self):
        for red in (True, False):
            with self.subTest(red=red):
                repo = self.fixture(str(red), code=code(flow.SOURCE if red else flow.CODE_TEXT + "# debug\n"),
                                    red_advisor={"author": "code", "repair_paths": ["slug.py"]},
                                    mini_review=[REJECTION, flow.happy_scenario()["mini_review"]])
                rows = self.run_flow(repo, red_config(), 2)
                self.assertEqual(rows[-1]["reason_code"], "repair_unchanged")
                self.assertEqual(len(requests(repo, "code")), 2)
                self.assertEqual(len(requests(repo, "mini_review")), 0 if red else 1)
                self.assertFalse(requests(repo, "review"))
                self.assertFalse((repo.root / "out/revision-1/candidate-2").exists())

    def test_structure_repairs_only_the_reported_file_without_an_advisor(self):
        for role in ("code", "tests"):
            with self.subTest(role=role):
                target = "broken.json"
                responses = [{"status": "ok", "files": [{"path": target, "text": text}]} for text in ("{", "{}")]
                repo = self.fixture(role, **{role: responses})
                profile = flow.direct_config(checks=[STRUCTURE])
                profile["write_paths"][role].append(target)
                rows = self.run_flow(repo, profile)
                self.assertEqual(rows[-1]["pi_usage"]["advisors"], 0)
                repair = requests(repo, role)[1]["package"]
                self.assertEqual(repair["write_paths"], [target])
                self.assertEqual(repair["repair"]["check"]["failed_path"], target)
                self.assertEqual([r["status"] for r in rows if r["stage"] == "check:1" and r["event"] == "finished"],
                                 ["red", "ok"])
                self.assertTrue(requests(repo, "mini_review") and requests(repo, "review"))

    def test_long_check_output_is_bounded_for_repair_and_reviews_only(self):
        for limit in (65536, 6144):
            with self.subTest(limit=limit):
                repo = self.fixture(str(limit), code=[code(flow.SOURCE), code(flow.CODE_TEXT)],
                                    red_advisor={"author": "code", "repair_paths": ["slug.py"]})
                profile = red_config()
                profile["limits"]["input_bytes"] = limit
                entry = profile["checks"][0]
                entry["argv"][-1] = 'print("BEGIN" + "字" * 30000 + "END")\n' + flow.CHECK_SCRIPT
                self.run_flow(repo, profile)
                for i in (1, 2):
                    local = repo.root / f"out/revision-1/candidate-{i}/checks.json"
                    self.assertEqual(json.loads(local.read_text())[0]["stdout"], "BEGIN" + "字" * 30000 + "END\n")
                repair = requests(repo, "code")[1]["package"]["repair"]["check"]
                self.assertEqual(repair["exit_code"], 4)
                reviews = [requests(repo, role)[0]["package"]["checks"][0] for role in ("mini_review", "review")]
                for check in [repair, *reviews]:
                    self.assertEqual(check["argv"], entry["argv"])
                    if limit == 6144:
                        self.assertNotIn("stdout", check)
                        self.assertNotIn("stderr", check)
                    else:
                        self.assertLessEqual(len(check["stdout"].encode()), 4096)
                        self.assertTrue(check["stdout"].startswith("BEGIN"))
                        self.assertIn("[truncated]", check["stdout"])
                        self.assertNotIn("\ufffd", check["stdout"])
                        self.assertTrue(check["stdout"].endswith("END\n"))

    def test_amendment_queued_during_empty_write_is_applied(self):
        repo = self.fixture(files={"slug.py": flow.SOURCE.encode(), TEST_PATH: flow.TESTS_TEXT.encode()},
                            code=[dict(code(flow.SOURCE), _touch="writing", _wait_for="go"), code(flow.CODE_TEXT)],
                            amend_analysis={"status": "ok", "effect": "contract", "paths": ["slug.py"], "checkIds": []})
        _, receipt, prepared, task, config = repo.prepare()
        self.assertTrue(receipt["ready"], receipt)
        process = repo.run_background("out", prepared=prepared, task=task, config=config)
        self.addCleanup(lambda: process.poll() is None and process.kill())
        try:
            self.assertTrue(flow.wait_for(repo.log / "writing"))
            self.assertEqual(repo.amend("out", "change", "Collapse repeated separators").returncode, 0)
        finally:
            (repo.log / "go").touch()
            _, stderr = process.communicate(timeout=30)
        self.assertEqual(process.returncode, 0, stderr)
        out = repo.root / "out"
        self.assertEqual(flow.journal(out)[-1]["revision"], 2)
        self.assertFalse((out / "revision-1/candidate-1").exists())
        self.assertTrue((out / "result.patch").read_bytes())

    def test_old_code_gets_candidate_tests_and_only_exit_codes_reach_reviews(self):
        for name, old_exit in [("disabled", None), ("distinguishes", 4), ("passes_both", 0), ("unknown", 7)]:
            with self.subTest(name=name):
                tests = flow.TESTS_TEXT
                if old_exit == 0:
                    tests = tests.split("    def test_collapses")[0]
                repo = self.fixture(name, tests={"status": "ok", "files": [{"path": TEST_PATH, "text": tests}]})
                entry = flow.base_config()["checks"][0]
                if old_exit is not None:
                    entry["old_code"] = True
                if old_exit == 7:
                    entry["argv"][-1] = flow.CHECK_SCRIPT.replace("else 4", "else 7")
                rows = self.run_flow(repo, flow.direct_config(checks=[STRUCTURE, entry]), 3 if old_exit == 7 else 0)
                structure = next(r for r in rows if r["stage"] == "check:1" and r["event"] == "finished")
                self.assertEqual(structure["check_kind"], "structure")
                tree = repo.root / "out/revision-1/candidate-1/old-code"
                self.assertEqual(tree.exists(), old_exit is not None)
                if old_exit is not None:
                    self.assertEqual((tree / "slug.py").read_text(), flow.SOURCE)
                    self.assertEqual((tree / TEST_PATH).read_text(), tests)
                if old_exit == 7:
                    self.assertEqual(rows[-1]["status"], "unknown")
                    self.assertFalse(requests(repo, "mini_review") or requests(repo, "review"))
                    continue
                for role in ("mini_review", "review"):
                    request = requests(repo, role)[0]
                    self.assertIn("without executing code or tests", request["instruction"])
                    expected = None if old_exit is None else [{"id": "check:2", "exit_code": old_exit}]
                    self.assertEqual(request["package"].get("old_code_checks"), expected)
                    self.assertNotIn("AssertionError", json.dumps(request))

    def test_length_is_unknown_without_retry(self):
        repo = self.fixture(explore={"_stop_reason": "length"}, format_advisor={"action": "correct"})
        rows = self.run_flow(repo, flow.direct_config(), 3)
        self.assertEqual(rows[-2]["protocol_kind"], "length")
        self.assertEqual(rows[-1]["status"], "unknown")
        self.assertEqual(len(repo.calls()), 1)

    def test_format_correction_stops_on_unknown_or_forbidden_target(self):
        malformed = {"_assistant_text": "bad JSON"}
        for name, first, attempts in [("off", malformed, 1), ("direct", malformed, 2),
                                     ("unknown", {"_stream": "unsettled"}, 1),
                                     ("forbidden", flow.happy_scenario()["tests"], 1)]:
            with self.subTest(name=name):
                repo = self.fixture(name, code=[first, malformed, code(flow.CODE_TEXT)], format_advisor={"action": "correct"})
                rows = self.run_flow(repo, flow.direct_config(format_correction="off" if name == "off" else "direct"), 3)
                self.assertEqual(len(requests(repo, "code")), attempts)
                self.assertEqual(rows[-1]["pi_usage"]["corrections"], attempts - 1)
                self.assertFalse(requests(repo, "format_advisor") or requests(repo, "mini_review"))

    def test_mini_cannot_repair_across_writers_or_outside_scope(self):
        for name, paths in [("mixed", ["slug.py", TEST_PATH]), ("foreign", ["other.py"]), ("escape", ["../other.py"])]:
            with self.subTest(name=name):
                repo = self.fixture(name, mini_review=[dict(REJECTION, repair_paths=paths), flow.happy_scenario()["mini_review"]])
                rows = self.run_flow(repo, flow.direct_config(format_correction="direct"), 2)
                self.assertEqual(rows[-1].get("reason_code"), "repair_unresolved")
                self.assertEqual(len(requests(repo, "mini_review")), 1)
                self.assertFalse(requests(repo, "review"))

    def test_red_and_mini_share_the_repair_limit(self):
        repo = self.fixture(code=[code(flow.SOURCE), code(flow.CODE_TEXT + "# debug\n")],
                            red_advisor={"author": "code", "repair_paths": ["slug.py"]}, mini_review=REJECTION)
        rows = self.run_flow(repo, red_config(), 2)
        self.assertEqual(rows[-1]["reason_code"], "repair_limit")
        self.assertEqual(len(requests(repo, "code")), 2)
        self.assertEqual(len(requests(repo, "mini_review")), 1)
        self.assertFalse(requests(repo, "review"))

    def test_single_writer_never_calls_absent_owner(self):
        for role, missing in [("code", "tests"), ("tests", "code")]:
            for red in (False, True):
                with self.subTest(role=role, red=red):
                    selection = dict(flow.happy_scenario()["explore"], read=["slug.py"], code=["slug.py"], tests=[TEST_PATH])
                    selection[missing] = []
                    repo = self.fixture(role + str(red), explore=selection)
                    check = {"argv": ["false"], "red_exit_codes": [1]} if red else STRUCTURE
                    profile = flow.base_config(automatic={"roots": ["."]}, allow_single_writer=True, checks=[check])
                    rows = self.run_flow(repo, profile, 2 if red else 0, automatic=True)
                    self.assertFalse(requests(repo, missing))
                    self.assertEqual(len(requests(repo, role)), 1)
                    if red:
                        self.assertEqual(rows[-1]["reason_code"], "repair_reviewer_missing")
                        self.assertFalse(requests(repo, "red_advisor"))
                    else:
                        for reviewer in ("mini_review", "review"):
                            authors = requests(repo, reviewer)[0]["package"]["authors"]
                            self.assertEqual(authors, [{"role": role, "provider": "fixture", "model": "model-" + role}])

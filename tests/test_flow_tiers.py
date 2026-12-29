"""Проверки встроенного профиля S/M/L через заглушки реальных CLI."""

import subprocess
import unittest

from tests import test_flow_autonomy as flow
from tests import test_flow_resume as resume
from tests import test_flow_start as cli
from tests import test_subscription_routes as routes
from tests.test_flow_quality import REJECTION, TEST_PATH, code, requests

APPROVE = {"status": "approve", "reason": "OK"}
FIX_TESTS = {"status": "reject", "reason": "Add a case", "repair_paths": [TEST_PATH]}
QUESTION = {"status": "question", "question": "Сохранить пробелы?"}


def target(call):
    if "argv" in call:
        args = call["argv"]
        return tuple(args[args.index(flag) + 1] for flag in ("--provider", "--model", "--thinking"))
    return call["provider"], call["model"], call["thinking"]


@unittest.skipUnless(flow.FLOW, "FLOW_BIN must point at the private Go Flow binary")
class TieredReviewTest(unittest.TestCase):
    start = cli.FlowStartTest.start

    def setUp(self):
        cli.FlowStartTest.setUp(self)
        self.task = self.repo.private("task.txt", flow.TASK)
        self.scenario["explore"]["tier"] = "M"
        claude = self.repo.bin / "claude"
        claude.write_text(routes.FAKE_CLAUDE)
        claude.chmod(0o700)

    def launch(self, name="out", *args, expected=0):
        out = self.tmp / name
        result = self.start(self.repo.repo, "--task", self.task, "--out", out,
                            "--committed", "--patch-only", *args, stdin="")
        self.assertEqual(result.returncode, expected, result.stderr)
        self.assertEqual((out / "result.patch").exists(), expected == 0)
        return [c["request"]["role"] for c in self.repo.calls()]

    def test_base_calls_and_models(self):
        deepseek = ("opencode-go", "deepseek-v4.1-flash", "high")
        models = {"plan_review": ("openai-codex", "gpt-6.2-sol", "high"),
                  "review": ("openai-codex", "gpt-6.3-astra", "medium"),
                  "extra_review": ("claude-code", "claude-opus-5-6", "high")}
        for name, tier, tests in (("single", "S", []), ("small", "S", [TEST_PATH]),
                                  ("normal", "M", [TEST_PATH]), ("large", "L", [TEST_PATH])):
            with self.subTest(name=name):
                self.scenario["explore"].update(tier=tier, tests=tests)
                roles = ["explore", "plan", "code", "review"]
                if tests:
                    roles.append("tests")
                if tier != "S":
                    roles.append("plan_review")
                if tier == "L":
                    roles.append("extra_review")
                self.assertCountEqual(self.launch(name), roles)
                for call in self.repo.calls():
                    role = call["request"]["role"]
                    self.assertEqual(target(call), models.get(role, deepseek))
                package = requests(self.repo, "review")[0]["package"]
                self.assertEqual(package["tier"], tier)
                self.assertEqual(package["patch"], (self.tmp / name / "result.patch").read_text())
                self.assertNotIn("mini_review", package["acceptance"])
                if tier == "L":
                    self.assertEqual(package, requests(self.repo, "extra_review")[0]["package"])

    def test_initial_writers_get_own_targets_and_explicit_shared_inputs(self):
        folder = self.tmp / "plain"
        (folder / "tests").mkdir(parents=True)
        files = {"slug.py": flow.SOURCE, TEST_PATH: "# existing tests\n", "shared.py": "LIMIT = 20\n"}
        for path, text in files.items():
            (folder / path).write_text(text)
        self.scenario["explore"]["read"] = ["shared.py"]
        result = self.start(folder, "--patch-only")
        self.assertEqual(result.returncode, 0, result.stderr)
        for role, expected in (("code", ["slug.py", "shared.py"]), ("tests", [TEST_PATH, "shared.py"]),
                               ("plan", files), ("review", files)):
            baseline = requests(self.repo, role)[0]["package"]["baseline"]["files"]
            self.assertEqual({f["path"]: f["text"] for f in baseline}, {p: files[p] for p in expected}, role)

    def test_merge_two_reviews_and_repeat_both_for_changed_patch(self):
        self.scenario["explore"].update(tier="L")
        self.scenario.update(review=[dict(REJECTION, _wait_for="second-review"), APPROVE],
                             extra_review=[dict(FIX_TESTS, _touch="second-review"), APPROVE],
                             code=[code(flow.CODE_TEXT + "# debug\n"), code(flow.CODE_TEXT)],
                             tests=[{"status": "ok", "files": [{"path": TEST_PATH, "text": flow.TESTS_TEXT + "# before\n"}]},
                                    self.scenario["tests"]])
        self.launch()
        code_fix, test_fix = [requests(self.repo, role)[1]["package"] for role in ("code", "tests")]
        self.assertEqual(code_fix["write_paths"], ["slug.py"])
        self.assertEqual(test_fix["write_paths"], [TEST_PATH])
        self.assertEqual(code_fix["implementation"], test_fix["implementation"])
        self.assertEqual(code_fix["repair"], test_fix["repair"])
        for role in ("review", "extra_review"):
            before, after = [r["package"] for r in requests(self.repo, role)]
            self.assertNotEqual(before["patch"], after["patch"])
            self.assertEqual(after["prior_rejection"]["repair_paths"], ["slug.py", TEST_PATH])
            for finding in (REJECTION, FIX_TESTS):
                self.assertIn(finding["reason"], after["prior_rejection"]["reason"])

    def test_two_waves_even_for_two_authors_then_stop(self):
        self.scenario.update(review=dict(REJECTION, repair_paths=["slug.py", TEST_PATH]),
                             code=[code(flow.CODE_TEXT + f"# {n}\n") for n in range(3)])
        self.launch(expected=2)
        self.assertEqual(flow.journal(self.tmp / "out")[-1]["reason_code"], "repair_limit")
        for role in ("code", "tests", "review"):
            self.assertEqual(len(requests(self.repo, role)), 3)

    def test_reject_without_repair_paths_stops_publication(self):
        self.scenario["explore"]["tier"] = "L"
        self.scenario["extra_review"] = {"status": "reject", "reason": "scope is unsafe"}
        self.launch(expected=2)
        self.assertEqual(flow.journal(self.tmp / "out")[-1]["reason_code"], "review_reject")
        self.assertEqual(len(requests(self.repo, "code")), 1)

    def test_repair_question_then_later_review_question_restore_one_wave(self):
        self.scenario.update(review=[dict(REJECTION, repair_paths=["slug.py", TEST_PATH]),
                                     QUESTION, REJECTION, APPROVE],
                             code=[code(flow.CODE_TEXT + "# initial\n"), QUESTION,
                                   code(flow.CODE_TEXT + "# debug\n"), code(flow.CODE_TEXT)])
        self.launch("first", "--defer-questions", expected=2)
        resume.FlowResumeTest.answer(self, self.tmp / "first", "Нет")
        self.launch("second", "--retry-from", self.tmp / "first", "--defer-questions", expected=2)
        self.assertEqual(len(requests(self.repo, "review")), 1)
        resume.FlowResumeTest.answer(self, self.tmp / "second", "Убрать")
        calls = self.launch("last", "--retry-from", self.tmp / "second")
        self.assertEqual(calls, ["review", "code", "review"])
        self.assertEqual(requests(self.repo, "review")[1]["package"]["acceptance"]["candidate_attempt"], 3)

    def test_wrong_effort_stops_without_fallback(self):
        for value in ("low", None):
            with self.subTest(value=value):
                self.scenario["explore"]["_thinking"] = value
                self.assertEqual(self.launch(str(value), expected=3), ["explore"])
                row = next(r for r in flow.journal(self.tmp / str(value))
                           if r["stage"] == "explore" and r["event"] == "finished")
                self.assertEqual(row["protocol_kind"], "thinking")

    def amend_at_plan(self, initial, amended, text):
        plan = self.scenario["plan"]
        self.scenario["explore"]["tier"] = initial
        self.scenario.update(plan=[dict(plan, _touch="planning", _wait_for="go"), plan],
                             amend_analysis={"status": "ok", "effect": "contract", "tier": amended,
                                             "paths": ["slug.py"], "checkIds": []})
        self.repo.scenario(self.scenario)
        out = self.tmp / "out"
        proc = subprocess.Popen([flow.FLOW, self.repo.repo, "--task", self.task, "--out", out,
                                 "--committed", "--patch-only"], cwd=self.cwd, env=self.env,
                                stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.addCleanup(lambda: proc.poll() is None and proc.kill())
        try:
            self.assertTrue(flow.wait_for(self.repo.log / "planning"))
            self.assertEqual(self.repo.amend(out, "new-contract", text).returncode, 0)
        finally:
            (self.repo.log / "go").touch()
            _, stderr = proc.communicate(timeout=30)
        self.assertEqual(proc.returncode, 0, stderr)
        self.assertIn('"tier"', requests(self.repo, "amend_analysis")[0]["instruction"])
        return [r["package"]["tier"] for r in requests(self.repo, "plan")]

    def test_changed_contract_during_first_plan_requires_review(self):
        self.assertEqual(self.amend_at_plan("S", "M", "Collapse repeated separators"), ["S", "M"])
        self.assertEqual(len(requests(self.repo, "plan_review")), 1)
        self.assertFalse(requests(self.repo, "extra_review"))

    def test_payment_amendment_adds_both_reviewers_on_the_same_patch(self):
        self.assertEqual(self.amend_at_plan("M", "L", "Check user permissions before payment"), ["M", "L"])
        for role in ("review", "extra_review"):
            package = requests(self.repo, role)[0]["package"]
            self.assertEqual(package["tier"], "L")
            self.assertEqual(package["patch"], (self.tmp / "out/result.patch").read_text())

    def test_amendment_never_downgrades_risk(self):
        self.assertEqual(self.amend_at_plan("L", "M", "Preserve case"), ["L", "L"])
        self.assertEqual(len(requests(self.repo, "extra_review")), 1)

    def test_approval_with_empty_repair_paths_costs_one_call(self):
        self.scenario["explore"]["tier"] = "L"
        self.scenario.update(extra_review=dict(APPROVE, repair_paths=[]), review=dict(APPROVE, repair_paths=[]))
        calls = self.launch()
        self.assertEqual(calls.count("extra_review"), 1)
        self.assertEqual(calls.count("review"), 1)
        claude = next(c for c in self.repo.calls() if c["request"]["role"] == "extra_review")
        self.assertTrue(claude["repair_schema"])

    def test_extra_review_question_resumes_with_both_verdicts_on_the_same_patch(self):
        self.scenario["explore"]["tier"] = "L"
        self.scenario["extra_review"] = [dict(QUESTION, repair_paths=[]), APPROVE]
        self.launch("first", "--defer-questions", expected=2)
        self.assertEqual(len(requests(self.repo, "extra_review")), 1)
        decision = resume.FlowResumeTest.answer(self, self.tmp / "first", "Нет")
        self.assertEqual(decision["stage"], "extra_review")
        calls = self.launch("last", "--retry-from", self.tmp / "first")
        self.assertCountEqual(calls, ["review", "extra_review"])
        for role in calls:
            package = requests(self.repo, role)[0]["package"]
            self.assertEqual(package["decisions"], [decision])
            self.assertEqual(package["patch"], (self.tmp / "last/result.patch").read_text())

    def test_blocking_verdict_precedes_other_reviewers_question(self):
        self.scenario["explore"]["tier"] = "L"
        self.scenario.update(review=QUESTION, extra_review={"status": "reject", "reason": "unsafe"})
        self.launch("out", "--defer-questions", expected=2)
        self.assertEqual(flow.journal(self.tmp / "out")[-1]["reason_code"], "review_reject")
        self.assertFalse((self.tmp / "out/needs-input.json").exists())

    def test_red_and_review_share_two_waves(self):
        self.scenario.update(code=[code("<<<<<<< A\na\n=======\nb\n>>>>>>> B\n"),
                                   code(flow.CODE_TEXT + "# debug\n"), code(flow.CODE_TEXT)], review=REJECTION)
        self.launch(expected=2)
        self.assertEqual(flow.journal(self.tmp / "out")[-1]["reason_code"], "repair_limit")
        fixes = [r["package"]["repair"] for r in requests(self.repo, "code")[1:]]
        self.assertEqual([r["status"] for r in fixes], ["red", "review_reject"])
        self.assertEqual(len(requests(self.repo, "review")), 2)
        self.assertFalse(requests(self.repo, "red_advisor"))

    def test_correction_explains_required_fields_and_survives_resume(self):
        plan = self.scenario["plan"]
        self.scenario.update(plan=[{"status": "ok", "private_key": "do not echo"}, plan],
                             review=[QUESTION, APPROVE])
        self.launch("first", "--defer-questions", expected=2)
        first, retry = [c for c in self.repo.calls() if c["request"]["role"] == "plan"]
        args = retry["argv"]
        guidance = args[args.index("--append-system-prompt") + 1]
        self.assertEqual(first["request"], retry["request"])
        self.assertIn("status steps interfaces acceptance", guidance)
        self.assertNotIn("private_key", guidance)
        resume.FlowResumeTest.answer(self, self.tmp / "first", "Нет")
        self.assertEqual(self.launch("second", "--retry-from", self.tmp / "first"), ["review"])

    def test_native_reviewer_is_checked_before_planning_only_when_needed(self):
        claude = self.repo.bin / "claude"
        claude.unlink()
        self.assertIn("review", self.launch("normal"))
        self.scenario["explore"]["tier"] = "L"
        for name, reason in (("absent", "claude_process"), ("logged-out", "claude_subscription_required")):
            if name == "logged-out":
                claude.write_text("#!/bin/sh\necho '{\"loggedIn\":false}'\n")
                claude.chmod(0o700)
            self.assertEqual(self.launch(name, expected=2), ["explore"])
            self.assertEqual(flow.journal(self.tmp / name)[-1]["reason_code"], reason)

    def test_l_review_effort_mismatch_is_not_quota(self):
        self.scenario["explore"]["tier"] = "L"
        self.scenario["extra_review"] = dict(APPROVE, _effort="low")
        self.launch(expected=3)
        self.assertEqual(len(requests(self.repo, "extra_review")), 1)
        self.assertIn("claude_event_protocol", [r.get("reason_code") for r in flow.journal(self.tmp / "out")])

    def test_quota_only_switches_affected_routes(self):
        (self.repo.bin / "pi").write_text(routes.FAKE_PI)
        self.scenario["explore"] = [{"_stop_reason": "error", "_error_message": "GoUsageLimitError"},
                                    dict(self.scenario["explore"], tier="L")]
        self.scenario["extra_review"] = [{"_quota": True}, APPROVE]
        self.launch()
        self.assertEqual(routes.role_calls(self.repo, "explore"),
                         [("opencode-go", "deepseek-v4.1-flash", "high"),
                          ("openai-codex", "gpt-6-luna", "high")])
        self.assertEqual(routes.role_calls(self.repo, "extra_review"),
                         [("claude-code", "claude-opus-5-6", "high"),
                          ("openai-codex", "gpt-6.2-astra", "high")])


if __name__ == "__main__":
    unittest.main()

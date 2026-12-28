"""Проверяем, с какого этапа Flow продолжает задачу после ответа в CI"""

import json
import os
import subprocess
import unittest
from pathlib import Path
from unittest.mock import patch

from tests import test_flow_autonomy as flow
from tests import test_flow_start as cli


REVIEWS = ["mini_review", "review"]
QUESTION = {"status": "question", "question": "Объединять повторяющиеся дефисы?",
            "choices": [{"id": "one", "label": "Оставить один"}, {"id": "all", "label": "Оставить все"}]}


@unittest.skipUnless(flow.FLOW, "FLOW_BIN must point at the private Go Flow binary")
class FlowResumeTest(unittest.TestCase):
    start = cli.FlowStartTest.start

    def setUp(self):
        cli.FlowStartTest.setUp(self)
        self.task = self.repo.private("task.txt", flow.TASK)
        profile = flow.base_config(automatic={"roots": ["."]})
        defaults = json.loads((Path(__file__).resolve().parents[1] / "configs" / "defaults.json").read_text())
        profile["roles"]["review"] = defaults["roles"]["review"]
        self.profile = self.repo.config(profile)

    def launch(self, out, *flags, expected=0, task=None, profile=None):
        result = self.start(self.repo.repo, "--committed", "--patch-only", "--task", task or self.task,
                            "--config", profile or self.profile, "--out", out, *flags, stdin="", explicit=True)
        self.assertEqual(result.returncode, expected, result.stderr)
        if expected == 0:
            cli.FlowStartTest.assert_replay(self, out / "result.patch", {"slug.py": flow.SOURCE.encode()})
        else:
            self.assertFalse((out / "result.patch").exists())
        return [call["request"] for call in self.repo.calls()]

    def answer(self, out, text):
        pending = json.loads((out / "needs-input.json").read_text())
        saved = subprocess.run([flow.FLOW, "ci", "answer", "--out", out, "--id", pending["id"]],
                               input=text, text=True, capture_output=True, env=self.env, timeout=10)
        self.assertEqual(saved.returncode, 0, saved.stderr)
        decision = {k: pending[k] for k in ("stage", "id", "revision", "question", "choices")}
        return {**decision, "response": {"text": text}}

    def defer(self, role):
        old = self.tmp / ("old-" + role)
        with patch.dict(self.scenario, {role: QUESTION}):
            self.launch(old, "--defer-questions", expected=2)
        decision = self.answer(old, "Да, объединять в один дефис")
        self.assertEqual(decision["stage"], role)
        return old, decision

    def assert_decisions(self, calls, *expected, restart=False):
        latest = expected[-1]
        if not restart and latest["stage"] not in REVIEWS:
            current, *calls = calls
            self.assertEqual(current["role"], latest["stage"])
            response = {k: latest[k] for k in ("id", "question", "choices", "response")}
            self.assertEqual(current["package"].get("question_response"), response)
            self.assertEqual(current["package"].get("decisions", []), list(expected[:-1]))
        for call in calls:
            self.assertNotIn("question_response", call["package"], call["role"])
            self.assertEqual(call["package"].get("decisions"), list(expected), call["role"])

    def assert_rechecked(self, out):
        finished = [(r["stage"], r["status"]) for r in flow.journal(out)
                    if r["event"] == "finished" and r["stage"] in ("check:1", "replay", *REVIEWS)]
        self.assertEqual(finished, [("check:1", "ok"), ("replay", "ok"),
                                    ("mini_review", "approve"), ("review", "approve")])

    def test_retry_resumes_at_the_question_and_repeats_checks_and_both_reviews(self):
        for role, expected in [
            ("explore", flow.ROLES), ("plan", flow.ROLES[1:]), ("plan_review", flow.ROLES[2:]),
            ("code", ["code", *REVIEWS]), ("tests", ["tests", *REVIEWS]),
            ("mini_review", REVIEWS), ("review", REVIEWS),
        ]:
            with self.subTest(role=role):
                old, decision = self.defer(role)
                new = self.tmp / ("new-" + role)
                calls = self.launch(new, "--retry-from", old)
                self.assertCountEqual([c["role"] for c in calls], expected)
                self.assert_decisions(calls, decision)
                self.assert_rechecked(new)

    def test_retry_after_review_question_keeps_the_fix_requested_by_mini_review(self):
        first = flow.CODE_TEXT.replace("value.strip()", "value.strip().strip()")
        self.scenario["code"] = [{"status": "ok", "files": [{"path": "slug.py", "text": first}]},
                                 self.scenario["code"]]
        reject = {"status": "reject", "reason": "Убери второй вызов strip", "repair_paths": ["slug.py"]}
        self.scenario["mini_review"] = [reject, self.scenario["mini_review"]]
        old, decision = self.defer("review")
        checks = [r["status"] for r in flow.journal(old) if r["stage"] == "check:1" and r["event"] == "finished"]
        self.assertEqual(checks, ["ok", "ok"])
        before = [c["request"] for c in self.repo.calls()[-4:]]
        self.assertEqual([c["role"] for c in before], ["mini_review", "code", *REVIEWS])
        approved = before[-1]["package"]["patch"]
        self.assertNotEqual(before[0]["package"]["patch"], approved)
        self.assertEqual(before[-2]["package"]["patch"], approved)

        new = self.tmp / "new"
        calls = self.launch(new, "--retry-from", old)
        self.assertEqual([c["role"] for c in calls], REVIEWS)
        self.assert_decisions(calls, decision)
        self.assert_rechecked(new)
        self.assertEqual([c["package"]["patch"] for c in calls], [approved, approved])
        self.assertEqual((new / "result.patch").read_bytes(), approved.encode())

    def test_retry_finishes_the_code_repair_interrupted_by_a_question_after_mini_reject(self):
        first = flow.CODE_TEXT.replace("value.strip()", "value.strip().strip()")
        self.scenario["code"] = [{"status": "ok", "files": [{"path": "slug.py", "text": first}]},
                                 QUESTION, self.scenario["code"]]
        reject = {"status": "reject", "reason": "Убери второй вызов strip", "repair_paths": ["slug.py"]}
        self.scenario["mini_review"] = [reject, self.scenario["mini_review"]]
        old, new = self.tmp / "old", self.tmp / "new"
        before = self.launch(old, "--defer-questions", expected=2)
        self.assertEqual([c["role"] for c in before[-2:]], ["mini_review", "code"])
        decision = self.answer(old, "Да, оставлять один дефис")
        self.assertEqual(decision["stage"], "code")

        calls = self.launch(new, "--retry-from", old)
        self.assertEqual([c["role"] for c in calls], ["code", *REVIEWS])
        self.assert_decisions(calls, decision)
        self.assertEqual(calls[0]["package"]["repair"], {**reject, "status": "mini_reject"})
        self.assertEqual(calls[0]["package"]["write_paths"], reject["repair_paths"])
        self.assert_rechecked(new)
        published = (new / "result.patch").read_text()
        self.assertNotEqual(published, before[-2]["package"]["patch"])
        self.assertEqual([c["package"]["patch"] for c in calls[1:]], [published, published])

    def test_both_authors_ask_and_reviewers_get_both_answers(self):
        old, middle, new = self.tmp / "old", self.tmp / "middle", self.tmp / "new"
        self.scenario["code"] = [QUESTION, self.scenario["code"]]
        self.scenario["tests"] = [{"status": "question", "question": "Проверять дефисы по краям?"},
                                  self.scenario["tests"]]
        self.launch(old, "--defer-questions", expected=2)
        first = self.answer(old, "Да, объединять")
        resumed = self.launch(middle, "--retry-from", old, expected=2)
        self.assertEqual([c["role"] for c in resumed], [first["stage"]])
        self.assert_decisions(resumed, first)
        second = self.answer(middle, "Да, с обеих сторон")
        self.assertCountEqual([first["stage"], second["stage"]], ["code", "tests"])
        calls = self.launch(new, "--retry-from", middle)
        self.assertEqual([c["role"] for c in calls], [second["stage"], *REVIEWS])
        self.assert_decisions(calls, first, second)

    def test_restart_repeats_all_roles_with_the_answer(self):
        old, decision = self.defer("tests")
        calls = self.launch(self.tmp / "new", "--retry-from", old, "--restart")
        self.assertCountEqual([c["role"] for c in calls], flow.ROLES)
        self.assert_decisions(calls, decision, restart=True)

    def test_changed_task_profile_or_head_stops_before_creating_out_or_calling_pi(self):
        old, _ = self.defer("plan")
        task = self.repo.private("changed.txt", flow.TASK + "Проверить пустую строку")
        profile = self.repo.config({**json.loads(self.profile.read_text()), "timeout": 31})
        for name, changes in [("task", {"task": task}), ("profile", {"profile": profile}), ("head", {})]:
            if name == "head":
                with patch.dict(os.environ, self.env, clear=True):
                    files = {"slug.py": flow.SOURCE.encode()}
                    flow.import_history(self.repo.repo, [("refs/heads/drift", "drift", files, 1, None)])
                    flow.git(self.repo.repo, "symbolic-ref", "HEAD", "refs/heads/drift")
            for flags in [(), ("--restart",)]:
                with self.subTest(change=name, flags=flags):
                    out = self.tmp / name
                    calls = self.launch(out, "--retry-from", old, *flags, expected=3, **changes)
                    self.assertFalse(out.exists())
                    self.assertEqual(calls, [])

    def test_red_advisor_routes_a_failed_unittest_to_code_after_an_answer(self):
        old, decision = self.defer("plan")
        self.scenario["code"] = [{"status": "ok", "files": [{"path": "slug.py", "text": flow.UNFIXED_TEXT}]},
                                 self.scenario["code"]]
        self.scenario["red_advisor"] = {"author": "code", "repair_paths": ["slug.py"]}
        new = self.tmp / "new"
        calls = self.launch(new, "--retry-from", old)
        checks = [(r["status"], r["exit_code"]) for r in flow.journal(new)
                  if r["event"] == "finished" and r["stage"] == "check:1"]
        self.assertEqual(checks, [("red", 4), ("ok", 0)])
        self.assertEqual([c["role"] for c in calls[-4:]], ["red_advisor", "code", *REVIEWS])
        self.assertEqual(calls[-4]["package"]["check"], {"id": "check:1", "exit_code": 4})
        self.assertIn("AssertionError", calls[-3]["package"]["repair"]["check"]["stderr"])
        self.assert_decisions(calls, decision)

    def test_red_after_an_answer_reports_the_missing_reviewer_without_calling_the_advisor(self):
        self.profile = self.repo.config(flow.base_config(automatic={"roots": ["."]}))
        old, decision = self.defer("plan")
        self.scenario["code"] = {"status": "ok", "files": [{"path": "slug.py", "text": flow.UNFIXED_TEXT}]}
        new = self.tmp / "new"
        result = self.start(self.repo.repo, "--committed", "--patch-only", "--task", self.task, "--config",
                            self.profile, "--out", new, "--retry-from", old, "--plain", stdin="", explicit=True)
        self.assertEqual(result.returncode, 2, result.stderr)
        rows = flow.journal(new)
        checks = [r for r in rows if r["stage"] == "check:1" and r["event"] == "finished"]
        self.assertEqual([(r["status"], r["exit_code"]) for r in checks], [("red", 4)])
        self.assertEqual(rows[-1]["reason_code"], "repair_reviewer_missing")
        calls = [c["request"] for c in self.repo.calls()]
        self.assertNotIn("red_advisor", [c["role"] for c in calls])
        self.assert_decisions(calls, decision)
        self.assertFalse((new / "result.patch").exists())
        self.assertEqual(result.stdout, "")
        self.assertIn("mini_review или review", result.stderr)
        for private in (decision["question"], decision["response"]["text"], "AssertionError"):
            self.assertNotIn(private, result.stderr)

    def test_provider_failure_keeps_the_answer_for_another_retry(self):
        old, decision = self.defer("plan")
        with patch.dict(self.scenario, plan={"_exit": 9}):
            failed = self.launch(self.tmp / "failed", "--retry-from", old, expected=3)
        self.assertEqual([c["role"] for c in failed], ["plan"])
        self.assert_decisions(failed, decision)
        calls = self.launch(self.tmp / "new", "--retry-from", old)
        self.assert_decisions(calls, decision)

"""Проверяем, как Flow обновляет документацию по исходникам и исправляет ссылки"""

import os
import unittest
from unittest.mock import patch

from tests import test_flow_autonomy as flow
from tests import test_flow_resume as resume
from tests import test_flow_start as cli
from tests.test_flow_quality import STRUCTURE


TASK = "По slug.py напиши пример вызова slugify в docs/slug.md и добавь ссылку на него в README.md."
README = "# slugify\n\n[Пример вызова](docs/slug.md)\n"
PAGE = '# Пример вызова\n\n`slugify("  Hello   World  ")` вернет `"hello-world"`.\n'
ROLES = ["explore", "plan", "plan_review", "code", "code", "review"]


def page(path, text):
    return {"status": "ok", "files": [{"path": path, "text": text}]}


@unittest.skipUnless(flow.FLOW, "FLOW_BIN must point at the private Go Flow binary")
class FlowDocsTest(unittest.TestCase):
    start = cli.FlowStartTest.start

    def setUp(self):
        cli.FlowStartTest.setUp(self)
        self.task = self.repo.private("task.txt", TASK)
        self.project = self.tmp / "без Git"
        self.project.mkdir()
        (self.project / "slug.py").write_text(flow.SOURCE)
        (self.project / "README.md").write_text("# slugify\n")
        self.original = cli.files(self.project)
        self.scenario["explore"].update(read=["slug.py"], code=["README.md", "docs/slug.md"], tests=[])
        self.scenario["plan"].update(steps=[TASK], acceptance=["Ссылка из README.md ведет к примеру вызова."])
        self.scenario["code"] = [page("docs/slug.md", PAGE), page("README.md", README)]

    def launch(self, name, *flags, expected=0, ci=False):
        out = self.tmp / name
        project = self.repo.repo if ci else self.project
        result = self.start(project, "--task", self.task, "--out", out, *flags, stdin="")
        self.assertEqual(result.returncode, expected, result.stderr)
        calls = [c["request"] for c in self.repo.calls()]
        if expected:
            self.assertFalse((out / "result.patch").exists())
        else:
            published = (out / "result.patch").read_text()
            self.assertIn(README.splitlines()[-1], published)
            self.assertIn(PAGE.splitlines()[-1], published)
            self.assertEqual(calls[-1]["role"], "review")
            self.assertEqual(calls[-1]["package"]["patch"], published)
        return calls

    def test_plain_folder_applies_only_the_reviewed_pages_based_on_source(self):
        self.scenario["explore"] = [{"status": "read", "paths": ["slug.py"]}, self.scenario["explore"]]
        calls = self.launch("apply", "--docs")
        self.assertEqual([c["role"] for c in calls], ["explore", *ROLES])
        source = {"path": "slug.py", "text": flow.SOURCE}
        self.assertEqual(calls[1]["package"]["history"][-1]["files"], [source])
        plan = calls[3]["package"]["plan"]
        self.assertEqual(plan["waves"], [["docs/slug.md"]])
        self.assertEqual(plan["navigation"], ["README.md"])
        author, index = [c["package"] for c in calls if c["role"] == "code"]
        for package in (author, index):
            self.assertIn(source, package["baseline"]["files"])
        self.assertEqual(author["write_paths"], ["docs/slug.md"])
        self.assertEqual(author["documentation"]["previous"], [])
        self.assertEqual(index["write_paths"], ["README.md"])
        self.assertEqual(index["documentation"]["previous"], [{"path": "docs/slug.md", "text": PAGE}])
        self.assertEqual(cli.files(self.project), {"slug.py": flow.SOURCE.encode(), "README.md": README.encode(),
                                                   "docs/slug.md": PAGE.encode()})

    def test_discovery_requires_a_source_and_only_markdown_targets_for_code(self):
        for name, changes in [
            ("no-source", {"read": []}),
            ("missing-source", {"read": ["missing.py"]}),
            ("go", {"code": ["slug.go"]}),
            ("tests", {"code": ["README.md"], "tests": ["docs/slug.md"]}),
        ]:
            with self.subTest(name=name), patch.dict(self.scenario["explore"], changes):
                calls = self.launch(name, "--docs", expected=2)
                self.assertEqual([c["role"] for c in calls], ["explore"])
                self.assertEqual(flow.journal(self.tmp / name)[-1]["reason_code"], "discovery_scope")
                self.assertEqual(cli.files(self.project), self.original)

    def test_author_cannot_change_the_source_alongside_valid_pages(self):
        self.scenario["code"][0]["files"].append({"path": "slug.py", "text": flow.CODE_TEXT})
        calls = self.launch("outside", "--docs", expected=3)
        self.assertEqual([c["role"] for c in calls], ROLES[:4])
        rows = flow.journal(self.tmp / "outside")
        author, = (r for r in rows if r["stage"] == "code" and r["event"] == "finished")
        self.assertEqual(author["reason_code"], "pi_role_schema")
        self.assertEqual(cli.files(self.project), self.original)

    def test_navigation_author_must_return_all_assigned_indexes(self):
        self.scenario["explore"]["code"].append("docs/index.md")
        calls = self.launch("incomplete", "--docs", expected=2)
        self.assertEqual([c["role"] for c in calls], ROLES[:5])
        self.assertCountEqual(calls[-1]["package"]["write_paths"], ["README.md", "docs/index.md"])
        self.assertEqual(flow.journal(self.tmp / "incomplete")[-1]["reason_code"], "docs_incomplete")
        self.assertEqual(cli.files(self.project), self.original)

    def prepare_readme_repair(self, readme=README.replace("slug.md", "missing.md"), *steps):
        article, fix = self.scenario["code"]
        self.scenario["code"] = [article, page("README.md", readme), *steps, fix]
        return fix

    def assert_readme_repair(self, name, call, *, fixed):
        self.assertEqual(call["role"], "code")
        self.assertEqual(call["package"]["write_paths"], ["README.md"])
        repair = call["package"]["repair"]
        self.assertEqual(repair["status"], "red")
        self.assertEqual(repair["check"]["argv"], ["sdlc", "docs"])
        self.assertEqual(repair["check"]["failed_path"], "README.md")
        self.assertIn("README.md", repair["check"]["stderr"])
        checks = [(r["status"], r["exit_code"]) for r in flow.journal(self.tmp / name)
                  if r["event"] == "finished" and r.get("check_kind") == "docs"]
        self.assertEqual(checks, [("red", 1), ("ok", 0)] if fixed else [("red", 1)])

    def test_patch_only_repairs_a_broken_link_with_the_same_author(self):
        self.prepare_readme_repair()
        calls = self.launch("links", "--docs", "--patch-only")
        self.assertEqual([c["role"] for c in calls], [*ROLES[:5], "code", *ROLES[5:]])
        self.assert_readme_repair("links", calls[5], fixed=True)
        self.assertNotIn("missing.md", calls[-1]["package"]["patch"])
        self.assertEqual(cli.files(self.project), self.original)

    def test_readme_repair_cannot_also_edit_the_linked_page(self):
        fix = self.prepare_readme_repair()
        fix["files"].append({"path": "docs/slug.md", "text": PAGE + "\nЕще один пример.\n"})
        calls = self.launch("extra", "--docs", expected=3)
        self.assertEqual([c["role"] for c in calls], [*ROLES[:5], "code"])
        self.assert_readme_repair("extra", calls[-1], fixed=False)
        rows = flow.journal(self.tmp / "extra")
        failed, = (r for r in rows if r.get("repair") and r["event"] == "finished")
        self.assertEqual(failed["reason_code"], "pi_role_schema")
        self.assertEqual(cli.files(self.project), self.original)

    def test_retry_keeps_repair_scoped_to_the_readme_missing_a_link(self):
        question = {"status": "question", "question": "Как назвать ссылку на пример?"}
        self.prepare_readme_repair("# slugify\n\nКак вызвать функцию\n", question)
        flags = ("--docs", "--committed", "--patch-only")
        first = self.launch("old", *flags, "--defer-questions", ci=True, expected=2)
        self.assertEqual([c["role"] for c in first], [*ROLES[:5], "code"])
        self.assert_readme_repair("old", first[-1], fixed=False)
        self.assertIn("docs/slug.md", first[-1]["package"]["repair"]["check"]["stderr"])
        old = self.tmp / "old"
        decision = resume.FlowResumeTest.answer(self, old, "Пример вызова")
        calls = self.launch("new", *flags, "--retry-from", old, ci=True)
        self.assertEqual([c["role"] for c in calls], ["code", "review"])
        self.assert_readme_repair("new", calls[0], fixed=True)
        resume.FlowResumeTest.assert_decisions(self, calls, decision)

    def test_ci_retry_keeps_docs_mode_and_resumes_at_the_question(self):
        flags = ("--committed", "--patch-only")
        question = {"status": "question", "question": "Показать пример с несколькими пробелами?"}
        with patch.dict(self.scenario, code=question):
            calls = self.launch("old", *flags, "--docs", "--defer-questions", ci=True, expected=2)
        self.assertEqual([c["role"] for c in calls], ROLES[:4])
        old = self.tmp / "old"
        decision = resume.FlowResumeTest.answer(self, old, "Да, покажи пробелы по краям и между словами.")
        retry = (*flags, "--retry-from", old)
        for name, extra in [("retry", ()), ("restart", ("--restart",))]:
            with self.subTest(name=name):
                self.assertEqual(self.launch(name, *retry, *extra, ci=True, expected=3), [])
                self.assertFalse((self.tmp / name).exists())
        calls = self.launch("new", *retry, "--docs", ci=True)
        self.assertEqual([c["role"] for c in calls], ROLES[3:])
        self.assertEqual([c["package"]["write_paths"] for c in calls[:2]], [["docs/slug.md"], ["README.md"]])
        resume.FlowResumeTest.assert_decisions(self, calls, decision)

    def test_run_supports_docs_only_with_auto(self):
        manual = self.repo.config(flow.direct_config(checks=[STRUCTURE]))
        config = self.repo.config(flow.base_config(automatic={"roots": ["."]}, checks=[STRUCTURE]))
        self.repo.scenario(self.scenario)
        with patch.dict(os.environ, self.env, clear=True):
            invalid = self.repo.run("manual", task=self.task, config=manual, extra=["--docs"])
            self.assertEqual(invalid.returncode, 3, invalid.stderr)
            self.assertEqual(self.repo.calls(), [])
            self.assertFalse((self.repo.root / "manual").exists())
            result = self.repo.run("auto", task=self.task, config=config, extra=["--auto", "--docs"])
        self.assertEqual(result.returncode, 0, result.stderr)
        calls = [c["request"] for c in self.repo.calls()]
        self.assertEqual([c["role"] for c in calls], [*ROLES[:-1], "mini_review", "review"])
        checks = calls[-1]["package"]["checks"]
        self.assertIn((["sdlc", "docs"], 0), [(c["argv"], c["exit_code"]) for c in checks])
        self.assertIn(README.splitlines()[-1], (self.repo.root / "auto/result.patch").read_text())


if __name__ == "__main__":
    unittest.main()

"""Проверяем, какие страницы получает каждый автор и как Flow продолжает работу после вопроса"""

import unittest

from tests import test_flow_autonomy as flow
from tests import test_flow_resume as resume
from tests import test_flow_start as cli
from tests.test_flow_docs import page
from tests.test_flow_quality import STRUCTURE


ONE, TWO, NEXT, INDEX = "docs/one.md", "docs/two.md", "docs/next.md", "docs/index.md"
TEXT = {
    ONE: "# Регистр\n\nФункция переводит буквы в нижний регистр. [Пример](next.md)\n",
    TWO: "# Пробелы\n\nФункция соединяет слова дефисом.\n",
    NEXT: '# Пример\n\n`slugify("  Hello   World  ")` вернет `"hello-world"`.\n',
    INDEX: "# slugify\n\n[Регистр](one.md)\n\n[Пробелы](two.md)\n\n[Пример](next.md)\n",
}
TASK = "Опиши, как slugify меняет регистр и пробелы. Вынеси пример на отдельную страницу и собери оглавление."

# У параллельных авторов одна роль. Каждый получает ответ по своему пути без общего счетчика.
DOC_PI = flow.FAKE_PI.replace("if isinstance(answer, list):", """if request["role"] == "code":
    target, = request["package"]["write_paths"]
    answer = answer[target]
elif isinstance(answer, list):""")


@unittest.skipUnless(flow.FLOW, "FLOW_BIN must point at the private Go Flow binary")
class FlowDocWavesTest(unittest.TestCase):
    start = cli.FlowStartTest.start

    def setUp(self):
        cli.FlowStartTest.setUp(self)
        (self.repo.bin / "pi").write_text(DOC_PI)
        self.task = self.repo.private("task.md", TASK)
        self.limits = {"max_waves": 2, "max_parallel_writers": 2}
        self.scenario["explore"].update(read=["slug.py"], code=list(TEXT), tests=[])
        self.scenario["plan"].update(steps=[TASK], acceptance=["Из оглавления открываются все три страницы."],
                                     waves=[[ONE, TWO], [NEXT]])
        self.scenario["code"] = {name: page(name, text) for name, text in TEXT.items()}

    def barrier(self, left, right):
        self.scenario["code"][left].update(_touch="left", _wait_for="right")
        self.scenario["code"][right].update(_touch="right", _wait_for="left")

    def launch(self, name, *flags, expected=0):
        out = self.tmp / name
        profile = flow.base_config(automatic={"roots": ["."]}, checks=[STRUCTURE], documentation=self.limits)
        result = self.start(self.repo.repo, "--docs", "--committed", "--patch-only", "--task", self.task,
                            "--config", self.repo.config(profile), "--out", out, *flags, stdin="")
        self.assertEqual(result.returncode, expected, result.stderr)
        calls = [c["request"] for c in self.repo.calls()]
        if expected:
            self.assertFalse((out / "result.patch").exists())
        else:
            published = (out / "result.patch").read_text()
            for path, text in TEXT.items():
                self.assertIn("+++ tree/" + path, published)
                self.assertIn(text.splitlines()[-1], published)
                self.assertFalse((self.repo.repo / path).exists())
            for review in calls[-2:]:
                self.assertEqual(review["package"]["patch"], published)
            self.assertIn((["sdlc", "docs"], 0),
                          [(c["argv"], c["exit_code"]) for c in calls[-1]["package"]["checks"]])
            resume.FlowResumeTest.assert_rechecked(self, out)
        return calls

    def assert_scope(self, package, **details):
        scope = dict(package["documentation"])
        self.assertCountEqual(scope.pop("pages"), [ONE, TWO, NEXT])
        self.assertEqual(scope, {**self.limits, "navigation": [INDEX], **details})

    def assert_writers(self, name, calls):
        waves = self.scenario["plan"]["waves"]
        groups = [*waves, [INDEX]]
        expected = []
        targets = []
        for call in calls:
            if call["role"] != "code":
                continue
            package = call["package"]
            target, = package["write_paths"]
            targets.append(target)
            i = next(i for i, group in enumerate(groups) if target in group)
            group = groups[i]
            fields = {"phase": "navigation" if target == INDEX else "write",
                      "writer": group.index(target) + 1, "writers": len(group)}
            if target != INDEX:
                fields["wave"] = i + 1
            previous = [{"path": p, "text": TEXT[p]} for wave in waves[:i] for p in wave]
            self.assert_scope(package, previous=previous, **fields)
            expected.append({"docs_" + k: v for k, v in dict(fields, waves=len(waves)).items()})
        events = {"started": {}, "finished": {}}
        for row in flow.journal(self.tmp / name):
            if row["stage"] == "code":
                self.assertNotIn("paths", row)
                fields = {k: v for k, v in row.items() if k.startswith("docs_")}
                events[row["event"]][row["attempt_id"]] = fields
        self.assertEqual(events["started"], events["finished"])
        self.assertCountEqual(events["started"].values(), expected)
        return targets

    def test_two_parallel_pages_then_a_dependent_page_then_navigation(self):
        self.barrier(ONE, TWO)
        calls = self.launch("waves")
        roles = ["explore", "plan", "plan_review"] + ["code"] * 4 + ["mini_review", "review"]
        self.assertEqual([c["role"] for c in calls], roles)
        self.assert_scope(calls[1]["package"])
        plan = calls[2]["package"]["plan"]
        self.assertEqual(plan["waves"], [[ONE, TWO], [NEXT]])
        self.assertEqual(plan["navigation"], [INDEX])
        targets = self.assert_writers("waves", calls)
        self.assertCountEqual(targets[:2], [ONE, TWO])
        self.assertEqual(targets[2:], [NEXT, INDEX])
        events = [r["event"] for r in flow.journal(self.tmp / "waves") if r["stage"] == "code"]
        self.assertEqual(events, ["started"] * 2 + ["finished"] * 2 + ["started", "finished"] * 2)

    def test_serial_batches_keep_the_same_inputs_and_writer_numbers_within_a_wave(self):
        self.limits["max_parallel_writers"] = 1
        calls = self.launch("serial")
        self.assertEqual(self.assert_writers("serial", calls), [ONE, TWO, NEXT, INDEX])
        events = [r["event"] for r in flow.journal(self.tmp / "serial") if r["stage"] == "code"]
        self.assertEqual(events, ["started", "finished"] * 4)

    def test_retry_reuses_finished_wave_and_sibling_and_resumes_only_the_question(self):
        self.scenario["plan"]["waves"] = [[ONE], [TWO, NEXT]]
        authors = self.scenario["code"]
        authors[NEXT] = {"status": "question", "question": "Показать лишние пробелы между словами?"}
        self.barrier(TWO, NEXT)
        first = self.launch("old", "--defer-questions", expected=2)
        targets = self.assert_writers("old", first)
        self.assertEqual(targets[0], ONE)
        self.assertCountEqual(targets[1:], [TWO, NEXT])
        old = self.tmp / "old"
        finished = [r for r in flow.journal(old) if r["stage"] == "code" and r["event"] == "finished"]
        self.assertEqual([r["status"] for r in finished], ["ok", "ok", "question"])
        decision = resume.FlowResumeTest.answer(self, old, "Да, поставь три пробела между словами.")
        authors[NEXT] = page(NEXT, TEXT[NEXT])
        calls = self.launch("new", "--retry-from", old)
        self.assertEqual([c["role"] for c in calls], ["code", "code", "mini_review", "review"])
        self.assertEqual(self.assert_writers("new", first + calls), [*targets, NEXT, INDEX])
        resume.FlowResumeTest.assert_decisions(self, calls, decision)

    def test_invalid_waves_stop_before_authors(self):
        for name, waves in [("missing", [[ONE], [TWO]]), ("duplicate", [[ONE, TWO], [ONE, NEXT]]),
                            ("index", [[ONE, TWO], [NEXT, INDEX]]), ("too-many", [[ONE], [TWO], [NEXT]])]:
            with self.subTest(name=name):
                self.scenario["plan"]["waves"] = waves
                calls = self.launch(name, expected=2)
                self.assertEqual([c["role"] for c in calls], ["explore", "plan"])
                self.assertEqual(flow.journal(self.tmp / name)[-1]["reason_code"], "docs_plan")

    def test_failed_wave_never_reaches_the_next_author(self):
        for name, answer, expected, reason in [
            ("sibling", page(TWO, TEXT[TWO]), 3, "pi_role_schema"),
            ("process", {"_exit": 9}, 3, "pi_process"),
            ("empty", page(ONE, "  "), 2, "docs_draft"),
        ]:
            with self.subTest(name=name):
                self.scenario["code"][ONE] = answer
                calls = self.launch(name, expected=expected)
                self.assertIn(reason, [r.get("reason_code") for r in flow.journal(self.tmp / name)])
                self.assertIn([ONE], [c["package"]["write_paths"] for c in calls if c["role"] == "code"])
                self.assertTrue(all(c["role"] == "code" and c["package"]["write_paths"] in ([ONE], [TWO])
                                    for c in calls[3:]))


if __name__ == "__main__":
    unittest.main()

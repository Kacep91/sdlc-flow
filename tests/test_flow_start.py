"""Проверяем sdlc DIR на сборке из FLOW_BIN с отдельной заглушкой Pi"""

import json
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from tests import test_flow_autonomy as flow


TASK = flow.TASK + "Пример для проверки " + flow.SENTINEL + "\n"
TEST_PATH = "tests/test_slug.py"


def files(root):
    return {str(p.relative_to(root)): p.read_bytes() for p in root.rglob("*") if p.is_file()}


@unittest.skipUnless(flow.FLOW, "FLOW_BIN must point at the private Go Flow binary")
class FlowStartTest(unittest.TestCase):
    def setUp(self):
        flow.FlowAutonomyTest.setUp(self)
        self.cwd = self.tmp / "другая папка"
        self.cwd.mkdir()
        self.state = self.tmp / "state"
        with patch.dict(os.environ, clear=True, HOME=str(self.tmp), PATH="/usr/bin:/bin",
                        XDG_STATE_HOME=str(self.state), XDG_CONFIG_HOME=str(self.tmp / "config"),
                        SDLC_CONFIG="", GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1"):
            self.repo = flow.Repository(self.tmp / "мой проект")
            flow.git(self.repo.repo, "read-tree", "HEAD")
            self.env = self.repo.env()
        (self.repo.bin / "python3").symlink_to(sys.executable)
        self.env["PATH"] = str(self.repo.bin)
        self.scenario = flow.happy_scenario()
        self.scenario["explore"].update(read=["slug.py"], code=["slug.py"], tests=[TEST_PATH])

    def start(self, project, *args, stdin=TASK, explicit=False):
        self.repo.scenario(self.scenario)
        command = ["start"] if explicit else []
        return subprocess.run([Path(flow.FLOW).resolve(), *command, os.path.relpath(project, self.cwd), *args],
                              cwd=self.cwd, env=self.env, input=stdin, text=True, capture_output=True, timeout=60,
                              umask=0o022)

    def assert_patch(self, result, original):
        self.assertEqual(result.returncode, 0, result.stderr)
        path = Path(result.stdout.rstrip("\n"))
        self.assertIn(path, self.state.glob("sdlc/runs/*/out/result.patch"))
        self.assertEqual(result.stdout, f"{path}\n")
        self.assertEqual(self.repo.calls()[0]["request"]["task"], TASK)
        self.assert_replay(path, original)
        return path.parent

    def assert_replay(self, path, original):
        with tempfile.TemporaryDirectory(dir=self.tmp) as folder:
            replay = Path(folder)
            for name, data in original.items():
                (replay / name).parent.mkdir(parents=True, exist_ok=True)
                (replay / name).write_bytes(data)
            subprocess.run([flow.GIT, "apply", "--no-index", "-p1", "-"], cwd=replay, env=self.env,
                           input=path.read_bytes(), check=True, capture_output=True)
            self.assertEqual(files(replay), {"slug.py": flow.CODE_TEXT.encode(), TEST_PATH: flow.TESTS_TEXT.encode()})

    def assert_apply(self, out, status):
        rows = flow.journal(out)
        self.assertIs(rows[0]["apply_changes"], True)
        published, started, applied, final = rows[-4:]
        self.assertEqual([(r["stage"], r["event"]) for r in rows[-4:]],
                         [("publish", "finished"), ("apply", "started"), ("apply", "finished"), ("run", "finished")])
        self.assertEqual(published["status"], "ok")
        for row in (started, applied, final):
            self.assertEqual(row["publish_attempt_id"], published["attempt_id"])
        self.assertEqual(started["attempt_id"], applied["attempt_id"])
        for row in (started, applied):
            self.assertEqual(row["revision"], published["revision"])
            self.assertEqual(row["candidate_attempt"], published["candidate_attempt"])
        self.assertEqual((applied["status"], final["status"]), (status, status))
        return applied, final

    def test_default_applies_in_plain_folder_and_preserves_executable_mode(self):
        project = self.tmp / "без Git"
        project.mkdir()
        source = project / "slug.py"
        source.write_bytes(flow.SOURCE.encode())
        source.chmod(0o750)
        original = files(project)

        result = self.start(project)
        out = self.assert_patch(result, original)
        self.assertIn("Изменения применены", result.stderr)
        self.assertEqual(files(project), {"slug.py": flow.CODE_TEXT.encode(), TEST_PATH: flow.TESTS_TEXT.encode()})
        self.assertEqual(stat.S_IMODE(source.stat().st_mode), 0o750)
        self.assertEqual(stat.S_IMODE((project / "tests").stat().st_mode), 0o755)
        self.assertEqual(stat.S_IMODE((project / TEST_PATH).stat().st_mode), 0o644)
        self.assert_apply(out, "ok")

    def test_stdin_in_plain_folder_without_profile(self):
        project = self.tmp / "папка без репозитория"
        project.mkdir()
        (project / "slug.py").write_bytes(flow.SOURCE.encode())
        original = files(project)

        result = self.start(project, "--patch-only", explicit=True)
        out = self.assert_patch(result, original)
        self.assertEqual(files(project), original)
        rows = flow.journal(out)
        self.assertIs(rows[0]["apply_changes"], False)
        self.assertNotIn("apply", [row["stage"] for row in rows])
        self.assertEqual(rows[-1]["status"], "ok")
        self.assertIn("Проект не изменён", result.stderr)
        self.assertIn("структур", result.stderr)
        self.assertFalse((self.tmp / "config/sdlc/config.json").exists())
        self.assertEqual(stat.S_IMODE(out.parent.stat().st_mode), 0o700)
        for name in ("config.json", "task.txt"):
            self.assertEqual(stat.S_IMODE((out.parent / name).stat().st_mode), 0o600)
        for text in (result.stderr, (out / "journal.jsonl").read_text(), (out / "timing.jsonl").read_text()):
            self.assertNotIn(flow.SENTINEL, text)

    def test_run_auto_accepts_plain_folder_but_explicit_head_and_damaged_git_do_not(self):
        project = self.tmp / "plain"
        project.mkdir()
        (project / "slug.py").write_text(flow.SOURCE)
        config = self.repo.config(flow.base_config(automatic={"roots": ["."]},
                                  checks=[{"argv": ["sdlc", "structure"], "red_exit_codes": [1]}]))
        task = self.repo.private("task.txt", TASK)
        self.repo.scenario(self.scenario)
        out = self.tmp / "auto"
        cmd = [flow.FLOW, "run", "--auto", "--repo", project, "--task", task, "--config", config, "--patch-only"]
        options = dict(cwd=self.cwd, env=self.env, text=True, capture_output=True, timeout=30)
        result = subprocess.run([*cmd, "--out", out], **options)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_replay(out / "result.patch", {"slug.py": flow.SOURCE.encode()})
        self.assertEqual(files(project), {"slug.py": flow.SOURCE.encode()})
        self.assertNotEqual(self.start(project, "--committed").returncode, 0)
        result = subprocess.run([*cmd, "--committed", "--out", self.tmp / "head"], **options)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.repo.calls(), [])
        (project / ".git").write_text("broken")
        self.assertNotEqual(self.start(project).returncode, 0)
        self.assertEqual(self.repo.calls(), [])

    def test_task_file_uses_dirty_and_untracked_files_unless_committed(self):
        project = self.repo.repo
        dirty = {"slug.py": (flow.SOURCE + "# local edit\n").encode(), TEST_PATH: b"# untracked\n"}
        (project / "tests").mkdir()
        for name, data in dirty.items():
            (project / name).write_bytes(data)
        task = self.cwd / "текст задачи.txt"
        task.write_text(TASK, encoding="utf-8")
        index = project / ".git/index"
        before = index.read_bytes(), index.stat().st_mtime_ns
        head = flow.git(project, "rev-parse", "HEAD").stdout

        for flags, original in [((), dirty), (("--committed",), {"slug.py": flow.SOURCE.encode()})]:
            with self.subTest(flags=flags):
                result = self.start(project, "--task", task.name, "--quiet", "--patch-only", *flags, stdin="unused")
                self.assert_patch(result, original)
                self.assertEqual(result.stderr, "")
                for name, data in dirty.items():
                    self.assertEqual((project / name).read_bytes(), data)

        unrelated = project / "other.py"
        unrelated.write_bytes(b"# keep local edits\n")
        result = self.start(project, "--task", task.name, "--quiet", stdin="unused")
        self.assert_patch(result, dirty)
        self.assertEqual(result.stderr, "")
        self.assertEqual((project / "slug.py").read_bytes(), flow.CODE_TEXT.encode())
        self.assertEqual((project / TEST_PATH).read_bytes(), flow.TESTS_TEXT.encode())
        self.assertEqual(unrelated.read_bytes(), b"# keep local edits\n")
        self.assertEqual((index.read_bytes(), index.stat().st_mtime_ns), before)
        self.assertEqual(flow.git(project, "rev-parse", "HEAD").stdout, head)

    def test_retry_passes_the_answer_to_each_role_and_keeps_it_private(self):
        project = self.repo.repo
        old, new = self.tmp / "first", self.tmp / "retry"
        question, answer = "Какие разделители объединять?", "Повторяющиеся дефисы"
        self.scenario["explore"] = [{"status": "question", "question": question}, self.scenario["explore"]]
        flags = "--committed", "--patch-only", "--task", self.repo.private("task.txt", TASK)
        first = self.start(project, *flags, "--out", old, "--defer-questions", stdin="")
        self.assertEqual(first.returncode, 2, first.stderr)
        pending = json.loads((old / "needs-input.json").read_text())
        self.assertEqual(pending["question"], question)
        saved = subprocess.run([flow.FLOW, "ci", "answer", "--out", old, "--id", pending["id"]],
                               input=answer, text=True, capture_output=True, env=self.env, timeout=10)
        self.assertEqual(saved.returncode, 0, saved.stderr)

        retry = self.start(project, *flags, "--out", new, "--retry-from", old, stdin="", explicit=True)
        self.assertEqual(retry.returncode, 0, retry.stderr)
        self.assert_replay(new / "result.patch", {"slug.py": flow.SOURCE.encode()})
        calls = [call["request"] for call in self.repo.calls()]
        self.assertCountEqual([call["role"] for call in calls], [role for role in flow.ROLES if role != "mini_review"])
        self.assertEqual(calls[0]["role"], "explore")
        response = {"id": pending["id"], "question": question, "choices": [], "response": {"text": answer}}
        self.assertEqual(calls[0]["package"].get("question_response"), response)
        self.assertNotIn("decisions", calls[0]["package"])
        decision = {**response, "stage": "explore", "revision": 1}
        for call in calls[1:]:
            self.assertNotIn("question_response", call["package"])
            self.assertEqual(call["package"].get("decisions"), [decision], call["role"])
        for text in (first.stdout + first.stderr, saved.stdout + saved.stderr, retry.stdout + retry.stderr,
                     (old / "journal.jsonl").read_text(), (new / "journal.jsonl").read_text()):
            self.assertNotIn(question, text)
            self.assertNotIn(answer, text)

    def test_committed_conflict_keeps_local_edits_and_published_patch(self):
        project = self.repo.repo
        source = project / "slug.py"
        dirty = (flow.SOURCE + "# local edit\n").encode()
        source.write_bytes(dirty)
        index = (project / ".git/index").read_bytes()

        result = self.start(project, "--committed")
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertEqual(result.stdout, "")
        self.assertIn("Конфликт", result.stderr)
        self.assertEqual(source.read_bytes(), dirty)
        self.assertFalse((project / "tests").exists())
        self.assertEqual((project / ".git/index").read_bytes(), index)
        out, = self.state.glob("sdlc/runs/*/out")
        self.assertIn(str(out / "result.patch"), result.stderr)
        self.assert_replay(out / "result.patch", {"slug.py": flow.SOURCE.encode()})
        for row in self.assert_apply(out, "stopped"):
            self.assertEqual(row["reason_code"], "apply_conflict")

    def test_final_rejection_leaves_working_files_alone(self):
        project = self.repo.repo
        source = project / "slug.py"
        source.write_bytes(flow.SOURCE.encode())
        self.scenario["review"] = {"status": "reject", "reason": "Missing acceptance case"}

        result = self.start(project)
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertEqual(result.stdout, "")
        self.assertIn("ревью отклонило", result.stderr)
        self.assertEqual(source.read_bytes(), flow.SOURCE.encode())
        self.assertFalse((project / "tests").exists())
        out, = self.state.glob("sdlc/runs/*/out")
        rows = flow.journal(out)
        self.assertEqual(rows[-1]["reason_code"], "review_reject")
        self.assertNotIn("apply", [row["stage"] for row in rows])
        self.assertFalse((out / "result.patch").exists())

    def test_nested_folder_drift_during_review_prevents_publication(self):
        project = self.repo.repo / "вложенная папка"
        project.mkdir()
        (self.repo.repo / "outside.py").write_bytes(b"# outside\n")
        source = project / "slug.py"
        source.write_bytes(flow.SOURCE.encode())
        self.scenario["review"]["_touch"] = str(source)

        result = self.start(project)
        self.assertEqual(source.read_bytes(), b"ready", result.stderr)
        self.assertEqual(self.repo.calls()[0]["request"]["package"]["path_hints"], ["slug.py"])
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("изменились", result.stderr)
        self.assertEqual(result.stdout, "")
        out, = self.state.glob("sdlc/runs/*/out")
        final = flow.journal(out)[-1]
        self.assertEqual(final["status"], "stopped")
        self.assertEqual(final["reason_code"], "source_changed")
        self.assertFalse((out / "result.patch").exists())

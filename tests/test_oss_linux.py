"""Linux-проверки start с одной моделью и отказов до вызова Pi."""

import json
import os
import subprocess
import sys
import unittest
from pathlib import Path
from unittest.mock import patch

from tests import test_flow_autonomy as flow
from tests import test_oss_ci as shared


QUESTION = {"status": "question", "question": "Считать 007 и 7 разными артикулами?",
            "choices": [{"id": "different", "label": "Разные"}, {"id": "same", "label": "Один"}]}
APPROVE = {"status": "approve", "reason": "OK"}
ANSWER = "Разные артикулы"


@unittest.skipUnless(flow.FLOW and sys.platform == "linux", "Linux binary and FLOW_BIN are required")
class OssLinuxTest(unittest.TestCase):
    def setUp(self):
        flow.FlowAutonomyTest.setUp(self)
        self.cwd = self.tmp / "cwd"
        self.cwd.mkdir()
        self.state = self.tmp / "state"
        with patch.dict(os.environ, clear=True, HOME=str(self.tmp), PATH="/usr/bin:/bin",
                        XDG_STATE_HOME=str(self.state), XDG_CONFIG_HOME=str(self.tmp / "config"),
                        SDLC_CONFIG="", GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1"):
            self.repo = flow.Repository(self.tmp / "проект", files={"catalog.py": shared.CATALOG_SOURCE.encode()})
            self.env = self.repo.env()
        (self.repo.bin / "python3").symlink_to(sys.executable)
        self.env["PATH"] = str(self.repo.bin)
        self.task = self.repo.private("task.txt", shared.TASK)
        self.config = self.repo.private("profile.json", json.dumps(shared.profile_data()))
        self.scenario = shared.catalog_scenario()

    def start(self, name, *flags, scenario=None, stdin=""):
        if scenario is not None:
            self.repo.scenario(scenario)
        out = self.tmp / name
        result = subprocess.run(
            [Path(flow.FLOW).resolve(), "start", str(self.repo.repo), "--plain",
             "--task", str(self.task), "--config", str(self.config), "--out", str(out), *flags],
            cwd=self.cwd, env=self.env, input=stdin, text=True, capture_output=True, timeout=60,
        )
        return out, result

    def assert_structure_only(self, out):
        rows = flow.journal(out)
        finished = [row for row in rows if row["event"] == "finished"
                    and str(row["stage"]).startswith("check:")]
        self.assertTrue(finished)
        self.assertTrue(all(row.get("check_kind") == "structure" for row in finished))
        self.assertEqual(rows[-1]["status"], "ok")

    def test_start_committed_ignores_dirty_tree_and_uses_structure_only(self):
        source = self.repo.repo / "catalog.py"
        dirty_source = b"# dirty working copy\n" + shared.CATALOG_SOURCE.encode()
        source.write_bytes(dirty_source)
        dirty_test = self.repo.repo / "tests" / "test_catalog.py"
        dirty_test.parent.mkdir()
        dirty_test.write_bytes(b"# dirty untracked test\n")
        head = flow.git(self.repo.repo, "rev-parse", "HEAD").stdout

        out, result = self.start("out", "--committed", "--patch-only", scenario=self.scenario)
        self.assertEqual(result.returncode, 0, result.stderr)
        patch = (out / "result.patch").read_bytes()
        self.assertNotIn(b"# dirty working copy", patch)
        self.assertNotIn(b"# dirty untracked test", patch)
        self.assertEqual(source.read_bytes(), dirty_source)
        self.assertEqual(dirty_test.read_bytes(), b"# dirty untracked test\n")
        self.assertEqual(flow.git(self.repo.repo, "rev-parse", "HEAD").stdout, head)
        calls = self.repo.calls()
        self.assertTrue(calls)
        self.assertEqual({shared.target(call) for call in calls}, {shared.MODEL})
        self.assertCountEqual(
            [call["request"]["role"] for call in calls],
            ["explore", "plan", "plan_review", "code", "tests", "review"],
        )
        self.assert_structure_only(out)
        before_dry_calls = len(self.repo.calls())
        dry, preview = self.start("dry-run", "--committed", "--patch-only", "--dry-run")
        self.assertEqual(preview.returncode, 0, preview.stderr)
        self.assertIn("отдельном задании CI", preview.stderr)
        self.assertNotIn("в checks", preview.stderr)
        self.assertFalse(dry.exists())
        self.assertEqual(len(self.repo.calls()), before_dry_calls)

    def test_deferred_question_answer_and_retry_keep_one_model_and_same_sha(self):
        self.scenario["review"] = [QUESTION, APPROVE]
        head = flow.git(self.repo.repo, "rev-parse", "HEAD").stdout
        old, first = self.start("old", "--committed", "--patch-only", "--defer-questions",
                                scenario=self.scenario)
        self.assertEqual(first.returncode, 2, first.stderr)
        pending = json.loads((old / "needs-input.json").read_text(encoding="utf-8"))
        self.assertEqual(pending["question"], QUESTION["question"])
        self.assertFalse((old / "result.patch").exists())
        self.assertFalse((old / ".ci-notice.json").exists())
        first_calls = self.repo.calls()

        collect_before = subprocess.run(
            [Path(flow.FLOW).resolve(), "ci", "collect", "--out", str(old)],
            cwd=self.cwd, env=self.env, text=True, capture_output=True, timeout=30,
        )
        self.assertEqual(collect_before.returncode, 2, collect_before.stderr)
        self.assertFalse((old / ".ci-notice.json").exists())
        saved = subprocess.run(
            [Path(flow.FLOW).resolve(), "ci", "answer", "--out", str(old), "--id", pending["id"]],
            cwd=self.cwd, env=self.env, input=ANSWER, text=True, capture_output=True, timeout=30,
        )
        self.assertEqual(saved.returncode, 0, saved.stderr)
        collect_after = subprocess.run(
            [Path(flow.FLOW).resolve(), "ci", "collect", "--out", str(old)],
            cwd=self.cwd, env=self.env, text=True, capture_output=True, timeout=30,
        )
        self.assertEqual(collect_after.returncode, 0, collect_after.stderr)
        self.assertFalse((old / ".ci-notice.json").exists())
        new, second = self.start("new", "--committed", "--patch-only", "--retry-from", str(old))
        self.assertEqual(second.returncode, 0, second.stderr)
        self.assertTrue((new / "result.patch").is_file())
        calls = self.repo.calls()
        resumed = calls[len(first_calls):]
        self.assertEqual([call["request"]["role"] for call in resumed], ["review"])
        decisions = resumed[0]["request"]["package"].get("decisions", [])
        self.assertTrue(any(item.get("response", {}).get("text") == ANSWER for item in decisions))
        self.assertEqual({shared.target(call) for call in calls}, {shared.MODEL})
        self.assertEqual(flow.git(self.repo.repo, "rev-parse", "HEAD").stdout, head)
        self.assert_structure_only(new)
        notice = old / ".ci-notice.json"
        notice.write_bytes(b'{"channel":"webhook"}\n')
        notice.chmod(0o600)
        for args in (["ci", "notify", "--out", str(old), "--channel", "webhook"],
                     ["ci", "collect", "--out", str(old)]):
            refused = subprocess.run(
                [Path(flow.FLOW).resolve(), *args],
                cwd=self.cwd, env=self.env, text=True, capture_output=True, timeout=30,
            )
            self.assertEqual(refused.returncode, 3, refused.stderr)
            self.assertEqual(notice.read_bytes(), b'{"channel":"webhook"}\n')

    def test_rejects_symlink_out_and_broken_repository_before_pi(self):
        real = self.tmp / "real-out"
        real.mkdir()
        link = self.tmp / "link-out"
        link.symlink_to(real, target_is_directory=True)
        self.repo.scenario(self.scenario)
        tail = ["--plain", "--task", str(self.task), "--config", str(self.config), "--out"]
        command = [Path(flow.FLOW).resolve(), "start"]
        result = subprocess.run(command + [str(self.repo.repo), *tail, str(link), "--committed", "--patch-only"],
                                cwd=self.cwd, env=self.env, text=True, capture_output=True, timeout=30)
        self.assertEqual(result.returncode, 3, result.stderr)
        self.assertFalse((real / "result.patch").exists())
        broken = self.tmp / "broken-repo"
        broken.mkdir()
        (broken / ".git").write_text("broken", encoding="utf-8")
        broken_out = self.tmp / "broken-out"
        result = subprocess.run(command + [str(broken), *tail, str(broken_out), "--committed", "--patch-only"],
                                cwd=self.cwd, env=self.env, text=True, capture_output=True, timeout=30)
        self.assertEqual(result.returncode, 3, result.stderr)
        self.assertFalse(broken_out.exists())
        plain = self.tmp / "plain-repo"
        plain.mkdir()
        plain_out = self.tmp / "plain-out"
        result = subprocess.run(command + [str(plain), *tail, str(plain_out), "--committed", "--patch-only"],
                                cwd=self.cwd, env=self.env, text=True, capture_output=True, timeout=30)
        self.assertEqual(result.returncode, 3, result.stderr)
        self.assertIn("Git", result.stderr)
        self.assertNotIn("уберите --committed", result.stderr)
        self.assertFalse(plain_out.exists())
        missing_out = self.tmp / "missing-profile-out"
        missing_tail = ["--plain", "--task", str(self.task), "--config", str(self.tmp / "missing-profile.json"),
                        "--out", str(missing_out), "--committed", "--patch-only"]
        result = subprocess.run(command + [str(self.repo.repo), *missing_tail],
                                cwd=self.cwd, env=self.env, text=True, capture_output=True, timeout=30)
        self.assertEqual(result.returncode, 3, result.stderr)
        self.assertIn("sdlc config", result.stderr)
        self.assertNotIn("sdlc init", result.stderr)
        self.assertFalse(missing_out.exists())
        unsafe = self.tmp / "unsafe-state"
        unsafe.mkdir()
        unsafe.chmod(0o775)
        state_out = self.tmp / "state-out"
        env = dict(self.env, XDG_STATE_HOME=str(unsafe))
        result = subprocess.run(command + [str(self.repo.repo), *tail, str(state_out), "--committed", "--patch-only"],
                                cwd=self.cwd, env=env, text=True, capture_output=True, timeout=30)
        self.assertEqual(result.returncode, 3, result.stderr)
        self.assertIn("0700", result.stderr)
        self.assertIn("группы", result.stderr)
        self.assertFalse(state_out.exists())
        self.assertEqual(self.repo.calls(), [])

    def test_external_check_scenario_is_rejected_without_pi_calls(self):
        profile = flow.direct_config()
        profile["scenarios"] = [{
            "id": "node", "script": "test",
            "checks": [{"argv": ["python3", "-I", "-B", "-S", "-c", flow.CHECK_SCRIPT],
                        "red_exit_codes": [4]}],
        }]
        repo = flow.Repository(self.tmp / "сценарий", files={
            "slug.py": flow.SOURCE.encode(),
            "package.json": b'{"private": true, "scripts": {"test": "node --test"}}',
        })
        (repo.bin / "python3").symlink_to(sys.executable)
        config = repo.private("profile.json", json.dumps(profile))
        task = repo.private("task.txt", flow.TASK)
        repo.scenario(self.scenario)
        env = dict(self.env, PATH=str(repo.bin), FAKE_PI_LOG=str(repo.log))
        out = self.tmp / "scenario-out"
        result = subprocess.run(
            [Path(flow.FLOW).resolve(), "start", str(repo.repo), "--plain", "--task", str(task),
             "--config", str(config), "--out", str(out), "--committed", "--patch-only"],
            cwd=self.cwd, env=env, text=True, capture_output=True, timeout=30,
        )
        self.assertEqual(result.returncode, 3, result.stderr)
        self.assertIn("встроенная проверка", result.stderr)
        self.assertEqual(repo.calls(), [])
        self.assertFalse(out.exists())

    def test_run_prepare_and_apply_are_rejected_before_pi(self):
        source = self.repo.repo / "catalog.py"
        dirty_source = b"# dirty working copy\n" + shared.CATALOG_SOURCE.encode()
        source.write_bytes(dirty_source)
        dirty_test = self.repo.repo / "tests" / "test_catalog.py"
        dirty_test.parent.mkdir()
        dirty_test.write_bytes(b"# keep\n")
        before = (source.read_bytes(), dirty_test.read_bytes())
        head = flow.git(self.repo.repo, "rev-parse", "HEAD").stdout
        self.repo.scenario(self.scenario)

        run_out = self.tmp / "run-out"
        run = subprocess.run(
            [Path(flow.FLOW).resolve(), "run", "--auto", "--committed", "--patch-only",
             "--repo", str(self.repo.repo), "--task", str(self.task), "--config", str(self.config),
             "--out", str(run_out)],
            cwd=self.cwd, env=self.env, text=True, capture_output=True, timeout=30,
        )
        self.assertEqual(run.returncode, 3, run.stderr)
        self.assertFalse(run_out.exists())

        prepared = self.tmp / "prepared.json"
        prepare = subprocess.run(
            [Path(flow.FLOW).resolve(), "prepare", "--auto", "--repo", str(self.repo.repo),
             "--task", str(self.task), "--config", str(self.config), "--prepared", str(prepared)],
            cwd=self.cwd, env=self.env, text=True, capture_output=True, timeout=30,
        )
        self.assertEqual(prepare.returncode, 3, prepare.stderr)
        self.assertFalse(prepared.exists())

        apply_out = self.tmp / "apply-out"
        apply = subprocess.run(
            [Path(flow.FLOW).resolve(), "start", str(self.repo.repo), "--plain",
             "--task", str(self.task), "--config", str(self.config), "--out", str(apply_out),
             "--committed"],
            cwd=self.cwd, env=self.env, text=True, capture_output=True, timeout=30,
        )
        self.assertEqual(apply.returncode, 3, apply.stderr)
        self.assertFalse(apply_out.exists())
        self.assertEqual(self.repo.calls(), [])
        self.assertEqual((source.read_bytes(), dirty_test.read_bytes()), before)
        self.assertEqual(flow.git(self.repo.repo, "rev-parse", "HEAD").stdout, head)


if __name__ == "__main__":
    unittest.main()

"""Trusted CI stages for the catalog example; this script never imports the project."""

import argparse
import hashlib
import json
import os
import re
import selectors
import stat
import subprocess as sp
import sys
import tempfile
import time
import uuid
from pathlib import Path

from profile import CODE_PATH, TEST_PATH, profile
from probe import CANDIDATE_TEST_FAILURE, REJECTED, TEST_ID, CandidateRejected


IMAGE = "docker.io/library/python:3.12-bookworm@sha256:1881c05f01b230414fa4b1fc23f0ac4890a34d1ebdfddbf8e06324dc0bf02ff3"
HERE = Path(__file__).resolve().parent
PATHS = {CODE_PATH, TEST_PATH}
LIMIT = 8 << 20
GENERATION_TIMEOUT = 1500
CASES = {"leading-zero": "007", "plain": "7", "extra-zero": "0007", "unknown": "x"}
OLD = dict(zip(CASES, ("Seven", "Seven", "Seven", None)))
NEW = dict(zip(CASES, ("Bond", "Seven", None, None)))
OLD_FAILURE = "AssertionError: 'Seven' != 'Bond'"
HEX = r"[a-f0-9]{64}"
SHA = rf"(?:[a-f0-9]{{40}}|{HEX})"
ID = r"[1-9][0-9]{0,31}"
GENERATION = "FLOW_GENERATION"
VERIFICATION = "FLOW_VERIFICATION"
PI_KEY_ENV = {"openai": "OPENAI_API_KEY", "anthropic": "ANTHROPIC_API_KEY",
              "google": "GEMINI_API_KEY", "openrouter": "OPENROUTER_API_KEY"}
FLOW_STAGES = {"run", "explore", "plan", "plan_review", "code", "tests", "mini_review", "review",
               "extra_review", "check:1", "replay", "publish"}
FLOW_REASONS = {"pi_process", "pi_event_protocol", "pi_assistant_response", "pi_role_schema", "discovery_scope",
                "question_wait_disabled", "question_repeated", "plan_review_reject", "plan_retry_limit", "mini_reject",
                "review_reject", "check_red", "check_exit", "check_failure", "repair_limit", "repair_unresolved",
                "repair_unchanged", "source_changed", "empty_patch"}


class DockerCheckError(ValueError):
    pass


def diagnostic(stage, reason):
    print(f"stage={stage} reason_code={reason}", file=sys.stderr)


def require(condition):
    if not condition:
        raise ValueError("contract mismatch")


def matches(pattern, value):
    return isinstance(value, str) and re.fullmatch(pattern, value) is not None


def read(path, limit=LIMIT):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_size <= limit)
    return path.read_bytes()


def digest(data):
    return hashlib.sha256(data).hexdigest()


def encoded(value):
    return json.dumps(value, separators=(",", ":"), sort_keys=True, allow_nan=False).encode()


def unique_fields(pairs):
    obj = dict(pairs)
    require(len(obj) == len(pairs))
    return obj


def decode(data):
    return json.loads(data, object_pairs_hook=unique_fields)


def context():
    platform = os.environ.get("FLOW_CI_PLATFORM", "local")
    if platform == "github":
        workflow, run, attempt, base = (os.environ[key] for key in (
            "GITHUB_WORKFLOW_REF", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT", "GITHUB_SHA"))
    elif platform == "gitlab":
        workflow = os.environ["CI_PROJECT_PATH"] + "/" + os.environ["CI_CONFIG_PATH"]
        run = attempt = os.environ["CI_PIPELINE_ID"]
        base = os.environ["CI_COMMIT_SHA"]
    else:
        require(platform == "local")
        workflow, run, attempt, base = (os.environ[key] for key in (
            "FLOW_WORKFLOW_ID", "FLOW_RUN_ID", "FLOW_RUN_ATTEMPT", "FLOW_BASE_SHA"))
    require(matches(r"[A-Za-z0-9_.@/-]{1,300}", workflow) and matches(ID, run)
            and matches(ID, attempt) and matches(SHA, base))
    return {"platform": platform, "workflow_id": workflow, "run_id": run,
            "run_attempt": attempt, "base_sha": base}


def receipt(ctx, generation):
    row = decode(generation)
    fields = {"schema_version", "producer_job_id", "task_sha256", "profile_sha256", "binary_sha256",
              "status", "reason_code", "patch_sha256", "verification"}
    require(type(row) is dict and row.keys() == ctx.keys() | fields and type(row["schema_version"]) is int
            and row["schema_version"] == 1 and all(row[key] == value for key, value in ctx.items()))
    producer = row.get("producer_job_id")
    require(matches(ID, producer) if ctx["platform"] == "gitlab" else producer == "generate")
    for key in ("task_sha256", "profile_sha256", "binary_sha256"):
        require(matches(HEX, row.get(key)))
    status = row.get("status")
    if status == "candidate_ready":
        require(row.get("verification") == "structure_only" and matches(HEX, row.get("patch_sha256")))
        require(row.get("reason_code") is None)
    else:
        reasons = {"needs_input": "question_wait_disabled", "stopped": "flow_stopped",
                   "error": "flow_error", "incomplete": "unconfirmed_run"}
        require(status in reasons and row.get("reason_code") == reasons[status])
        require(row.get("verification") is None and row.get("patch_sha256") is None)
    return row


def emit(key, data, env_file):
    text = key + "=" + data.decode("ascii") + "\n"
    if env_file:
        env_file.write_text(text, encoding="ascii")
    elif os.environ.get("GITHUB_OUTPUT"):
        with open(os.environ["GITHUB_OUTPUT"], "a", encoding="ascii") as output:
            output.write(text)


def git(root, *args, data=None, stderr=sp.DEVNULL):
    env = {"PATH": os.defpath, "LC_ALL": "C", "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null",
           "GIT_ATTR_NOSYSTEM": "1", "GIT_NO_REPLACE_OBJECTS": "1", "GIT_NO_LAZY_FETCH": "1",
           "GIT_TERMINAL_PROMPT": "0", "GIT_OPTIONAL_LOCKS": "0", "GIT_CEILING_DIRECTORIES": str(root.parent)}
    return sp.run(["git", "-c", "core.attributesFile=/dev/null", *args], cwd=root, env=env,
                  input=data, stdout=sp.PIPE, stderr=stderr, check=True, timeout=30).stdout


def verify_head(repo, base):
    require(git(repo, "rev-parse", "--show-prefix") == b"\n")
    require(git(repo, "rev-parse", "--verify", "HEAD^{commit}").strip() == base.encode())


def journal(out):
    raw = read(out / "journal.jsonl", 16 << 20)
    require(raw.endswith(b"\n"))
    rows = [decode(line) for line in raw.splitlines()]
    require(all(type(row) is dict for row in rows))
    start, end = [row for row in rows if row.get("stage") == "run"]
    require(start is rows[0] and end is rows[-1] and start.get("event") == "started"
            and end.get("event") == "finished" and start.get("apply_changes") is False
            and all(row.get("attempt_id") == "run" and type(row.get("revision")) is int
                    and row["revision"] == 1 for row in (start, end)))
    return rows, end


def published_patch(out, rows, end):
    opened, publication = [row for row in rows if row.get("stage") == "publish"]
    attempt = publication.get("candidate_attempt")
    require(end.get("status") == publication.get("status") == "ok"
            and all(row.get("path") == "result.patch" and row.get("revision") == 1
                    for row in (opened, publication))
            and opened.get("event") == "started" and publication.get("event") == "finished"
            and matches(r"r1:[1-9][0-9]*", publication.get("attempt_id"))
            and opened.get("attempt_id") == publication["attempt_id"] == end.get("publish_attempt_id")
            and type(attempt) is int and attempt > 0 and opened.get("candidate_attempt") == attempt)
    checked = [row for row in rows[1:rows.index(opened)] if row.get("event") == "finished"
               and row.get("revision") == 1 and row.get("candidate_attempt") == attempt]
    structure, = [row for row in checked if str(row.get("stage")).startswith("check:")]
    require(structure.get("check_kind") == "structure" and structure.get("status") == "ok"
            and type(structure.get("exit_code")) is int and structure["exit_code"] == 0
            and any(row.get("stage") == "replay" and row.get("status") == "ok" for row in checked))
    candidate = out / "revision-1" / f"candidate-{attempt}"
    require(all(stat.S_ISDIR(path.lstat().st_mode) for path in (out, candidate.parent, candidate)))
    patch = read(out / "result.patch")
    require(patch and patch == read(candidate / "candidate.patch"))
    return patch


def classify(out, code, cli, row):
    if code not in (0, 2, 3):
        return "incomplete", "unconfirmed_run", None
    if code == 3 and not (out / "journal.jsonl").exists():
        return "error", "flow_error", None
    try:
        rows, end = journal(out)
        if code == 0:
            return "candidate_ready", None, published_patch(out, rows, end)
        if code == 3 and end.get("status") == "unknown" and end.get("summary") != "interrupted":
            return "error", "flow_error", None
        if code == 2 and end.get("status") == "stopped" and not (out / "result.patch").exists():
            if end.get("reason_code") != "question_wait_disabled" or not end.get("deferred_sha256"):
                return "stopped", "flow_stopped", None
            question = decode(read(out / "needs-input.json", 65536))
            require(question["head"] == row["base_sha"] and question["task_sha256"] == row["task_sha256"]
                    and question["profile_sha256"] == row["profile_sha256"])
            require(not (out / ".ci-notice.json").exists())
            confirmed = sp.run([cli[0], "ci", "collect", "--out", out], **private_process(), timeout=30)
            if confirmed.returncode == 2:
                return "needs_input", "question_wait_disabled", None
    except (OSError, ValueError, KeyError, TypeError, sp.SubprocessError):
        pass
    return "incomplete", "unconfirmed_run", None


def generation_diagnostic(out, code, reason):
    if code is None:
        diagnostic("run", "timeout")
        return
    try:
        rows, _ = journal(out)
        for row in reversed(rows):
            stage, cause = row.get("stage"), row.get("reason_code")
            if (row.get("event") == "finished" and isinstance(stage, str) and stage in FLOW_STAGES
                    and isinstance(cause, str) and cause in FLOW_REASONS):
                diagnostic(stage, cause)
                return
    except (OSError, ValueError, TypeError):
        pass
    diagnostic("run", reason)


def private_process():
    # Pi берёт настройки из профиля раннера, токены CI ему не нужны
    env = {key: os.environ[key] for key in ("HOME", "PATH", "LANG", "LC_ALL", "PI_CODING_AGENT_DIR",
                                           "XDG_CONFIG_HOME", "SSL_CERT_FILE", "SSL_CERT_DIR") if key in os.environ}
    return {"stdin": sp.DEVNULL, "stdout": sp.DEVNULL, "stderr": sp.DEVNULL, "env": env}


def generate(args, ctx):
    verify_head(args.repo, ctx["base_sha"])
    profile_data, task = read(args.profile, 1 << 20), read(args.task)
    supplied = decode(profile_data)
    route = supplied["roles"]["explore"]
    require(encoded(supplied) == encoded(profile(**route)) and task.strip())
    producer = os.environ["CI_JOB_ID"] if ctx["platform"] == "gitlab" else "generate"
    row = dict(ctx, schema_version=1, producer_job_id=producer, task_sha256=digest(task),
               profile_sha256=digest(profile_data), binary_sha256=digest(read(args.binary, 128 << 20)))
    with tempfile.TemporaryDirectory(prefix="flow-generate-") as temp:
        work = Path(temp).resolve()
        require(not work.is_relative_to(args.repo))
        (work / "task.txt").write_bytes(task)
        (work / "profile.json").write_bytes(profile_data)
        out = work / "out"
        cli = [args.binary, "start", args.repo, "--committed", "--patch-only", "--plain", "--defer-questions",
               "--task", work / "task.txt", "--config", work / "profile.json", "--out", out]
        process = private_process()
        process["env"]["XDG_STATE_HOME"] = str(work / "state")
        if ctx["platform"] == "github":
            key = os.environ.get("FLOW_PI_API_KEY", "")
            require(key.strip())
            pi_dir = work / "pi"
            pi_dir.mkdir(mode=0o700)
            process["env"].update(PI_CODING_AGENT_DIR=str(pi_dir))
            process["env"][PI_KEY_ENV[route["provider"]]] = key
        with sp.Popen(cli, **process) as child:
            try:
                code = child.wait(timeout=GENERATION_TIMEOUT)
            except sp.TimeoutExpired:
                # даём Flow остановить Pi, т.к. он запущен в отдельной группе
                child.terminate()
                try:
                    child.wait(timeout=10)
                except sp.TimeoutExpired:
                    child.kill()
                    child.wait()
                code = None
        if code is not None:
            verify_head(args.repo, ctx["base_sha"])
        status, reason, patch = classify(out, code, cli, row)
        if reason is not None:
            generation_diagnostic(out, code, reason)
    row.update(status=status, reason_code=reason, patch_sha256=digest(patch) if patch else None,
               verification="structure_only" if patch else None)
    data = encoded(row)
    receipt(ctx, data)
    args.bundle.mkdir(mode=0o700)
    if patch:
        (args.bundle / "result.patch").write_bytes(patch)
    (args.bundle / "receipt.json").write_bytes(data + b"\n")
    emit(GENERATION, data, args.env_file)


def patch_paths(patch):
    # Ограничиваем diff целиком: индекс не покажет запрещённый путь, если его в том же патче вернули назад
    require(patch.endswith(b"\n"))
    text = patch.decode("utf-8")
    require("\x00" not in text and text.startswith("diff --git "))
    sections = re.split(r"(?m)^diff --git ", text)[1:]
    seen = set()
    for section in sections:
        header, *lines = section[:-1].split("\n")
        before, after = header.split(" ")
        prefixes = ("baseline/", "tree/") if after.startswith("tree/") else ("a/", "b/")
        left, right = prefixes
        name = after.removeprefix(right)
        require(after == right + name and name in PATHS and name not in seen)
        created = lines[0] == "new file mode 100644"
        if created:
            require(name == TEST_PATH and before in {left + name, right + name})
            lines = lines[1:]
        else:
            require(before == left + name)
        suffix = "" if created else " 100644"
        require(matches(rf"index {SHA}\.\.{SHA}{suffix}", lines[0]))
        require(lines[1:3] == ["--- " + ("/dev/null" if created else before), "+++ " + after])
        hunk, *body = lines[3:]
        hunk_header = r"@@ -[0-9]+(?:,[0-9]+)? \+[0-9]+(?:,[0-9]+)? @@(?: .*)?"
        require(matches(hunk_header, hunk) and body and all(
            line.startswith((" ", "+", "-")) or line == r"\ No newline at end of file"
            or matches(hunk_header, line) for line in body))
        seen.add(name)
    require(seen == PATHS)
    return seen


def tree_from_index(index, root, paths):
    root.mkdir(mode=0o755)
    root.chmod(0o755)
    for name in paths:
        entry = git(index, "ls-files", "--stage", "--", name).decode("ascii")
        require(matches(rf"100644 {SHA} 0\t{re.escape(name)}\n", entry))
        require(int(git(index, "cat-file", "-s", f":{name}")) <= LIMIT)
        target = root / name
        if target.parent != root:
            target.parent.mkdir(mode=0o755, exist_ok=True)
            target.parent.chmod(0o755)
        target.write_bytes(git(index, "cat-file", "blob", f":{name}"))
        target.chmod(0o644)


def apply_candidate_patch(index, patch):
    try:
        git(index, "apply", "--cached", "--whitespace=nowarn", "-p1", "-", data=patch, stderr=sp.PIPE)
    except sp.CalledProcessError as error:
        # По коду выхода Git нельзя отличить отказ патча от сбоя индекса
        path = "(?:" + "|".join(re.escape(name) for name in sorted(PATHS)) + ")"
        syntax = (r"(?:corrupt patch|patch with only garbage) at line [0-9]+"
                  r"|patch fragment without header at line [0-9]+: .*"
                  rf"|new file {path} depends on old contents")
        applicability = (rf"patch failed: {path}:[0-9]+"
                         rf"|{path}: (?:patch does not apply|already exists in index|does not exist in index|wrong type)")
        rejection = rf"(?:error|fatal): (?:{syntax}|{applicability})".encode()
        messages = (error.stderr or b"").splitlines()
        if error.returncode in (1, 128) and messages and all(re.fullmatch(rejection, line) for line in messages):
            raise CandidateRejected("candidate patch does not apply") from error
        raise


def materialize(repo, base, patch, work):
    try:
        patch_paths(patch)
    except (ValueError, IndexError) as error:
        raise CandidateRejected("invalid candidate patch") from error
    index = work / "index"
    index.mkdir()
    objects = Path(os.fsdecode(git(repo, "rev-parse", "--path-format=absolute", "--git-path", "objects").rstrip(b"\n")))
    git(index, "init", "--quiet", "--template=", f"--object-format={'sha1' if len(base) == 40 else 'sha256'}")
    (index / ".git/objects/info/alternates").write_bytes(os.fsencode(objects) + b"\n")
    git(index, "read-tree", base)
    baseline, candidate = work / "baseline", work / "candidate"
    tree_from_index(index, baseline, [CODE_PATH])
    apply_candidate_patch(index, patch)
    changed = git(index, "diff", "--cached", "--name-status", "--no-renames", "-z", base).split(b"\0")
    require(changed[-1] == b"" and len(changed) % 2 == 1)
    if len(changed) != 5 or dict(zip(changed[1::2], changed[::2])) not in (
            {CODE_PATH.encode(): b"M", TEST_PATH.encode(): b"A"},
            {CODE_PATH.encode(): b"M", TEST_PATH.encode(): b"M"}):
        raise CandidateRejected("unexpected paths changed by candidate patch")
    tree_from_index(index, candidate, PATHS)
    regression = baseline / "tests"
    regression.mkdir(mode=0o755)
    regression.chmod(0o755)
    (baseline / TEST_PATH).write_bytes((candidate / TEST_PATH).read_bytes())
    (baseline / TEST_PATH).chmod(0o644)
    return baseline, candidate


def container(root, image, mode, requests=b""):
    require(matches(rf"[A-Za-z0-9][A-Za-z0-9._:/-]*@sha256:{HEX}", image))
    require(root.name in {"baseline", "candidate"})
    baseline_catalog = root.parent / "baseline" / CODE_PATH
    name = "flow-verify-" + uuid.uuid4().hex
    endpoint = os.environ.get("DOCKER_HOST", "unix:///var/run/docker.sock")
    require(endpoint.startswith("unix:///") and not any(c.isspace() for c in endpoint))
    config = root.parent / "docker-config"
    config.mkdir(exist_ok=True)
    # Без конфига пользователя Docker не подставит прокси с учётными данными
    docker = ["docker", "--config", config, "--host", endpoint]
    docker_env = {"PATH": os.environ.get("PATH", os.defpath)}
    command = [*docker, "run", "--rm", "-i", "--name", name, "--pull=never", "--platform=linux/amd64",
               "--network=none", "--read-only", "--user=65534:65534", "--cap-drop=ALL",
               "--security-opt=no-new-privileges", "--pids-limit=32", "--memory=128m", "--cpus=1",
               "--ulimit=nofile=64:64", "--log-driver=none", "--workdir=/candidate",
               "--mount", f"type=bind,src={root},dst=/candidate,readonly",
               "--mount", f"type=bind,src={baseline_catalog},dst=/baseline-catalog.py,readonly",
               "--mount", f"type=bind,src={HERE / 'probe.py'},dst=/probe.py,readonly",
               "--entrypoint=/usr/local/bin/python3", image, "-I", "-B", "/probe.py", "/candidate", mode,
               "/baseline-catalog.py", root.name]
    process = sp.Popen(command, stdin=sp.PIPE, stdout=sp.PIPE, stderr=sp.DEVNULL, env=docker_env)
    finished = False
    try:
        deadline = time.monotonic() + 30
        with process.stdin:
            process.stdin.write(requests)
        raw = bytearray()
        with selectors.DefaultSelector() as selector:
            selector.register(process.stdout, selectors.EVENT_READ)
            while selector.select(max(0, deadline - time.monotonic())):
                require(time.monotonic() < deadline)
                chunk = os.read(process.stdout.fileno(), 4096)
                if not chunk:
                    require(process.wait(timeout=max(0, deadline - time.monotonic())) == 0)
                    finished = True
                    return bytes(raw)
                raw.extend(chunk)
                require(len(raw) <= 8192)
        raise ValueError("container output timed out")
    finally:
        if not finished:
            process.kill()
            process.wait()
            sp.run([*docker, "rm", "-f", name], stdout=sp.DEVNULL, stderr=sp.DEVNULL, env=docker_env, timeout=10)
        process.stdout.close()


def responses(data, ids, field):
    require(ids and data.endswith(b"\n") and len(data) <= 8192)
    items = {}
    for line in data.splitlines():
        row = decode(line)
        require(type(row) is dict and set(row) == {"id", field} and isinstance(row["id"], str)
                and row["id"] in ids and row["id"] not in items
                and (row[field] is None or type(row[field]) is str))
        items[row["id"]] = row[field]
    require(items.keys() == set(ids))
    return items


def probe_responses(root, image, mode, ids, field, requests=b""):
    try:
        raw = container(root, image, mode, requests)
    except (OSError, ValueError, sp.SubprocessError) as error:
        raise DockerCheckError("probe did not complete") from error
    require(raw.endswith(b"\n") and len(raw) <= 8192)
    if raw.count(b"\n") == 1 and decode(raw) == REJECTED:
        raise CandidateRejected("probe rejected candidate")
    return responses(raw, ids, field)


def project_checks(baseline, candidate, image):
    require(CASES and CASES.keys() == OLD.keys() == NEW.keys())
    requests = b"".join(encoded({"id": key, "sku": sku}) + b"\n" for key, sku in CASES.items())
    old = probe_responses(baseline, image, "behavior", CASES, "value", requests)
    fixed = probe_responses(candidate, image, "behavior", CASES, "value", requests)
    red = probe_responses(baseline, image, "regression", {TEST_ID}, "failure")[TEST_ID]
    green = probe_responses(candidate, image, "regression", {TEST_ID}, "failure")[TEST_ID]
    require(red is None or red.startswith("AssertionError: "))
    require(green is None or green == CANDIDATE_TEST_FAILURE or green.startswith("AssertionError: "))
    if old != OLD or red != OLD_FAILURE:
        return "ci_failed", "regression_not_reproduced"
    if fixed != NEW or green is not None:
        return "ci_failed", "candidate_check_failed"
    return "passed", None


def verify(args, ctx):
    generation = os.environ[GENERATION]
    row = receipt(ctx, generation)
    status, reason = "skipped", None
    if row["status"] == "candidate_ready":
        stage = "patch"
        try:
            verify_head(args.repo, ctx["base_sha"])
            require(read(args.bundle / "receipt.json", 8192) == encoded(row) + b"\n")
            patch = read(args.bundle / "result.patch")
            require(digest(patch) == row["patch_sha256"])
            with tempfile.TemporaryDirectory(prefix="flow-verify-") as temp:
                baseline, candidate = materialize(args.repo, ctx["base_sha"], patch, Path(temp).resolve())
                stage = "response"
                status, reason = project_checks(baseline, candidate, args.image)
        except CandidateRejected:
            status, reason = "ci_failed", "candidate_rejected"
        except DockerCheckError:
            stage, status, reason = "docker", "ci_error", "verification_incomplete"
        except (OSError, ValueError, KeyError, IndexError, TypeError, sp.SubprocessError):
            status, reason = "ci_error", "verification_incomplete"
        if reason is not None:
            diagnostic(stage, reason)
    data = encoded({"generation_sha256": digest(encoded(row)), "patch_sha256": row["patch_sha256"],
                    "status": status, "reason_code": reason})
    emit(VERIFICATION, data, args.env_file)
    print(data.decode())


def finish(args, ctx):
    result = dict(ctx, schema_version=1, status="incomplete", reason_code="unconfirmed_generation", verification=None)
    try:
        require(args.generation_ok)
        row = receipt(ctx, os.environ[GENERATION])
    except (ValueError, KeyError, TypeError):
        print(encoded(result).decode())
        return 3
    result.update(row)
    if row["status"] == "candidate_ready":
        result.update(status="ci_error", reason_code="verification_incomplete")
        try:
            require(args.verification_ok)
            check = decode(os.environ[VERIFICATION])
            require(check["generation_sha256"] == digest(encoded(row)) and check["patch_sha256"] == row["patch_sha256"])
            observed = check["status"], check["reason_code"]
            if observed == ("passed", None):
                result.update(status="verified", reason_code=None, verification="project_ci")
            elif observed in (("ci_failed", "regression_not_reproduced"), ("ci_failed", "candidate_check_failed"),
                              ("ci_failed", "candidate_rejected")):
                result.update(status=observed[0], reason_code=observed[1])
        except (ValueError, KeyError, TypeError):
            pass
    print(encoded(result).decode())
    return {"verified": 0, "needs_input": 2, "stopped": 2, "ci_failed": 1}.get(result["status"], 3)


def path(name):
    return Path(os.path.abspath(name))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="stage", required=True)
    for stage in ("generate", "verify"):
        command = commands.add_parser(stage)
        command.add_argument("--repo", required=True, type=path)
        command.add_argument("--bundle", required=True, type=path)
        command.add_argument("--env-file", type=path)
        if stage == "generate":
            command.add_argument("--binary", required=True, type=path)
            command.add_argument("--task", required=True, type=path)
            command.add_argument("--profile", required=True, type=path)
        else:
            command.add_argument("--image", default=IMAGE)
    command = commands.add_parser("finish")
    command.add_argument("--generation-ok", action="store_true")
    command.add_argument("--verification-ok", action="store_true")
    args = parser.parse_args()
    os.umask(0o077)
    try:
        if args.stage != "finish":
            args.repo = args.repo.resolve(strict=True)
        return {"generate": generate, "verify": verify, "finish": finish}[args.stage](args, context())
    except (OSError, ValueError, KeyError, TypeError, sp.SubprocessError):
        stage, reason = {"generate": ("run", "flow_error"), "verify": ("patch", "verification_incomplete"),
                         "finish": ("finish", "verification_incomplete")}[args.stage]
        diagnostic(stage, reason)
        return 3


if __name__ == "__main__":
    raise SystemExit(main())

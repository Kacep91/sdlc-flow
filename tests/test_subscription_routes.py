"""Проверяем, когда sdlc может повторить запрос к модели по другой подписке.

Запускаем CLI с заглушками Pi и Claude. Если до начала ответа провайдер
сообщил, что квота исчерпана, CLI повторяет только этот запрос по следующей
подходящей подписке. При обычном HTTP 429 или частичном ответе запуск останавливается.
Также проверяем, когда сбрасывается квота, в каком порядке CLI выбирает
запасные подписки и какие модели могут проверять патч.

В корне репозитория собираем CLI и передаем путь к нему в FLOW_BIN

    go build -o ./sdlc .
    FLOW_BIN="$PWD/sdlc" python3 -B -m unittest -v tests.test_subscription_routes
"""

import json
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

from tests import test_flow_autonomy as flow

FLOW = flow.FLOW
CODE_TEXT = flow.CODE_TEXT
TESTS_TEXT = flow.TESTS_TEXT
TASK = flow.TASK

# Если в `route_policy` выбрана subscription-v1, настройки всех семи ролей должны
# точно совпасть с этим профилем. Затем CLI подставляет для них маршруты по подпискам
ORIGINAL_ROLES = {
    "explore": ("opencode-go", "deepseek-v4.1-flash", "low"),
    "plan": ("openai-codex", "gpt-6.2-sol", "high"),
    "plan_review": ("opencode-go", "glm-5.4", "medium"),
    "code": ("openai-codex", "gpt-6.2-sol", "medium"),
    "tests": ("opencode-go", "glm-5.3-flash", "low"),
    "mini_review": ("openai-codex", "gpt-6.2-astra", "medium"),
    "review": ("opencode-go", "glm-5.4", "high"),
}


# Для subscription-v2 берем настройки, которые выбрал владелец. По всем семи ролям
# должны совпасть провайдер, основная модель и effort. Профиль v1 работает без изменений
V2_ROLES = {
    "explore": ("command-code", "meta/muse-ember-1.1", "low"),
    "plan": ("openai-codex", "gpt-6.3-astra", "medium"),
    "plan_review": ("claude-code", "claude-opus-5-5", "medium"),
    "code": ("command-code", "z-ai/glm-5.3-flash", "low"),
    "tests": ("command-code", "deepseek/deepseek-v4.1-flash", "low"),
    "mini_review": ("opencode-go", "deepseek-v4.1-flash", "high"),
    "review": ("openai-codex", "gpt-6.3-astra", "medium"),
}

WEEKLY = ("You've reached your weekly usage limit for your plan. "
          "Your limit resets at {reset}. Please wait for the window to reset or "
          "upgrade your plan to continue.")

FAILED_GO = "429: " + json.dumps({"error": {"type": "GoUsageLimitError"}})
ORDINARY = "429: " + json.dumps({"message": "Too many requests", "type": "rate_limit_error",
                                 "code": "RATE_LIMITED"})
AUTH = '401: {"error": {"code": "insufficient_quota"}}'


def weekly(reset):
    return "429: " + json.dumps({"message": WEEKLY.format(reset=reset), "type": "rate_limit_error",
                                 "code": "RATE_LIMITED"})


# Заглушка Pi записывает провайдера, модель и effort из аргументов запуска.
# Ответ для роли берет из scenario.json и отдает потоком в режиме `--mode json`.
# Ключи с префиксом "_" управляют заглушкой
FAKE_PI = r'''#!/usr/bin/env python3
import json, os, sys

log = os.environ["FAKE_PI_LOG"]
argv = sys.argv[1:]
if "--list-models" in argv:
    print("provider model context max-out thinking images")
    print("opencode-go deepseek-v4.1-flash 100000 10000 yes yes")
    print("command-code deepseek/deepseek-v4.1-flash 100000 10000 yes yes")
    print("openai-codex gpt-6.1-terra 100000 10000 yes yes")
    sys.exit(0)
request = json.loads(sys.stdin.read())
provider = argv[argv.index("--provider") + 1]
model = argv[argv.index("--model") + 1]
thinking = argv[argv.index("--thinking") + 1]
with open(os.path.join(log, "calls.jsonl"), "a", encoding="utf-8") as calls:
    calls.write(json.dumps({"role": request.get("role"), "provider": provider, "model": model,
                            "thinking": thinking, "request": request}) + "\n")
scenario = json.loads(open(os.path.join(log, "scenario.json"), encoding="utf-8").read())
answer = scenario.get(request.get("role"), {"status": "stop"})
if isinstance(answer, list):
    counter = os.path.join(log, "count-" + request["role"])
    used = int(open(counter).read()) if os.path.exists(counter) else 0
    open(counter, "w").write(str(used + 1))
    answer = answer[min(used, len(answer) - 1)]
if answer.get("_exit") is not None:
    sys.exit(answer["_exit"])

body = {key: value for key, value in answer.items() if not key.startswith("_")}
raw = answer.get("_assistant_text")
if raw is None and answer.get("_stop_reason", "stop") == "stop":
    raw = json.dumps(body)
# An error answer carries no material unless the scenario explicitly adds it.
content = [{"type": "text", "text": raw}] if raw else []
message = {
    "role": "assistant", "provider": provider, "model": model, "thinkingLevel": thinking,
    "content": content, "stopReason": answer.get("_stop_reason", "stop"), "timestamp": 0,
}
if "_wrong_model" in answer:
    message["model"] = answer["_wrong_model"]
if "_error_message" in answer:
    message["errorMessage"] = answer["_error_message"]
events = [
    {"type": "session", "version": 3, "id": "fixture-session", "cwd": os.getcwd()},
    {"type": "agent_start"},
]
if content or answer.get("_activity"):
    events += [
        {"type": "message_start", "message": {"role": "assistant", "provider": provider,
                                              "model": model, "stopReason": "pending", "timestamp": 0}},
        {"type": "message_update", "assistantEvent": {"type": "text_delta", "contentIndex": 0, "delta": raw}},
    ]
events += [
    {"type": "message_end", "message": message},
    {"type": "turn_end", "message": message, "toolResults": []},
    {"type": "agent_end", "messages": [message], "willRetry": False},
    {"type": "agent_settled", "aborted": False},
]
if "_raw" in answer:
    sys.stdout.write(answer["_raw"])
    sys.exit(0)
sys.stdout.write("".join(json.dumps(event) + "\n" for event in events))
'''

# Заглушка `claude` подтверждает вход по подписке и отдает одно ревью в stream-json
FAKE_CLAUDE = r'''#!/usr/bin/env python3
import json, os, sys

RESET_AT = 1900000000  # a window reset after every fixture clock

# The Claude transport inherits only PATH, HOME and TMPDIR, so the fixture finds
# its scenario next to its own executable instead of through the environment.
log = os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(sys.argv[0]))), "log")
argv = sys.argv[1:]
if "auth" in argv and "status" in argv:
    print(json.dumps({"loggedIn": True, "authMethod": "claude.ai", "apiProvider": "firstParty",
                      "subscriptionType": "max"}))
    sys.exit(0)
model = argv[argv.index("--model") + 1]
payload = json.loads(sys.stdin.read())
role = payload.get("role")
with open(os.path.join(log, "calls.jsonl"), "a", encoding="utf-8") as calls:
    schema = json.loads(argv[argv.index("--json-schema") + 1])
    calls.write(json.dumps({"role": role, "provider": "claude-code", "model": model,
                            "repair_schema": "repair_paths" in schema["properties"],
                            "thinking": argv[argv.index("--effort") + 1], "request": payload}) + "\n")
scenario = json.loads(open(os.path.join(log, "scenario.json"), encoding="utf-8").read())
answer = scenario.get(role, {"status": "approve", "reason": "fixture approval"})
if isinstance(answer, list):
    counter = os.path.join(log, "count-" + role)
    used = int(open(counter).read()) if os.path.exists(counter) else 0
    open(counter, "w").write(str(used + 1))
    answer = answer[min(used, len(answer) - 1)]
if answer.get("_touch"):
    open(os.path.join(log, answer["_touch"]), "w").write("ready")
session = "fixture-claude-session"
init = {"type": "system", "subtype": "init", "session_id": session, "model": model,
        "effort": answer.get("_effort", argv[argv.index("--effort") + 1]),
        "apiKeySource": "none", "tools": [], "mcp_servers": []}
def rate(status, overage, using_overage=None):
    """The installed CLI's rate_limit_info fields, as the trusted runner reads them."""
    info = {"status": status, "rateLimitType": "seven_day_opus", "resetsAt": RESET_AT,
            "overageStatus": overage}
    if using_overage is not None:
        info["isUsingOverage"] = using_overage
    return {"type": "rate_limit_event", "session_id": session, "parent_tool_use_id": None,
            "rate_limit_info": info}


def failed(api_status=None):
    event = {"type": "result", "session_id": session, "parent_tool_use_id": None,
             "subtype": "error_during_execution", "is_error": True, "uuid": "fixture-result",
             "permission_denials": [], "terminal_reason": "api_error"}
    if api_status is not None:
        event["api_error_status"] = api_status
    return event


events = [init]
if answer.get("_quota"):
    events += [rate("rejected", "rejected"), failed(429)]
elif answer.get("_quota_then_allowed"):
    # A later allowed window supersedes the earlier rejection.
    events += [rate("rejected", "rejected"), rate("allowed", "allowed"), failed(429)]
elif answer.get("_overage"):
    events += [rate("allowed", "allowed", using_overage=True),
               {"type": "stream_event", "session_id": session, "parent_tool_use_id": None,
                "event": {"type": "message_start", "message": {"model": model}}},
               {"type": "assistant", "session_id": session, "parent_tool_use_id": None,
                "message": {"model": model, "content": [{"type": "text", "text": "reviewed"}]}},
               {"type": "result", "session_id": session, "parent_tool_use_id": None,
                "subtype": "success", "is_error": False, "uuid": "fixture-result",
                "permission_denials": [], "terminal_reason": "completed", "stop_reason": "end_turn",
                "structured_output": {"status": "approve", "reason": "served on paid overage"}}]
elif answer.get("_error"):
    events.append(failed())
else:
    events.append({"type": "stream_event", "session_id": session, "parent_tool_use_id": None,
                   "event": {"type": "message_start", "message": {"model": model}}})
    events.append({"type": "assistant", "session_id": session, "parent_tool_use_id": None,
                   "message": {"model": model, "content": [{"type": "text", "text": "reviewed"}]}})
    events.append({"type": "result", "session_id": session, "parent_tool_use_id": None,
                   "subtype": "success", "is_error": False, "uuid": "fixture-result",
                   "permission_denials": [], "terminal_reason": "completed",
                   "stop_reason": "end_turn",
                   "structured_output": {key: value for key, value in answer.items()
                                         if not key.startswith("_")}})
sys.stdout.write("".join(json.dumps(event) + "\n" for event in events))
'''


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



def roles_block(mapping):
    return {role: {"provider": provider, "model": model, "thinking": thinking}
            for role, (provider, model, thinking) in mapping.items()}


def v2_config(**overrides):
    """The v2 profile: seven exact assignments plus the strict v2 policy."""
    config = route_config()
    config["roles"] = roles_block(V2_ROLES)
    config["route_policy"] = {"matrix": "subscription-v2", "usage_credits_disabled": True}
    config.update(overrides)
    return config


def role_calls(repo, role):
    return [(call["provider"], call["model"], call["thinking"]) for call in repo.calls()
            if call["role"] == role]


def terminal(out):
    return journal(out)[-1]


def route_config(**overrides):
    config = {
        "roles": {role: {"provider": provider, "model": model, "thinking": thinking}
                  for role, (provider, model, thinking) in ORIGINAL_ROLES.items()},
        "route_policy": {"matrix": "subscription-v1", "usage_credits_disabled": True},
        "input_paths": ["slug.py"],
        "write_paths": {"code": ["slug.py"], "tests": ["tests/test_slug.py"]},
        "checks": [{"argv": ["python", "-I", "-B", "-S", "-c", flow.CHECK_SCRIPT], "red_exit_codes": [4]}],
        "timeout": 30,
        "limits": {"files": 8, "input_bytes": 262144, "output_bytes": 2097152,
                   "plan_retries": 1, "repair_retries": 1},
    }
    config.update(overrides)
    return config


class Fixture(flow.Repository):
    """The shared throwaway repository with a quota-capable fake Pi and Claude."""

    def __init__(self, root, **kwargs):
        super().__init__(root, **kwargs)
        fake = self.bin / "pi"
        fake.write_text(FAKE_PI, encoding="utf-8")
        fake.chmod(0o755)
        claude = self.bin / "claude"
        claude.write_text(FAKE_CLAUDE, encoding="utf-8")
        claude.chmod(0o755)

    def calls(self):
        return super().calls()

    def routes(self):
        return [(call["role"], call["provider"], call["model"], call["thinking"]) for call in self.calls()]


def journal(out):
    return [json.loads(line) for line in (out / "journal.jsonl").read_text(encoding="utf-8").splitlines()]


def stage(out, name):
    rows = [row for row in journal(out) if row["stage"] == name and row["event"] == "finished"]
    assert len(rows) == 1, (name, rows)
    return rows[0]


def routing(out, name):
    return stage(out, name)["routing"]


def outcomes(out, name):
    return [(row["provider"], row["model"], row["outcome"]) for row in routing(out, name)]


@unittest.skipUnless(FLOW, "FLOW_BIN must point at the private Go Flow binary")
class SubscriptionRoutesTest(unittest.TestCase):
    def setUp(self):
        base = os.environ.get("FLOW_TEST_TMP")
        self.tmp = Path(os.path.realpath(tempfile.mkdtemp(prefix="flow-routes-", dir=base and str(Path(base).resolve()))))
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)

    def fixture(self, name="case", **scenario):
        repo = Fixture(self.tmp / name)
        repo.scenario(happy_scenario(**scenario))
        return repo

    def run_flow(self, repo, out="out", config=None):
        return repo.run(out, task=repo.private("task.txt", TASK), config=repo.config(config or route_config()))

    def test_confirmed_quota_moves_only_the_model_request(self):
        repo = self.fixture(explore=[{"_stop_reason": "error", "_error_message": FAILED_GO},
                                     {"status": "ok", "findings": ["located the module"]}])
        result = self.run_flow(repo)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([(role, provider) for role, provider, _, _ in repo.routes() if role == "explore"],
                         [("explore", "opencode-go"), ("explore", "command-code")],
                         "the exhausted subscription is left for the configured reserve")
        self.assertEqual(outcomes(repo.root / "out", "explore"),
                         [("opencode-go", "deepseek-v4.1-flash", "subscription_quota"),
                          ("command-code", "deepseek/deepseek-v4.1-flash", "response")])
        self.assertFalse((repo.repo / "slug.py").exists(), "--patch-only leaves the checkout empty")
        patch = (repo.root / "out/result.patch").read_text()
        self.assertIn("+" + CODE_TEXT.splitlines()[1], patch, "the reviewed implementation is published once")
        self.assertIn("tests/test_slug.py", patch)
        self.assertEqual(sum(1 for role, _, _, _ in repo.routes() if role == "code"), 1,
                         "the patched role is not repeated after the switch")

    def test_unconfirmed_failures_do_not_switch(self):
        cases = {
            "ordinary": {"_stop_reason": "error", "_error_message": ORDINARY},
            "auth": {"_stop_reason": "error", "_error_message": AUTH},
            "format": {"_raw": "not json\n"},
            "identity": {"status": "ok", "findings": ["wrong model served the request"],
                         "_wrong_model": "another-model"},
            "partial": {"_stop_reason": "error", "_error_message": weekly("2026-01-05T09:01:00Z"),
                        "_assistant_text": "a partial answer arrived first"},
        }
        for name, answer in cases.items():
            with self.subTest(case=name):
                repo = self.fixture(name=name, explore=answer)
                result = self.run_flow(repo)
                self.assertNotEqual(result.returncode, 0, f"{name}: the run must not continue")
                self.assertEqual([(provider, role) for role, provider, _, _ in repo.routes() if role == "explore"],
                                 [("opencode-go", "explore")],
                                 f"{name}: only the primary line may serve")
                self.assertEqual(stage(repo.root / "out", "explore")["status"], "unknown")
                self.assertFalse((repo.root / "out/result.patch").exists(),
                                 f"{name}: a failed run publishes no patch")

    def test_exhausted_chain_stops_after_one_attempt_per_line(self):
        repo = self.fixture(explore=[
            {"_stop_reason": "error", "_error_message": FAILED_GO},
            {"_stop_reason": "error", "_error_message": weekly("2030-01-01T00:00:00Z")},
            {"_stop_reason": "error", "_error_message": "429: " + json.dumps({"error": {"type": "usage_limit_reached"}})},
            {"status": "ok", "findings": ["must not be reached"]},
        ])
        result = self.run_flow(repo)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual([provider for role, provider, _, _ in repo.routes() if role == "explore"],
                         ["opencode-go", "command-code", "openai-codex"],
                         "each configured line is tried at most once")
        self.assertEqual([outcome for _, _, outcome in outcomes(repo.root / "out", "explore")],
                         ["subscription_quota", "subscription_quota", "subscription_quota"])
        failed = stage(repo.root / "out", "explore")
        self.assertEqual(failed["reason_code"], "subscription_routes_unavailable")
        self.assertFalse((repo.root / "out/result.patch").exists())

    def test_a_reviewer_is_not_served_by_the_authors_model(self):
        repo = self.fixture(code=[
            {"_stop_reason": "error", "_error_message": "429: " + json.dumps({
                "message": "You have hit your ChatGPT usage limit (plus plan). Try again in ~40 min.",
                "type": "usage_limit_reached"})},
            {"status": "ok", "files": [{"path": "slug.py", "text": CODE_TEXT}]},
        ], mini_review=[{"status": "approve", "reason": "served by an independent model"}])
        result = self.run_flow(repo)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([provider for role, provider, _, _ in repo.routes() if role == "code"],
                         ["openai-codex", "opencode-go"],
                         "code is authored by the OpenCode DeepSeek line")
        self.assertEqual([model for role, _, model, _ in repo.routes() if role == "mini_review"],
                         ["minimax-m3.1-flash"],
                         "the mini-review never runs on the model that wrote the patch")
        self.assertEqual(outcomes(repo.root / "out", "mini_review"),
                         [("openai-codex", "gpt-6.2-astra", "skipped_subscription_quota"),
                          ("opencode-go", "deepseek-v4.1-flash", "skipped_model_conflict"),
                          ("command-code", "deepseek/deepseek-v4.1-flash", "skipped_model_conflict"),
                          ("opencode-go", "minimax-m3.1-flash", "response")])

    def test_a_past_reset_reopens_the_line_and_a_future_reset_keeps_it_closed(self):
        cases = {
            "past": ("2020-01-01T00:00:00Z", "command-code"),
            "future": ("2030-01-01T00:00:00Z", None),
        }
        for name, (reset, served_by) in cases.items():
            with self.subTest(reset=reset):
                repo = self.fixture(name=name,
                    explore=[{"_stop_reason": "error", "_error_message": FAILED_GO},
                             {"_stop_reason": "error", "_error_message": weekly(reset)},
                             {"status": "ok", "findings": ["served by the reserve"]}],
                    tests=[{"status": "ok", "files": [{"path": "tests/test_slug.py", "text": TESTS_TEXT}]}])
                result = self.run_flow(repo)
                self.assertEqual(result.returncode, 0, result.stderr)
                served = [(provider, model) for role, provider, model, _ in repo.routes() if role == "tests"]
                expected = ([("command-code", "z-ai/glm-5.3-flash")] if served_by
                            else [("openai-codex", "gpt-6.1-terra")])
                self.assertEqual(served, expected,
                                 "a recorded reset decides whether the line may serve again")
                self.assertEqual([outcome for _, _, outcome in outcomes(repo.root / "out", "tests")],
                                 ["skipped_subscription_quota", "response"]
                                 if served_by else
                                 ["skipped_subscription_quota", "skipped_subscription_quota", "response"])

    def test_claude_quota_moves_the_review(self):
        repo = self.fixture(review=[{"_quota": True}, {"status": "approve", "reason": "served by the reserve"}])
        result = self.run_flow(repo)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([(role, provider, model) for role, provider, model, _ in repo.routes() if role == "review"],
                         [("review", "claude-code", "claude-opus-5-5"),
                          ("review", "openai-codex", "gpt-6.3-astra")],
                         "the confirmed Claude quota moves the same review to the next candidate")
        self.assertEqual(outcomes(repo.root / "out", "review"),
                         [("claude-code", "claude-opus-5-5", "subscription_quota"),
                          ("openai-codex", "gpt-6.3-astra", "response")])

    def test_a_superseded_claude_rejection_does_not_move_the_review(self):
        repo = self.fixture(review=[{"_quota_then_allowed": True}, {"status": "approve", "reason": "unused"}])
        result = self.run_flow(repo)
        self.assertNotEqual(result.returncode, 0,
                            "an allowed window supersedes the earlier rejection, so the run stops")
        self.assertEqual([(role, provider) for role, provider, _, _ in repo.routes() if role == "review"],
                         [("review", "claude-code")],
                         "a superseded rejection does not move the review to another subscription")

    def test_a_claude_answer_on_paid_overage_is_refused(self):
        repo = self.fixture(review=[{"_overage": True}])
        result = self.run_flow(repo)
        self.assertNotEqual(result.returncode, 0, "an answer served on paid overage is refused")
        self.assertEqual([(role, provider) for role, provider, _, _ in repo.routes() if role == "review"],
                         [("review", "claude-code")],
                         "using paid credits is a failure, never a reason to switch subscription")

    def test_an_ordinary_claude_failure_does_not_move_the_review(self):
        repo = self.fixture(review=[{"_error": True}, {"status": "approve", "reason": "unused"}])
        result = self.run_flow(repo)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual([(role, provider) for role, provider, _, _ in repo.routes() if role == "review"],
                         [("review", "claude-code")],
                         "an ordinary Claude failure is not a subscription quota")
    # subscription-v2

    def test_v2_serves_every_role_on_its_documented_primary(self):
        repo = self.fixture()
        result = self.run_flow(repo, config=v2_config())
        self.assertEqual(result.returncode, 0, result.stderr)
        for call in repo.calls():
            if call["provider"] == "claude-code":
                self.assertFalse(call["repair_schema"], call["role"])
        # code и tests идут параллельно. У каждой роли должен быть один вызов, порядок не важен
        self.assertEqual({role: (provider, model, thinking) for role, provider, model, thinking in repo.routes()}, {
            "explore": ("command-code", "meta/muse-ember-1.1", "low"),
            "plan": ("openai-codex", "gpt-6.3-astra", "medium"),
            "plan_review": ("claude-code", "claude-opus-5-5", "medium"),
            "code": ("command-code", "z-ai/glm-5.3-flash", "low"),
            "tests": ("command-code", "deepseek/deepseek-v4.1-flash", "low"),
            "mini_review": ("opencode-go", "deepseek-v4.1-flash", "high"),
            "review": ("openai-codex", "gpt-6.3-astra", "medium"),
        }, "v2 runs each role on its own primary line")
        self.assertEqual(len(repo.routes()), 7, "every role ran exactly once")
        patch = (repo.root / "out/result.patch").read_text()
        self.assertIn("+" + CODE_TEXT.splitlines()[1], patch)
        self.assertEqual(sum(1 for role, _, _, _ in repo.routes() if role == "code"), 1)

    def test_v2_rejects_a_changed_matrix_before_any_model_call(self):
        changed_effort = dict(V2_ROLES, mini_review=("opencode-go", "deepseek-v4.1-flash", "medium"))
        changed_primary = dict(V2_ROLES, code=("command-code", "deepseek/deepseek-v4.1-flash", "low"))
        missing = {role: value for role, value in V2_ROLES.items() if role != "review"}
        extra = dict(V2_ROLES, author=("command-code", "meta/muse-ember-1.1", "low"))
        cases = {
            "changed effort": v2_config(roles=roles_block(changed_effort)),
            "changed primary": v2_config(roles=roles_block(changed_primary)),
            "missing role": v2_config(roles=roles_block(missing)),
            "extra role": v2_config(roles=roles_block(extra)),
            "credits not confirmed": v2_config(route_policy={"matrix": "subscription-v2"}),
            "credits allowed": v2_config(route_policy={"matrix": "subscription-v2",
                                                      "usage_credits_disabled": False}),
            "v1 profile under v2": v2_config(roles=roles_block(ORIGINAL_ROLES)),
            "v2 profile under v1": v2_config(route_policy={"matrix": "subscription-v1",
                                                          "usage_credits_disabled": True}),
            "unknown matrix": v2_config(route_policy={"matrix": "subscription-v3",
                                                     "usage_credits_disabled": True}),
        }
        for name, config in cases.items():
            with self.subTest(case=name):
                repo = self.fixture(name=name.replace(" ", "-"))
                result = self.run_flow(repo, config=config)
                self.assertNotEqual(result.returncode, 0, f"{name}: the profile must be refused")
                self.assertEqual(repo.calls(), [], f"{name}: no role may run")
                self.assertFalse((repo.root / "out/result.patch").exists())

    def test_v2_explore_and_code_reserves_follow_the_documented_order(self):
        explore = self.fixture(explore=[
            {"_stop_reason": "error", "_error_message": weekly("2030-01-01T00:00:00Z")},
            {"_stop_reason": "error", "_error_message": FAILED_GO},
            {"status": "ok", "findings": ["served by Terra"]}])
        result = self.run_flow(explore, config=v2_config())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(role_calls(explore, "explore"), [
            ("command-code", "meta/muse-ember-1.1", "low"),
            ("opencode-go", "deepseek-v4.1-flash", "low"),
            ("openai-codex", "gpt-6.1-terra", "low"),
        ], "explore falls back Command Code Ember -> OpenCode Go DeepSeek -> Terra at the same effort")

        code = self.fixture(name="code", code=[
            {"_stop_reason": "error", "_error_message": weekly("2030-01-01T00:00:00Z")},
            {"_stop_reason": "error", "_error_message": FAILED_GO},
            {"status": "ok", "files": [{"path": "slug.py", "text": CODE_TEXT}]}])
        result = self.run_flow(code, config=v2_config())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(role_calls(code, "code"), [
            ("command-code", "z-ai/glm-5.3-flash", "low"),
            ("opencode-go", "glm-5.3-flash", "low"),
            ("openai-codex", "gpt-6.1-terra", "low"),
        ], "code falls back Command Code GLM -> OpenCode Go GLM -> Terra")

    def test_v2_tests_chain_reaches_luna_at_xhigh(self):
        repo = self.fixture(tests=[
            {"_stop_reason": "error", "_error_message": weekly("2030-01-01T00:00:00Z")},
            {"_stop_reason": "error", "_error_message": FAILED_GO},
            {"status": "ok", "files": [{"path": "tests/test_slug.py", "text": TESTS_TEXT}]}])
        result = self.run_flow(repo, config=v2_config())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(role_calls(repo, "tests"), [
            ("command-code", "deepseek/deepseek-v4.1-flash", "low"),
            ("opencode-go", "deepseek-v4.1-flash", "low"),
            ("openai-codex", "gpt-6-luna", "xhigh"),
        ], "the tests chain keeps the owner-selected Command Code -> Go -> Luna xhigh order")

    def test_v2_plan_reserves_keep_their_documented_efforts(self):
        repo = self.fixture(plan=[
            {"_stop_reason": "error", "_error_message": "You have hit your ChatGPT usage limit (plus plan). Try again in ~40 min."},
            {"_stop_reason": "error", "_error_message": FAILED_GO},
            {"status": "ok", "steps": ["strip the input"], "interfaces": ["slugify(text) -> str"],
             "acceptance": ["leading and trailing whitespace is removed"]}])
        result = self.run_flow(repo, config=v2_config())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(role_calls(repo, "plan"), [
            ("openai-codex", "gpt-6.3-astra", "medium"),
            ("opencode-go", "deepseek-v4.1-flash", "low"),
            ("command-code", "deepseek/deepseek-v4.1-flash", "high"),
        ], "plan reserves are OpenCode Go DeepSeek low and Command Code DeepSeek high")

    def test_v2_mini_review_reserves_keep_high_effort_and_astra_62(self):
        repo = self.fixture(mini_review=[
            {"_stop_reason": "error", "_error_message": FAILED_GO},
            {"_stop_reason": "error", "_error_message": weekly("2030-01-01T00:00:00Z")},
            {"status": "approve", "reason": "served by Astra 6.2"}])
        result = self.run_flow(repo, config=v2_config())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(role_calls(repo, "mini_review"), [
            ("opencode-go", "deepseek-v4.1-flash", "high"),
            ("command-code", "deepseek/deepseek-v4.1-flash", "high"),
            ("openai-codex", "gpt-6.2-astra", "medium"),
        ], "mini_review keeps DeepSeek high and then Astra 6.2 medium")

    def test_v2_review_lanes_fall_back_to_their_documented_reserves(self):
        plan_review = self.fixture(name="plan-review", plan_review=[
            {"_quota": True}, {"status": "approve", "reason": "served by Sol 6.2"}])
        result = self.run_flow(plan_review, config=v2_config())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(role_calls(plan_review, "plan_review"), [
            ("claude-code", "claude-opus-5-5", "medium"),
            ("openai-codex", "gpt-6.2-sol", "medium"),
        ], "plan review falls back from external Opus to Sol 6.2 medium")

        review = self.fixture(name="review", review=[
            {"_stop_reason": "error", "_error_message": "429: " + json.dumps({"error": {"type": "usage_limit_reached"}})},
            {"status": "approve", "reason": "served by external Opus"}])
        result = self.run_flow(review, config=v2_config())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(role_calls(review, "review"), [
            ("openai-codex", "gpt-6.3-astra", "medium"),
            ("claude-code", "claude-opus-5-5", "medium"),
        ], "the final review falls back from Astra 6.3 to external Opus 5.5")

    def test_v1_keeps_its_own_primary_matrix(self):
        repo = self.fixture()
        result = self.run_flow(repo)
        self.assertEqual(result.returncode, 0, result.stderr)
        for call in repo.calls():
            if call["provider"] == "claude-code":
                self.assertFalse(call["repair_schema"], call["role"])
        self.assertEqual({role: (provider, model, thinking) for role, provider, model, thinking in repo.routes()}, {
            "explore": ("opencode-go", "deepseek-v4.1-flash", "low"),
            "plan": ("openai-codex", "gpt-6.3-astra", "medium"),
            "plan_review": ("claude-code", "claude-opus-5-5", "medium"),
            "code": ("openai-codex", "gpt-6.2-sol", "medium"),
            "tests": ("opencode-go", "glm-5.3-flash", "low"),
            "mini_review": ("openai-codex", "gpt-6.2-astra", "medium"),
            "review": ("claude-code", "claude-opus-5-5", "medium"),
        }, "subscription-v1 is unchanged by the v2 matrix")
        self.assertEqual(len(repo.routes()), 7, "every role ran exactly once")

    def test_v2_pauses_a_line_without_reset_and_allows_the_documented_overlap(self):
        repo = self.fixture(plan=[
            {"_stop_reason": "error", "_error_message": "You have hit your ChatGPT usage limit (plus plan). Try again in ~40 min."},
            {"_stop_reason": "error", "_error_message": FAILED_GO},
            {"status": "ok", "steps": ["strip the input"], "interfaces": ["slugify(text) -> str"],
             "acceptance": ["leading and trailing whitespace is removed"]}],
            mini_review=[{"status": "approve", "reason": "served by Command Code DeepSeek"}])
        result = self.run_flow(repo, config=v2_config())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(role_calls(repo, "mini_review"),
                         [("command-code", "deepseek/deepseek-v4.1-flash", "high")],
                         "a DeepSeek line without a reset is not tried again in the same run")
        self.assertEqual(outcomes(repo.root / "out", "mini_review"), [
            ("opencode-go", "deepseek-v4.1-flash", "skipped_subscription_quota"),
            ("command-code", "deepseek/deepseek-v4.1-flash", "response"),
        ], "the tests/mini-review DeepSeek overlap is allowed in v2")

    def red_scenario(self, **overrides):
        """A red check: the author writes the unfixed source, the tests fail, so the RED advisor is asked."""
        scenario = {
            "red_advisor": {"author": "code", "repair_paths": ["slug.py"]},
            "code": [{"status": "ok", "files": [{"path": "slug.py", "text": flow.UNFIXED_TEXT}]},
                     {"status": "ok", "files": [{"path": "slug.py", "text": CODE_TEXT}]}],
        }
        scenario.update(overrides)
        return self.fixture(**scenario)

    def test_v2_red_advisor_never_borrows_the_tests_deepseek_exception(self):
        repo = self.red_scenario(plan=[
            {"_stop_reason": "error", "_error_message": "You have hit your ChatGPT usage limit (plus plan). Try again in ~40 min."},
            {"status": "ok", "steps": ["strip the input"], "interfaces": ["slugify(text) -> str"],
             "acceptance": ["leading and trailing whitespace is removed"]}])
        result = self.run_flow(repo, config=v2_config())
        self.assertNotEqual(result.returncode, 0,
                            "without an independent RED lane the run stops safely")
        self.assertEqual(role_calls(repo, "red_advisor"), [],
                         "the advisor is not sent to the DeepSeek lines the tests already hold")
        self.assertEqual([role for role, _, _, _ in repo.routes()].count("code"), 1,
                         "no repair is attempted")
        self.assertFalse((repo.root / "out/result.patch").exists(), "nothing is published")
        details = terminal(repo.root / "out")
        self.assertEqual([(row["provider"], row["model"], row["outcome"])
                          for row in details["red_advisor_routing"]], [
            ("openai-codex", "gpt-6.3-astra", "skipped_subscription_quota"),
            ("opencode-go", "deepseek-v4.1-flash", "skipped_model_conflict"),
            ("command-code", "deepseek/deepseek-v4.1-flash", "skipped_model_conflict"),
            ("openai-codex", "gpt-6.2-astra", "skipped_subscription_quota"),
        ], "Codex is exhausted and the DeepSeek lines stay reserved for tests")

    def test_v2_red_advisor_still_reaches_astra_when_cc_and_go_are_exhausted(self):
        repo = self.red_scenario(explore=[
            {"_stop_reason": "error", "_error_message": weekly("2030-01-01T00:00:00Z")},
            {"_stop_reason": "error", "_error_message": FAILED_GO},
            {"status": "ok", "findings": ["served by Terra"]}])
        result = self.run_flow(repo, config=v2_config())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(role_calls(repo, "red_advisor"),
                         [("openai-codex", "gpt-6.3-astra", "medium")],
                         "the advisor still works through Codex when both DeepSeek subscriptions are exhausted")
        self.assertIn("+" + CODE_TEXT.splitlines()[1],
                      (repo.root / "out/result.patch").read_text(), "the advised repair is published once")


if __name__ == "__main__":
    unittest.main()

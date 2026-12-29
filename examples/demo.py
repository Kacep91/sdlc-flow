"""Запустите из корня проекта python3 -B examples/demo.py ./sdlc [--docs]"""

import json
import runpy
import subprocess
import sys
import tempfile
from pathlib import Path

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from tests import test_flow_autonomy as flow


def demo(binary, root, docs=False):
    project = root / "slug-demo"
    project.mkdir()
    source = project / "slug.py"
    source.write_text(flow.SOURCE, encoding="utf-8")
    if docs:
        return docs_demo(binary, project)

    sample = "--Hello--World--"
    task = (
        "Исправь slugify(value) в slug.py. Приводи текст к нижнему регистру. "
        "Убирай пробелы и дефисы по краям строки, а внутри заменяй каждую группу "
        "пробелов и дефисов одним дефисом. "
        f'Для "{sample}" должно получиться "hello-world". Добавь тесты в tests/test_slug.py.'
    )
    before = runpy.run_path(str(source))["slugify"](sample)
    print("Заглушка Pi возвращает готовые ответы моделей. Во временном проекте sdlc запускает unittest")
    print(task)
    print(f'До исправления    slugify("{sample}") → {before}\n', flush=True)

    profile = json.loads(subprocess.check_output([binary, "config"]))
    profile["checks"] = flow.direct_config()["checks"]
    profile["checks"][0]["old_code"] = True
    config = root / "config.json"
    config.write_text(json.dumps(profile), encoding="utf-8")
    config.chmod(0o600)

    scenario = flow.happy_scenario(plan={
        "status": "ok",
        "steps": [
            "В slug.py обрезать пробелы по краям, привести текст к нижнему регистру и заменить пробелы дефисами.",
            "Разбить строку по дефисам и соединить непустые части одним дефисом.",
            "В tests/test_slug.py проверить пробелы и повторные дефисы по краям строки и между словами.",
        ],
        "interfaces": ["slugify(value) -> str"],
        "acceptance": [
            'slugify("  Hello  World ") == "hello-world"',
            f'slugify("{sample}") == "hello-world"',
        ],
    })
    scenario["explore"].update(tier="M", read=["slug.py"], code=["slug.py"], tests=["tests/test_slug.py"])
    review = run_flow(binary, project, task, scenario, "--config", config)
    old_checks = [{"id": "check:1", "exit_code": 4}]
    if review.get("old_code_checks") != old_checks or review["checks"][0]["exit_code"] != 0:
        sys.exit("Не удалось подтвердить, что тесты падают на исходном коде и проходят после исправления")
    tests = project / "tests/test_slug.py"
    if source.read_bytes() != flow.CODE_TEXT.encode() or tests.read_bytes() != flow.TESTS_TEXT.encode():
        sys.exit("После применения патча код или тесты отличаются от ожидаемых")
    after = runpy.run_path(str(source))["slugify"](sample)
    if before != "--hello--world--" or after != "hello-world":
        sys.exit("slugify вернула неожиданный результат")
    print(f'\nПосле исправления slugify("{sample}") → {after}')
    print("Новые тесты выявили ошибку в исходном коде (old_code) и прошли после исправления")


def docs_demo(binary, project):
    task = "По slug.py напиши инструкцию и пример вызова slugify. Добавь в README.md ссылки на обе страницы и код."
    sample = "  Hello   World  "
    source = project / "slug.py"
    value = runpy.run_path(str(source))["slugify"](sample)
    example = f'`slugify("{sample}")` вернет `"{value}"`.\n'
    pages = {
        "docs/usage.md": "# Как вызвать slugify\n\nПередайте строку. Функция переведет текст в нижний регистр "
                         "и соединит слова дефисом. [Пример](example.md)\n",
        "docs/example.md": f"# Лишние пробелы\n\nМежду словами остается один дефис.\n\n{example}",
        "README.md": f"# slugify\n\n{example}\n[Инструкция](docs/usage.md) · [Пример](docs/example.md) · "
                     "[Исходный код](slug.py)\n",
    }
    waves = [["docs/usage.md"], ["docs/example.md"]]
    scenario = flow.happy_scenario(code=[{"status": "ok", "files": [{"path": name, "text": text}]}
                                         for name, text in pages.items()])
    scenario["explore"].update(tier="M", read=["slug.py"], code=list(pages), tests=[])
    scenario["explore"] = [{"status": "read", "paths": ["slug.py"]}, scenario["explore"]]
    scenario["plan"].update(steps=[task], waves=waves, acceptance=["Из README.md открываются обе страницы и код."])
    print("Ответы моделей подготовлены заранее. Ссылки проверяет sdlc.")
    print(task, flush=True)
    review = run_flow(binary, project, task, scenario, "--docs", "--quiet")
    if review["plan"]["waves"] != waves or review["plan"]["navigation"] != ["README.md"]:
        sys.exit("В плане нужны две волны и отдельный шаг для README.md")
    if not any(c["argv"] == ["sdlc", "docs"] and c["exit_code"] == 0 for c in review["checks"]):
        sys.exit("Не удалось подтвердить, что ссылки прошли проверку")
    if source.read_bytes() != flow.SOURCE.encode():
        sys.exit("При подготовке README.md изменился slug.py")
    for name, text in pages.items():
        if (project / name).read_bytes() != text.encode():
            sys.exit(f"Содержимое {name} отличается от примера")
    print("За две волны Flow подготовил инструкцию и пример, затем собрал README.md.")
    print(f"\n{pages['README.md']}")
    print("Ссылки на обе страницы и slug.py прошли проверку. Исходник не изменился.")


def run_flow(binary, project, task, scenario, *options):
    root = project.parent
    home = root / "home"
    tools = root / "bin"
    out = root / "out"
    home.mkdir()
    tools.mkdir()
    (root / "scenario.json").write_text(json.dumps(scenario), encoding="utf-8")
    pi = tools / "pi"
    pi.write_text(flow.FAKE_PI, encoding="utf-8")
    pi.chmod(0o700)
    (tools / "python3").symlink_to(sys.executable)
    env = {
        "PATH": str(tools),
        "HOME": str(home),
        "XDG_CONFIG_HOME": str(home / "config"),
        "XDG_STATE_HOME": str(home / "state"),
        "FAKE_PI_LOG": str(root),
        "PYTHONDONTWRITEBYTECODE": "1",
    }

    result = subprocess.run(
        [binary, project.name, *options, "--out", out],
        cwd=root, env=env, input=task, text=True, stdout=subprocess.DEVNULL, timeout=60,
    )
    if result.returncode:
        sys.exit(result.returncode)

    calls = (root / "calls.jsonl").read_text(encoding="utf-8").splitlines()
    requests = (json.loads(line)["request"] for line in calls)
    review, = (r["package"] for r in requests if r["role"] == "review")
    patch = (out / "result.patch").read_bytes()
    if not patch or patch != review["patch"].encode():
        sys.exit("Сохранённый патч пуст или отличается от патча, который прошел ревью")
    return review


if __name__ == "__main__":
    if len(sys.argv) < 2 or sys.argv[2:] not in ([], ["--docs"]):
        sys.exit("Запустите python3 -B examples/demo.py ./sdlc [--docs]")
    try:
        with tempfile.TemporaryDirectory(prefix="sdlc-demo-", dir="/tmp") as directory:
            demo(Path(sys.argv[1]).resolve(), Path(directory).resolve(), docs=sys.argv[2:] == ["--docs"])
    except subprocess.TimeoutExpired:
        sys.exit("sdlc не завершился за минуту")
    except (OSError, ValueError, KeyError, IndexError):
        sys.exit("Не удалось запустить пример или прочитать результат. Проверьте путь к исполняемому файлу sdlc")
    print("Временная папка с проектом, патчем и журналами удалена")

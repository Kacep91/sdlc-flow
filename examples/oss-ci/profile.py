"""Generate a single-model Flow profile with structure checks only."""

import argparse
import json
import re
from pathlib import Path


CODE_PATH = "catalog.py"
TEST_PATH = "tests/test_catalog.py"
STRUCTURE = [{"argv": ["sdlc", "structure"], "red_exit_codes": [1]}]
THINKING = ("off", "minimal", "low", "medium", "high", "xhigh", "max")
NAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.:/@+\-]*")


def profile(provider, model, thinking, project=False):
    if (provider == "claude-code" or not NAME.fullmatch(provider)
            or not NAME.fullmatch(model) or thinking not in THINKING):
        raise ValueError("Specify a Pi provider, model and an explicit thinking level")
    defaults = json.loads((Path(__file__).resolve().parents[2] / "configs/defaults.json").read_bytes())
    route = {"provider": provider, "model": model, "thinking": thinking}
    result = {
        "roles": dict.fromkeys(defaults["roles"], route),
        "format_correction": "direct",
        "checks": STRUCTURE,
        "timeout": defaults["timeout"],
        "limits": defaults["limits"],
    }
    if project:
        result.update(automatic=defaults["automatic"], allow_single_writer=True)
    else:
        result.update(input_paths=[CODE_PATH], write_paths={"code": [CODE_PATH], "tests": [TEST_PATH]})
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("provider")
    parser.add_argument("model")
    parser.add_argument("thinking")
    parser.add_argument("--project", action="store_true", help="discover paths in any project, not just catalog.py")
    try:
        print(json.dumps(profile(**vars(parser.parse_args()))))
    except (OSError, ValueError, KeyError):
        parser.exit(2, "Cannot build the profile; check the three arguments and the Flow checkout\n")

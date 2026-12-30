"""Container-side adapter for the fixed catalog exercise, not a general Python test runner."""

import ast
import json
import sys
import tokenize
import unittest
from copy import copy
from io import BytesIO
from pathlib import Path
from types import ModuleType


TEST_ID = "test_catalog.CatalogTests.test_leading_zero_sku"
REQUIRED_TEST = "test_leading_zero_sku"
REJECTED = {"status": "candidate_rejected"}
CANDIDATE_TEST_FAILURE = "candidate_tests_failed"


class CandidateRejected(ValueError):
    pass


def require(condition, message):
    if not condition:
        raise ValueError(message)


def source_tree(source):
    try:
        encoding, _ = tokenize.detect_encoding(BytesIO(source).readline)
        require(encoding == "utf-8", "expected UTF-8 Python without a BOM")
        return ast.parse(source.decode("utf-8"))
    except (SyntaxError, UnicodeError) as error:
        raise ValueError("invalid Python source") from error


def same(left, right):
    return ast.dump(left) == ast.dump(right)


def name(node, identifier=None):
    return isinstance(node, ast.Name) and (identifier is None or node.id == identifier)


def header(node):
    result = copy(node)
    result.body = [ast.Pass()]
    return result


def legacy_helper(tree, call, lookup):
    if not (isinstance(call, ast.Call) and name(call.func) and not call.keywords
            and len(call.args) == 1 and name(call.args[0], "sku")):
        return None
    helpers = [node for node in tree.body if isinstance(node, ast.FunctionDef) and node.name == call.func.id]
    if len(helpers) != 1:
        return None
    helper = helpers[0]
    for stub in ("def legacy(sku): pass", "def legacy(sku: str) -> str: pass"):
        expected = ast.parse(stub).body[0]
        expected.name = helper.name
        if same(header(helper), expected):
            break
    else:
        return None
    if any(name(node, helper.name) for stmt in tree.body if stmt is not lookup for node in ast.walk(stmt)):
        return None
    return helper


def validate_candidate(base: bytes, source: bytes) -> ast.Module:
    original = source_tree(base)
    lookups = [stmt for stmt in original.body if isinstance(stmt, ast.FunctionDef) and stmt.name == "lookup"]
    require(len(lookups) == 1, "expected one lookup in the baseline")
    lookup, = lookups
    tail = lookup.body[-1]
    require(isinstance(tail, ast.Return) and isinstance(tail.value, ast.Call), "expected a baseline dictionary lookup")
    call = tail.value
    require(isinstance(call.func, ast.Attribute) and name(call.func.value) and call.func.attr == "get"
            and len(call.args) == 1 and not call.keywords, "expected a baseline dictionary lookup")
    helper = legacy_helper(original, call.args[0], lookup)
    # Сверяем весь модуль, чтобы правка lookup не могла поменять данные, импорты или окружение теста
    doc = lookup.body[:1] if ast.get_docstring(lookup, clean=False) is not None else []
    lookup.body = doc + [ast.Return(value=ast.Call(func=call.func, args=[ast.Name(id="sku", ctx=ast.Load())], keywords=[]))]
    try:
        candidate = source_tree(source)
    except ValueError as error:
        raise CandidateRejected("invalid candidate source") from error
    if same(candidate, original):
        return candidate
    if helper is not None:
        original.body.remove(helper)
        if same(candidate, original):
            return candidate
    raise CandidateRejected("candidate differs from the direct lookup")


def literal(node, types):
    return isinstance(node, ast.Constant) and type(node.value) in types


def literal_assertion(stmt):
    if not isinstance(stmt, ast.Expr) or not isinstance(stmt.value, ast.Call):
        return False
    check = stmt.value
    if not (isinstance(check.func, ast.Attribute) and name(check.func.value, "self") and not check.keywords):
        return False
    if check.func.attr == "assertEqual" and len(check.args) == 2:
        if not literal(check.args[1], (str, type(None))):
            return False
    elif check.func.attr != "assertIsNone" or len(check.args) != 1:
        return False
    lookup = check.args[0]
    return (isinstance(lookup, ast.Call) and name(lookup.func, "lookup") and not lookup.keywords
            and len(lookup.args) == 1 and literal(lookup.args[0], (str,)))


def validate_tests(source: bytes) -> ast.Module:
    tree = source_tree(source)
    import_unittest = ast.parse("import unittest").body[0]
    import_lookup = ast.parse("from catalog import lookup").body[0]
    main_guard = ast.parse('if __name__ == "__main__": unittest.main()').body[0]
    body = tree.body[:-1] if tree.body and same(tree.body[-1], main_guard) else tree.body
    require(len(body) in (2, 3), "expected imports and one test class")
    imports, klass = body[:-1], body[-1]
    global_lookup = len(imports) == 2
    require(sum(same(stmt, import_unittest) for stmt in imports) == 1
            and sum(same(stmt, import_lookup) for stmt in imports) == global_lookup, "unexpected test imports")
    require(isinstance(klass, ast.ClassDef)
            and same(header(klass), ast.parse("class CatalogTests(unittest.TestCase): pass").body[0]),
            "expected an unmodified unittest class header")
    required_assert = ast.parse('self.assertEqual(lookup("007"), "Bond")').body[0]
    seen = set()
    for test in klass.body:
        require(isinstance(test, ast.FunctionDef) and test.name.startswith("test_") and test.name not in seen,
                "expected uniquely named test methods")
        expected = ast.parse("def test_method(self) -> None: pass" if test.returns is not None
                             else "def test_method(self): pass").body[0]
        expected.name = test.name
        require(same(header(test), expected), "unexpected test method header")
        local_lookup = same(test.body[0], import_lookup)
        checks = test.body[1:] if local_lookup else test.body
        require(global_lookup or local_lookup, "missing test lookup import")
        if test.name == REQUIRED_TEST:
            require(len(checks) == 1 and same(checks[0], required_assert), "expected exactly the SKU regression assertion")
        else:
            require(checks and all(literal_assertion(stmt) for stmt in checks), "unexpected test statement")
        seen.add(test.name)
    require(REQUIRED_TEST in seen, "missing mandatory regression test")
    return tree


def load_module(module_name, file, code):
    module = ModuleType(module_name)
    module.__file__ = str(file)
    sys.modules[module_name] = module
    exec(code, module.__dict__)
    return module


def regression(module, variant):
    klass = module.CatalogTests
    names = [REQUIRED_TEST] if variant == "baseline" else sorted(
        name for name in vars(klass) if name.startswith("test_"))
    require(REQUIRED_TEST in names, "missing regression test")
    cases = [klass(name) for name in names]
    result = unittest.TestResult()
    unittest.TestSuite(cases).run(result)
    require(result.testsRun == len(cases), "incomplete test run")
    irregular = result.errors or result.skipped or result.expectedFailures or result.unexpectedSuccesses
    failure = None
    if variant == "candidate":
        if irregular or result.failures:
            failure = CANDIDATE_TEST_FAILURE
    else:
        require(not irregular and cases[0].id() == TEST_ID, "regression test did not complete normally")
        if result.failures:
            (failed, text), = result.failures
            require(failed is cases[0], "unexpected failing test")
            failure, = (line for line in text.splitlines() if line.startswith("AssertionError: "))
    return {"id": TEST_ID, "failure": failure}


def main(root, mode, baseline_catalog, variant):
    require(mode in ("behavior", "regression") and variant in ("baseline", "candidate"), "unknown probe mode")
    original = baseline_catalog.read_bytes()
    catalog_file, tests_file = root / "catalog.py", root / "tests/test_catalog.py"
    try:
        catalog = (validate_candidate(original, catalog_file.read_bytes()) if variant == "candidate"
                   else source_tree(original))
    except CandidateRejected:
        yield REJECTED
        return
    try:
        tests = validate_tests(tests_file.read_bytes())
    except ValueError:
        yield REJECTED
        return
    # Выполняем проверенное дерево, повторного импорта файла не будет
    catalog_code = compile(catalog, str(catalog_file), "exec", dont_inherit=True)
    tests_code = compile(tests, str(tests_file), "exec", dont_inherit=True) if mode == "regression" else None
    catalog_module = load_module("catalog", catalog_file, catalog_code)
    if mode == "behavior":
        for line in sys.stdin:
            request = json.loads(line)
            value = catalog_module.lookup(request["sku"])
            if value is not None and type(value) is not str:
                raise ValueError("unexpected lookup return type")
            yield {"id": request["id"], "value": value}
    else:
        yield regression(load_module("test_catalog", tests_file, tests_code), variant)


if __name__ == "__main__":
    root, mode, reference, variant = sys.argv[1:]
    for response in main(Path(root), mode, Path(reference), variant):
        print(json.dumps(response, allow_nan=False), flush=True)

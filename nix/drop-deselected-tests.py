"""Delete the upstream harness tests that scripts/test-e2e.py deselects
(HARNESS_UNSUPPORTED) from a copied tree, so checks over the tree skip them
too: a test the suite cannot run is not type-checked against it either.

Usage: drop-deselected-tests.py <test-e2e.py> <tree>
"""

import ast
import runpy
import sys
from collections import defaultdict
from pathlib import Path

runner, root = sys.argv[1], Path(sys.argv[2])
by_file = defaultdict(set)
for test in runpy.run_path(runner)["HARNESS_UNSUPPORTED"]:
    path, name = test.split("::")
    by_file[path].add(name)
for path, names in by_file.items():
    file = root / path
    lines = file.read_text().splitlines(keepends=True)
    found = [
        node
        for node in ast.parse("".join(lines)).body
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef))
        and node.name in names
    ]
    missing = names - {node.name for node in found}
    if missing:
        sys.exit(f"{path}: deselected tests not found: {', '.join(sorted(missing))}")
    for node in sorted(found, key=lambda node: node.lineno, reverse=True):
        start = min([node.lineno, *(d.lineno for d in node.decorator_list)]) - 1
        del lines[start : node.end_lineno]
    file.write_text("".join(lines))

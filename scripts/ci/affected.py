"""Select race-test packages for a diff against the checked-out PR merge tree."""

import json
import os
from pathlib import Path
import subprocess


BINARY_TESTS = {"test/blackbox", "scripts/performance"}
QUALITY = "test/qualitygate"


def test_inputs():
    template = '{{.ImportPath}}|{{.Dir}}|{{join .Deps ","}}'
    rows = subprocess.check_output(["go", "list", "-race", "-test", "-f", template, "./..."], text=True)
    directories, dependencies = {}, {}
    for row in rows.splitlines():
        package, directory, deps = row.split("|")
        directories[package] = os.path.relpath(directory)
        dependencies[package] = deps.split(",")

    inputs = {}
    for package, directory in directories.items():
        if package + ".test" in dependencies:
            inputs[directory] = {directory} | {directories[p] for p in dependencies[package + ".test"] if p in directories}
        if directory == "cmd/database" and " " not in package and not package.endswith(".test"):
            binary_inputs = {directory} | {directories[p] for p in dependencies[package] if p in directories}
    for package in BINARY_TESTS:
        inputs[package].update(binary_inputs)
    return inputs


def select(paths, inputs):
    selected = set()
    inventory = json.loads(Path("docs/conformance-evidence.json").read_text())
    evidence = {item for story in inventory["stories"] for item in story["evidence"]}
    for path in paths:
        directory = str(Path(path).parent)
        if path in evidence or path == "docs/conformance-evidence.json":
            selected.add(QUALITY)
        if directory == "test/blackbox" and path.endswith(".go"):
            selected.add(QUALITY)
        if path.startswith("docs/query-explanation/"):
            selected.add("internal/queryexplanation")
        elif path.startswith("test/qualitygate/testdata/") or path == "config/messgo.xml":
            selected.add(QUALITY)
        elif path.startswith("scripts/compatibility/"):
            selected.add("test/blackbox")
        elif path.endswith("_test.go") and directory in inputs:
            selected.add(directory)
        elif path.endswith(".go") and any(directory in deps for deps in inputs.values()):
            selected.update(p for p, deps in inputs.items() if directory in deps)
        elif path.startswith(("docs/", ".agents/", ".claude/")) or (directory == "." and path.endswith(".md")):
            continue
        else:
            return set(inputs)
    return selected


def changed_paths(base):
    diff = subprocess.check_output(["git", "diff", "--no-renames", "--name-only", "-z", base, "HEAD", "--"])
    return list(map(os.fsdecode, diff.split(b"\0")[:-1]))


def main():
    inputs = test_inputs()
    base = os.environ.get("GITHUB_BASE_SHA")
    packages = select(changed_paths(base), inputs) if base else set(inputs)
    print(f"Selected {len(packages)}/{len(inputs)} race-test packages:", *sorted(packages), flush=True)
    if packages:
        # Subprocess builds and repository fixtures are not all in Go's test-result cache key.
        subprocess.run(["go", "test", "-race", "-count=1", *("./" + p for p in sorted(packages))], check=True)


if __name__ == "__main__":
    main()

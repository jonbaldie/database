"""Select race-test packages for a diff against the checked-out PR merge tree."""

import json
import os
from pathlib import Path
import subprocess


BINARY_TESTS = {"test/blackbox", "scripts/performance"}
QUALITY = "test/qualitygate"
PROSE = {"README.md", "CHANGELOG.md", "AGENTS.md", "CODING_STANDARDS.md", "COMPATIBILITY.md", "GLOSSARY.md"}


def test_inputs():
    template = '{{.ImportPath}}|{{.Dir}}|{{join .Deps ","}}'
    rows = subprocess.check_output(["go", "list", "-buildvcs=false", "-race", "-test", "-f", template, "./..."], text=True)
    directories, dependencies = {}, {}
    for row in rows.splitlines():
        package, directory, deps = row.split("|")
        directories[package] = os.path.relpath(directory)
        dependencies[package] = deps.split(",")

    inputs = {}
    for package, directory in directories.items():
        if package + ".test" in dependencies:
            inputs[directory] = {directory} | {directories[p] for p in dependencies[package + ".test"] if p in directories}
    template = '{{with .Module}}{{if .Main}}{{$.Dir}}{{end}}{{end}}'
    binary = subprocess.check_output(["go", "list", "-buildvcs=false", "-deps", "-f", template, "./cmd/database"], text=True)
    binary_inputs = {os.path.relpath(directory) for directory in binary.splitlines() if directory}
    for package in BINARY_TESTS:
        inputs[package].update(binary_inputs)
    return inputs


def select(paths, inputs):
    selected = set()
    inventory = json.loads(Path("docs/conformance-evidence.json").read_text())
    evidence = {item for story in inventory["stories"] for item in story["evidence"]}
    for path in paths:
        directory = str(Path(path).parent)
        if path in evidence:
            selected.add(QUALITY)
        if directory in {"test/blackbox", "scripts/performance"} and path.endswith(".go"):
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
        elif path in {"docs/conformance-evidence.md", "docs/conformance-evidence.json"}:
            selected.add(QUALITY)
        elif path in PROSE or (path in evidence and path.endswith(".md")):
            continue
        else:
            return set(inputs)
    return selected


def changed_paths(base):
    merge_base = subprocess.check_output(["git", "merge-base", base, "HEAD"], text=True).strip()
    diff = subprocess.check_output(["git", "diff", "--no-renames", "--name-only", "-z", merge_base, "HEAD", "--"])
    return list(map(os.fsdecode, diff.split(b"\0")[:-1]))


def main():
    inputs = test_inputs()
    base = os.environ.get("GITHUB_BASE_SHA")
    packages = select(changed_paths(base), inputs) if base else set(inputs)
    print(f"Selected {len(packages)}/{len(inputs)} race-test packages:", *sorted(packages), flush=True)
    if packages:
        # Subprocess builds and repository fixtures are not all in Go's test-result cache key.
        targets = ["./..."] if packages == set(inputs) else ["./" + p for p in sorted(packages)]
        subprocess.run(["go", "test", "-buildvcs=false", "-race", "-count=1", *targets], check=True)


if __name__ == "__main__":
    main()

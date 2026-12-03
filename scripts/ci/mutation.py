import os
import subprocess

from affected import changed_paths


def target(paths):
    if paths is None or any(p in {"Makefile", "go.sum", "go.mod", "scripts/mutation-threshold.sh",
                                  "scripts/test-mutation-threshold.sh", ".github/workflows/ci.yml"}
                            or p.startswith(("testdata/mutation-threshold/", "scripts/ci/")) for p in paths):
        return "mutation"
    if any(p.endswith(".go") and not p.endswith("_test.go") for p in paths):
        return "mutation-lines"
    return None


if __name__ == "__main__":
    base = os.environ.get("GITHUB_BASE_SHA")
    gate = target(changed_paths(base) if base else None)
    if gate:
        subprocess.run(["make", gate], check=True)
    else:
        print("No changes to production Go code or the mutation gate.")

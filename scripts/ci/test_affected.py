from contextlib import contextmanager
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from affected import changed_paths, select, test_inputs
from mutation import target

SELECTOR = Path(__file__).resolve().with_name("affected.py")


@contextmanager
def temporary_repo():
    original = Path.cwd()
    with tempfile.TemporaryDirectory() as tmp:
        os.chdir(tmp)
        try:
            yield
        finally:
            os.chdir(original)


class Selection(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.inputs = test_inputs()

    def test_reachability(self):
        cases = {
            "README.md": set(),
            "internal/credential/credential_test.go": {"internal/credential"},
            "cmd/database/main.go": {"cmd/database", "test/blackbox", "scripts/performance"},
            "test/blackbox/operator_workflows_test.go": {"test/blackbox", "test/qualitygate"},
            "scripts/performance/server_test.go": {"scripts/performance", "test/qualitygate"},
            "docs/performance-acceptance.md": {"test/qualitygate"},
            "docs/query-explanation/examples/plan.json": {"internal/queryexplanation"},
            "test/qualitygate/testdata/goto_violation_test.go": {"test/qualitygate"},
            "scripts/compatibility/php.php": {"test/blackbox"},
            "go.mod": set(self.inputs),
            "internal/removed/package.go": set(self.inputs),
            "docs/new-fixture.json": set(self.inputs),
            "docs/new-fixture.md": set(self.inputs),
            "new-input": set(self.inputs),
        }
        for path, expected in cases.items():
            with self.subTest(path=path):
                self.assertEqual(select([path], self.inputs), expected)

    def test_transitive_dependency(self):
        selected = select(["internal/storage/wal.go", "docs/conformance-evidence.json"], self.inputs)
        self.assertTrue({"internal/mysql", "cmd/database", "scripts/performance", "test/blackbox", "test/qualitygate"} <= selected)
        self.assertNotIn("internal/credential", selected)

    def test_build_modes(self):
        with temporary_repo():
            Path("go.mod").write_text("module example.com/probe\n\ngo 1.26\n")
            for pkg in ("cmd/database", "test/blackbox", "scripts/performance"):
                Path(pkg).mkdir(parents=True)
                Path(pkg, "main.go").write_text("package main\nfunc main() {}\n")
                Path(pkg, "main_test.go").write_text("package main\nimport \"testing\"\nfunc TestProbe(t *testing.T) {}\n")
            Path("normal").mkdir()
            Path("normal/input.go").write_text("package normal\n")
            Path("cmd/database/normal.go").write_text('//go:build !race\n\npackage main\nimport _ "example.com/probe/normal"\n')
            inputs = test_inputs()
            consumers = {package for package, deps in inputs.items() if "normal" in deps}
            self.assertEqual(consumers, {"test/blackbox", "scripts/performance"})

            Path("standalone").mkdir()
            Path("standalone/race.go").write_text("//go:build race\n\npackage standalone\nvar _ = missingRaceSymbol\n")
            full = subprocess.run([sys.executable, SELECTOR], env={**os.environ, "GITHUB_BASE_SHA": ""},
                                  capture_output=True, text=True)
            self.assertNotEqual(full.returncode, 0)
            self.assertIn("undefined: missingRaceSymbol", full.stderr)

    def test_mutation_scope(self):
        self.assertIsNone(target(["internal/mysql/mysql_test.go"]))
        self.assertEqual(target(["internal/mysql/mysql.go"]), "mutation-lines")
        self.assertEqual(target(["scripts/test-mutation-threshold.sh"]), "mutation")
        self.assertEqual(target(None), "mutation")

    def test_diff_includes_both_sides_of_rename(self):
        with temporary_repo():
            def git(*args):
                subprocess.run(["git", "-c", "user.name=CI", "-c", "user.email=ci@example.invalid", *args], check=True)
            git("init", "-q")
            Path("old path").write_text("example\n")
            git("add", ".")
            git("commit", "-qm", "base")
            git("mv", "old path", "new\npath")
            git("commit", "-qm", "rename")
            self.assertCountEqual(changed_paths("HEAD^"), ["old path", "new\npath"])

    def test_diff_ignores_diverged_base_commits(self):
        with temporary_repo():
            def git(*args):
                subprocess.run(["git", "-c", "user.name=CI", "-c", "user.email=ci@example.invalid", *args], check=True)
            git("init", "-q")
            Path("shared.go").write_text("package p\n")
            git("add", ".")
            git("commit", "-qm", "base")
            base_branch = subprocess.check_output(["git", "rev-parse", "--abbrev-ref", "HEAD"], text=True).strip()
            git("checkout", "-qb", "feature")
            Path("feature.go").write_text("package p\n")
            git("add", ".")
            git("commit", "-qm", "feature change")
            git("checkout", "-q", base_branch)
            Path("base_only.go").write_text("package p\n")
            git("add", ".")
            git("commit", "-qm", "base only change")
            base_tip = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
            git("checkout", "-q", "feature")
            self.assertEqual(changed_paths(base_tip), ["feature.go"])

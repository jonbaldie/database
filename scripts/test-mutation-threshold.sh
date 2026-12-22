#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
gate_script="$script_dir/mutation-threshold.sh"
fixture_dir="$script_dir/../testdata/mutation-threshold"

if ! command -v mutago >/dev/null 2>&1; then
	echo "mutation threshold test: install mutago before running this test" >&2
	exit 1
fi
if [[ -z "${MUTAGO_VERSION:-}" ]]; then
	echo "mutation threshold test: MUTAGO_VERSION is not set; run make mutation" >&2
	exit 1
fi

temporary_directory="$(mktemp -d)"
trap 'rm -rf "$temporary_directory"' EXIT
export GOCACHE="${GOCACHE:-$temporary_directory/cache}"
workspace="$temporary_directory/project"
mkdir -p "$workspace"
cp "$fixture_dir/go.mod" "$workspace/"
printf 'package mutationprobe\n\nfunc Unchanged(n int) bool { return n > 100 }\n' > "$workspace/positive.go"

cd "$workspace"
git init -q
git config user.email mutation-threshold-test@example.invalid
git config user.name "Mutation Threshold Test"
git add go.mod positive.go
git commit -qm "baseline with unrelated untested code"
base="$(git rev-parse HEAD)"
tail -n +2 "$fixture_dir/positive.go.fixture" >> positive.go
git add positive.go
git commit -qm "add changed production code"

expected_source="$temporary_directory/positive.go.expected"
cp positive.go "$expected_source"

fake_tool_directory="$temporary_directory/fake-mutago"
mkdir -p "$fake_tool_directory"
printf '#!/bin/sh\necho "fake mutago: the covered-code mutation score is 100.00%%"\n' > "$fake_tool_directory/mutago"
chmod +x "$fake_tool_directory/mutago"
if PATH="$fake_tool_directory:$PATH" GITHUB_BASE_SHA="$base" "$gate_script" > "$temporary_directory/fake-mutago.log" 2>&1; then
	cat "$temporary_directory/fake-mutago.log"
	echo "mutation threshold regression: an unpinned mutago passed the gate" >&2
	exit 1
fi
if ! grep -Fq "is not github.com/quality-gates/mutago/v2 $MUTAGO_VERSION" "$temporary_directory/fake-mutago.log"; then
	cat "$temporary_directory/fake-mutago.log"
	echo "mutation threshold regression: an unpinned mutago was not reported" >&2
	exit 1
fi
echo "mutation threshold regression: an unpinned mutago was rejected"
printf 'existing report\n' > report.json
cp report.json "$temporary_directory/report.expected"
no_tests_output="$temporary_directory/no-tests.log"
set +e
MUTATION_THRESHOLD=0.80 GITHUB_BASE_SHA="$base" GOMAXPROCS=2 GOFLAGS='-p=2' "$gate_script" >"$no_tests_output" 2>&1
no_tests_status=$?
set -e
cat "$no_tests_output"
if [[ "$no_tests_status" -ne 4 ]]; then
	echo "mutation threshold regression: no-test project did not fail with gate exit 4 (got $no_tests_status)" >&2
	exit 1
fi
if ! grep -Fq 'mutation score is 0.00%' "$no_tests_output" || ! grep -Fq 'below minimum required 80.00%' "$no_tests_output"; then
	echo "mutation threshold regression: no-test project did not report MSI below the threshold" >&2
	exit 1
fi
if ! cmp -s "$expected_source" positive.go; then
	echo "mutation threshold regression: source was not restored after the failing gate run" >&2
	exit 1
fi

echo "mutation threshold regression: no-test project was rejected"

cat > positive_test.go <<'EOF'
package mutationprobe

import (
	"os"
	"testing"
)

func TestUnrelatedDoesNotRunPerMutant(t *testing.T) {
	path := os.Getenv("UNRELATED_RUNS_FILE")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("run\n"); err != nil {
		t.Fatal(err)
	}
}

func TestIsPositiveBoundaries(t *testing.T) {
	for _, test := range []struct {
		name  string
		input int
		want  bool
	}{
		{name: "negative", input: -1, want: false},
		{name: "zero", input: 0, want: false},
		{name: "positive", input: 1, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := IsPositive(test.input); got != test.want {
				t.Errorf("IsPositive(%d) = %t, want %t", test.input, got, test.want)
			}
		})
	}
}
EOF

unrelated_runs_file="$temporary_directory/unrelated-runs.log"
tests_output="$temporary_directory/tests.log"
set +e
UNRELATED_RUNS_FILE="$unrelated_runs_file" MUTATION_THRESHOLD=0.80 GITHUB_BASE_SHA="$base" GOMAXPROCS=2 GOFLAGS='-p=2' "$gate_script" >"$tests_output" 2>&1
tests_status=$?
set -e
cat "$tests_output"
if [[ "$tests_status" -ne 0 ]]; then
	echo "mutation threshold regression: boundary tests did not pass the 0.80 gate" >&2
	exit 1
fi
unrelated_runs="$(wc -l < "$unrelated_runs_file" | tr -d ' ')"
if (( unrelated_runs > 3 )); then
	echo "mutation threshold regression: unrelated test ran $unrelated_runs times across 5 mutants (per-test filtering inactive)" >&2
	exit 1
fi
if ! grep -Fq 'The mutation score is 100.00%' "$tests_output" || ! grep -Fq 'The covered-code mutation score is 100.00%' "$tests_output"; then
	echo "mutation threshold regression: boundary tests did not kill all fixture mutants" >&2
	exit 1
fi
if ! cmp -s "$expected_source" positive.go; then
	echo "mutation threshold regression: source was not restored after the passing gate run" >&2
	exit 1
fi

echo "mutation threshold regression: boundary tests killed all changed-line mutants"
echo "mutation threshold regression: unchanged untested function was excluded"
echo "mutation threshold regression: source was restored after both runs"

if GITHUB_BASE_SHA=missing-base "$gate_script" > "$temporary_directory/invalid-base.log" 2>&1; then
	echo "mutation threshold regression: an invalid base passed the gate" >&2
	exit 1
fi
echo "mutation threshold regression: an invalid base was rejected"

unrelated="$(git commit-tree HEAD^{tree} -m 'unrelated history')"
if GITHUB_BASE_SHA="$unrelated" "$gate_script" > "$temporary_directory/unrelated.log" 2>&1; then
	echo "mutation threshold regression: a failed diff passed the gate" >&2
	exit 1
fi
echo "mutation threshold regression: a failed diff was rejected"

if ! cmp -s "$temporary_directory/report.expected" report.json; then
	echo "mutation threshold regression: an existing report was overwritten" >&2
	exit 1
fi
echo "mutation threshold regression: an existing report was preserved"

git add positive_test.go
git commit -qm "add boundary tests"
local_base="$(git rev-parse HEAD)"
printf 'package mutationprobe\n\nfunc Unchanged(n int) bool { return n > 100 }\n\nfunc IsPositive(n int) bool { return n >= 1 }\n' > positive.go
git add positive.go
GITHUB_BASE_SHA="$local_base" "$gate_script" > "$temporary_directory/staged.log" 2>&1
if ! grep -Fq 'mutation score is 100.00%' "$temporary_directory/staged.log"; then
	echo "mutation threshold regression: staged production lines were not checked" >&2
	exit 1
fi
git restore --staged positive.go
GITHUB_BASE_SHA="$local_base" "$gate_script" > "$temporary_directory/unstaged.log" 2>&1
if ! grep -Fq 'mutation score is 100.00%' "$temporary_directory/unstaged.log"; then
	echo "mutation threshold regression: unstaged production lines were not checked" >&2
	exit 1
fi
echo "mutation threshold regression: staged and unstaged lines were checked"

warm_gocache="$temporary_directory/warm-gocache"
mkdir -p "$warm_gocache"
printf 'GOCACHE=%s\n' "$warm_gocache" > "$temporary_directory/go.env"
env -u GOCACHE GOENV="$temporary_directory/go.env" GITHUB_BASE_SHA="$local_base" "$gate_script" > "$temporary_directory/gocache.log" 2>&1
if [[ -z "$(ls -A "$warm_gocache")" ]]; then
	echo "mutation threshold regression: unset GOCACHE did not reuse go env GOCACHE" >&2
	exit 1
fi
echo "mutation threshold regression: unset GOCACHE reused go env GOCACHE"

cat > 00_slow_test.go <<'EOF'
package mutationprobe

import (
	"os"
	"testing"
	"time"
)

func TestSlowHealthySuite(t *testing.T) {
	time.Sleep(11 * time.Second)
	if path := os.Getenv("SLOW_RUNS_FILE"); path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString("done\n"); err != nil {
			t.Fatal(err)
		}
	}
	if !IsPositive(1) {
		t.Fatal("expected positive")
	}
}
EOF
slow_runs_file="$temporary_directory/slow-runs.log"
SLOW_RUNS_FILE="$slow_runs_file" GITHUB_BASE_SHA="$local_base" "$gate_script" > "$temporary_directory/slow-suite.log" 2>&1
if ! grep -Fq 'The mutation score is 100.00%' "$temporary_directory/slow-suite.log"; then
	cat "$temporary_directory/slow-suite.log"
	echo "mutation threshold regression: a healthy suite slower than ten seconds was rejected" >&2
	exit 1
fi
slow_runs="$(wc -l < "$slow_runs_file" | tr -d ' ')"
if (( slow_runs < 4 )); then
	cat "$temporary_directory/slow-suite.log"
	echo "mutation threshold regression: slow covering test completed only $slow_runs times (expected mutant runs to complete past 10s)" >&2
	exit 1
fi
echo "mutation threshold regression: the mutant budget follows the healthy baseline ($slow_runs completed sleeps)"

git checkout -q -- positive.go
rm -f 00_slow_test.go
git checkout -qb diverged-base "$base"
printf 'package mutationprobe\n\nfunc Unchanged(n int) bool { return n > 200 }\n' > positive.go
git add positive.go
git commit -qm "base branch advances on untouched function"
diverged_base="$(git rev-parse HEAD)"
git checkout -q -
GITHUB_BASE_SHA="$diverged_base" "$gate_script" > "$temporary_directory/diverged.log" 2>&1
if ! grep -Fq 'The mutation score is 100.00%' "$temporary_directory/diverged.log"; then
	cat "$temporary_directory/diverged.log"
	echo "mutation threshold characterization: diverged base branch did not compare against merge-base" >&2
	exit 1
fi
echo "mutation threshold characterization: diverged base branch compared against merge-base"

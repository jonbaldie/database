package qualitygate_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestGoBuildInvocationsDisableVCSStamping(t *testing.T) {
	root := repositoryRoot(t)
	for _, violation := range findBuildVCSViolations(t, root, repoPinnedShellBuildLines) {
		t.Error(violation)
	}
}

func TestBuildVCSCheckerRejectsMissingFlagAndAcceptsValidForms(t *testing.T) {
	dir := t.TempDir()
	writeFixture := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFixture("sample_test.go", `package sample

import (
	"context"
	"os/exec"
)

func probe(ctx context.Context) {
	_ = exec.Command("go", "list", "./...")
	_ = exec.CommandContext(ctx, "go", "build", "./cmd/database")
	_ = exec.Command("go", "list", "-f", "-buildvcs=false", "./cmd/database")
	_ = exec.Command("go", "build", "-buildvcs=false", "-buildvcs=true", "./cmd/database")
	_ = exec.Command("go", "list", "-buildvcs", "false", "./cmd/database")
	_ = exec.Command("go", "list", "-buildvcs", "-f", "-buildvcs=false", "./cmd/database")
	_ = exec.Command("go", "list", "-modcacherw", "-f", "-buildvcs=false", "./cmd/database")
	_ = exec.Command("go", "list", "-buildvcs=false", "-modcacherw", "-buildvcs", "./cmd/database")
	_ = exec.Command("go", "-C", ".", "list", "./cmd/database")
	_ = exec.Command("go", "-C", ".", "--", "list", "./cmd/database")
	_ = exec.Command("go", "build", "-buildvcs=false", "./cmd/database")
	_ = exec.Command("go", "list", "-buildvcs", "-buildvcs=false", "./cmd/database")
	_ = exec.Command("go", "list", "-modcacherw", "-buildvcs=false", "./cmd/database")
	_ = exec.Command("go", "-C", ".", "list", "-buildvcs=false", "./cmd/database")
	_ = exec.Command("go", "-C", ".", "--", "list", "-buildvcs=false", "./cmd/database")
	_ = exec.CommandContext(ctx, "go", "list", "-buildvcs=false", "./...")
}
`)
	writeFixture(".worktrees/nested/ignored_test.go", `package ignored
import "os/exec"
func f() { _ = exec.Command("go", "build", "./cmd/database") }
`)
	writeFixture("Makefile", "build:\n\t$(GO) build -trimpath -buildvcs=false ./cmd/database\nextra:\n\t$(GO) list ./...\n\t+$(GO) list ./cmd/database\n\t@ +$(GO) list ./cmd/database\nprobe: ; +$(GO) list ./cmd/database\n")
	writeFixture("Dockerfile", "RUN go build \\\n    -trimpath -buildvcs=false ./cmd/database\n")
	writeFixture("dev.Dockerfile", "FROM scratch\n")
	writeFixture("scripts/good.sh", "#!/bin/sh\ngo build -trimpath -buildvcs=false ./cmd/database\n")
	writeFixture("scripts/unregistered.sh", "#!/bin/sh\ngo build ./cmd/database\n# example \\\ngo list ./cmd/database\n")
	writeFixture("scripts/ci/helper.py", "import asyncio, subprocess\nsubprocess.check_output([\n    \"go\",\n    \"list\",\n    \"-buildvcs=false\",\n    \"./...\",\n])\nasyncio.create_subprocess_exec(\"go\", \"list\", \"-buildvcs=false\", \"./cmd/database\")\nsubprocess.check_output([\"go\", \"list\", \"-buildvcs\", \"-buildvcs=false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"list\", \"-modcacherw\", \"-buildvcs=false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"-C\", \".\", \"list\", \"-buildvcs=false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"-C\", \".\", \"--\", \"list\", \"-buildvcs=false\", \"./cmd/database\"])\n")
	writeFixture("scripts/ci/test_probe.py", "import asyncio, subprocess\nsubprocess.check_output([\n    \"go\",\n    \"list\",\n    \"./...\",\n])\nasyncio.create_subprocess_exec(\"go\", \"list\", \"./cmd/database\")\nsubprocess.check_output([\"go\", \"list\", \"-f\", \"-buildvcs=false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"build\", \"-buildvcs=false\", \"-buildvcs=true\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"list\", \"-buildvcs\", \"false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"list\", \"-buildvcs\", \"-f\", \"-buildvcs=false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"list\", \"-modcacherw\", \"-f\", \"-buildvcs=false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"list\", \"-buildvcs=false\", \"-modcacherw\", \"-buildvcs\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"-C\", \".\", \"list\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"-C\", \".\", \"--\", \"list\", \"./cmd/database\"])\n")

	fixturePinned := map[string][]string{
		"Makefile":        {"$(GO) build -trimpath -buildvcs=false ./cmd/database"},
		"Dockerfile":      {"RUN go build -trimpath -buildvcs=false ./cmd/database"},
		"scripts/good.sh": {"go build -trimpath -buildvcs=false ./cmd/database"},
	}

	violations := findBuildVCSViolations(t, dir, fixturePinned)
	wantSubstrings := []string{
		"sample_test.go:9:",
		"sample_test.go:10:",
		"sample_test.go:11:",
		"sample_test.go:12:",
		"sample_test.go:13:",
		"sample_test.go:14:",
		"sample_test.go:15:",
		"sample_test.go:16:",
		"sample_test.go:17:",
		"sample_test.go:18:",
		"Makefile:4:",
		"Makefile:5:",
		"Makefile:6:",
		"Makefile:7:",
		"scripts/unregistered.sh:2:",
		"scripts/unregistered.sh:4:",
		"scripts/ci/test_probe.py:2:",
		"scripts/ci/test_probe.py:7:",
		"scripts/ci/test_probe.py:8:",
		"scripts/ci/test_probe.py:9:",
		"scripts/ci/test_probe.py:10:",
		"scripts/ci/test_probe.py:11:",
		"scripts/ci/test_probe.py:12:",
		"scripts/ci/test_probe.py:13:",
		"scripts/ci/test_probe.py:14:",
		"scripts/ci/test_probe.py:15:",
	}
	if len(violations) != len(wantSubstrings) {
		t.Fatalf("got %d violations (%v), want %d", len(violations), violations, len(wantSubstrings))
	}
	joined := strings.Join(violations, "\n")
	for _, want := range wantSubstrings {
		if !strings.Contains(joined, want) {
			t.Errorf("violations missing %q:\n%s", want, joined)
		}
	}
}

var repoPinnedShellBuildLines = map[string][]string{
	"Makefile": {
		"MESSGO_PATHS = $(shell $(GO) list -buildvcs=false -f '{{.Dir}}' ./... | tr '\\n' ',' | sed 's/,$$//')",
		"$(GO) build -trimpath -buildvcs=false -ldflags '$(LDFLAGS)' -o bin/database ./cmd/database",
	},
	"Dockerfile": {
		`RUN install -d -m 1777 /rootfs/tmp && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -buildvcs=false -ldflags="-s -w -X github.com/jonbaldie/database/internal/buildinfo.ProductVersion=${VERSION} -X github.com/jonbaldie/database/internal/buildinfo.BuildIdentity=${BUILD_IDENTITY}" -o /rootfs/database ./cmd/database && touch -d "@${SOURCE_DATE_EPOCH}" /rootfs/tmp /rootfs/database`,
	},
	"scripts/build-release.sh": {
		`CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" "$GO" build -trimpath -buildvcs=false -ldflags "$LDFLAGS" -o "$artifact" -- "$ROOT/cmd/database"`,
	},
	"scripts/performance.sh": {
		`go build -trimpath -buildvcs=false -o "$ROOT/bin/database" ./cmd/database`,
	},
}

func findBuildVCSViolations(t *testing.T, root string, pinnedShell map[string][]string) []string {
	t.Helper()
	var violations []string
	violations = append(violations, findGoExecBuildVCSViolations(t, root)...)
	violations = append(violations, findPythonBuildVCSViolations(t, root)...)
	violations = append(violations, findPinnedShellBuildVCSViolations(t, root, pinnedShell)...)
	return violations
}

var goBoolFlags = map[string]bool{
	"-a": true, "-asan": true, "-compiled": true, "-cover": true, "-deps": true,
	"-e": true, "-export": true, "-find": true, "-i": true, "-json": true,
	"-linkshared": true, "-m": true, "-modcacherw": true, "-msan": true,
	"-n": true, "-race": true, "-retracted": true, "-test": true,
	"-trimpath": true, "-u": true, "-v": true, "-versions": true,
	"-work": true, "-x": true,
}

func goBuildOrListArgs(args []string) ([]string, bool) {
	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "-C" || arg == "--C" {
			i += 2
			continue
		}
		if strings.HasPrefix(arg, "-C=") || strings.HasPrefix(arg, "--C=") {
			i++
			continue
		}
		break
	}
	if i < len(args) && args[i] == "--" {
		i++
	}
	if i >= len(args) {
		return nil, false
	}
	if args[i] != "build" && args[i] != "list" {
		return nil, false
	}
	return args[i+1:], true
}

func argsDisableBuildVCS(args []string) bool {
	disabled := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || !strings.HasPrefix(arg, "-") || arg == "-" {
			break
		}
		if strings.HasPrefix(arg, "--") {
			arg = arg[1:]
		}
		if strings.HasPrefix(arg, "-buildvcs=") {
			disabled = arg == "-buildvcs=false"
			continue
		}
		if arg == "-buildvcs" {
			disabled = false
			continue
		}
		if strings.Contains(arg, "=") || goBoolFlags[arg] {
			continue
		}
		i++
	}
	return disabled
}

func findGoExecBuildVCSViolations(t *testing.T, root string) []string {
	t.Helper()
	var violations []string
	fileSet := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			name := entry.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "bin" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".go" {
			return nil
		}
		file, parseErr := parser.ParseFile(fileSet, path, nil, 0)
		if parseErr != nil {
			return parseErr
		}
		rel, _ := filepath.Rel(root, path)
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			goArgs, matched := execGoCommandArgs(call)
			if !matched {
				return true
			}
			flagArgs, isBuildOrList := goBuildOrListArgs(exprArgsToStrings(goArgs))
			if !isBuildOrList {
				return true
			}
			if !argsDisableBuildVCS(flagArgs) {
				pos := fileSet.Position(call.Pos())
				violations = append(violations, rel+":"+strconv.Itoa(pos.Line)+`: exec.Command/CommandContext("go", "build"/"list", ...) must pass "-buildvcs=false" so git worktree runs succeed`)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk Go sources: %v", err)
	}
	return violations
}

func execGoCommandArgs(call *ast.CallExpr) ([]ast.Expr, bool) {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || selector.Sel == nil {
		return nil, false
	}
	ident, ok := selector.X.(*ast.Ident)
	if !ok || ident.Name != "exec" {
		return nil, false
	}
	cmdOffset := 0
	switch selector.Sel.Name {
	case "Command":
		cmdOffset = 0
	case "CommandContext":
		cmdOffset = 1
	default:
		return nil, false
	}
	if len(call.Args) < cmdOffset+2 {
		return nil, false
	}
	if stringLiteralValue(call.Args[cmdOffset]) != "go" {
		return nil, false
	}
	return call.Args[cmdOffset+1:], true
}

func exprArgsToStrings(args []ast.Expr) []string {
	out := make([]string, len(args))
	for i, arg := range args {
		if value := stringLiteralValue(arg); value != "" {
			out[i] = value
		} else {
			out[i] = "<expr>"
		}
	}
	return out
}

func stringLiteralValue(expr ast.Expr) string {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return ""
	}
	value, err := strconv.Unquote(lit.Value)
	if err != nil {
		return ""
	}
	return value
}

type pythonGoInvocation struct {
	File string   `json:"file"`
	Line int      `json:"line"`
	Args []string `json:"args"`
}

func findPythonBuildVCSViolations(t *testing.T, root string) []string {
	t.Helper()
	var pyFiles []string
	for _, dir := range []string{filepath.Join(root, "scripts"), filepath.Join(root, "scripts", "ci")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() && filepath.Ext(entry.Name()) == ".py" {
				pyFiles = append(pyFiles, filepath.Join(dir, entry.Name()))
			}
		}
	}
	if len(pyFiles) == 0 {
		return nil
	}
	script := `
import ast, json, os, sys
out = []
def collect(rel, lineno, elts):
    if len(elts) >= 2 and isinstance(elts[0], ast.Constant) and elts[0].value == "go":
        rest = [e.value if isinstance(e, ast.Constant) and isinstance(e.value, str) else "<expr>" for e in elts[1:]]
        out.append({"file": rel, "line": lineno, "args": rest})
root = sys.argv[1]
for path in sys.argv[2:]:
    rel = os.path.relpath(path, root)
    with open(path, encoding="utf-8") as f:
        tree = ast.parse(f.read(), filename=path)
    for node in ast.walk(tree):
        if isinstance(node, (ast.List, ast.Tuple)):
            collect(rel, node.lineno, node.elts)
        elif isinstance(node, ast.Call):
            collect(rel, node.lineno, node.args)
print(json.dumps(out))
`
	args := append([]string{"-c", script, root}, pyFiles...)
	output, err := exec.Command("python3", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("inspect python scripts: %v\n%s", err, output)
	}
	var invocations []pythonGoInvocation
	if err := json.Unmarshal(output, &invocations); err != nil {
		t.Fatalf("decode python invocations: %v\n%s", err, output)
	}
	var violations []string
	for _, inv := range invocations {
		flagArgs, matched := goBuildOrListArgs(inv.Args)
		if !matched {
			continue
		}
		if !argsDisableBuildVCS(flagArgs) {
			violations = append(violations, inv.File+":"+strconv.Itoa(inv.Line)+`: python go build/list invocation must pass "-buildvcs=false" so git worktree runs succeed`)
		}
	}
	return violations
}

var shellGoBuildOrListPattern = regexp.MustCompile(`(?:^|[\s;&|(` + "`" + `"'@])(?:go|\$\(GO\)|\$\{GO\}|\$GO)["']?\s+(?:[^\n]*[\s"'])?(?:build|list)\b`)

func findPinnedShellBuildVCSViolations(t *testing.T, root string, pinned map[string][]string) []string {
	t.Helper()
	var candidates []string
	for _, name := range []string{"Makefile", "Dockerfile", "dev.Dockerfile"} {
		full := filepath.Join(root, name)
		if _, err := os.Stat(full); err == nil {
			candidates = append(candidates, full)
		}
	}
	scriptsDir := filepath.Join(root, "scripts")
	if entries, err := os.ReadDir(scriptsDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() && filepath.Ext(entry.Name()) == ".sh" {
				candidates = append(candidates, filepath.Join(scriptsDir, entry.Name()))
			}
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("read %s: %v", scriptsDir, err)
	}

	var violations []string
	for _, path := range candidates {
		rel, _ := filepath.Rel(root, path)
		isMakefile := filepath.Base(path) == "Makefile"
		expectedCounts := make(map[string]int)
		for _, line := range pinned[rel] {
			expectedCounts[collapseSpaces(line)]++
		}
		for _, logical := range logicalLines(readFile(t, path), isMakefile) {
			trimmed := strings.TrimSpace(logical.text)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			matched := shellGoBuildOrListPattern.MatchString(trimmed)
			if !matched && isMakefile {
				matched = makeLineMatchesGoBuildOrList(trimmed)
			}
			if !matched {
				continue
			}
			normalized := collapseSpaces(trimmed)
			if expectedCounts[normalized] > 0 {
				expectedCounts[normalized]--
				continue
			}
			violations = append(violations, rel+":"+strconv.Itoa(logical.startLine)+": unpinned go build/list command; pass -buildvcs=false and register the exact line in test/qualitygate/buildvcs_test.go")
		}
		for line, remaining := range expectedCounts {
			if remaining > 0 {
				violations = append(violations, rel+": missing pinned -buildvcs=false command: "+line)
			}
		}
	}
	return violations
}

type logicalLine struct {
	startLine int
	text      string
}

func logicalLines(content string, continueComments bool) []logicalLine {
	raw := strings.Split(content, "\n")
	var result []logicalLine
	for i := 0; i < len(raw); i++ {
		start := i + 1
		if !continueComments && strings.HasPrefix(strings.TrimSpace(raw[i]), "#") {
			result = append(result, logicalLine{startLine: start, text: strings.TrimSpace(raw[i])})
			continue
		}
		var builder strings.Builder
		for {
			trimmed := strings.TrimRight(raw[i], " \t\r")
			if strings.HasSuffix(trimmed, `\`) && i+1 < len(raw) {
				builder.WriteString(strings.TrimSuffix(trimmed, `\`))
				builder.WriteByte(' ')
				i++
				continue
			}
			builder.WriteString(raw[i])
			break
		}
		result = append(result, logicalLine{startLine: start, text: strings.TrimSpace(builder.String())})
	}
	return result
}

func makeLineMatchesGoBuildOrList(line string) bool {
	if shellGoBuildOrListPattern.MatchString(strings.TrimLeft(line, "@-+ \t")) {
		return true
	}
	if _, after, ok := strings.Cut(line, ";"); ok {
		return shellGoBuildOrListPattern.MatchString(strings.TrimLeft(after, "@-+ \t"))
	}
	return false
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

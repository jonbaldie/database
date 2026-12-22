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
	"strconv"
	"strings"
	"testing"
)

func TestGoBuildInvocationsDisableVCSStamping(t *testing.T) {
	root := repositoryRoot(t)
	for _, violation := range findBuildVCSViolations(t, root) {
		t.Error(violation)
	}
}

func TestBuildVCSCheckerRejectsMissingFlagAndAcceptsValidForms(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "scripts", "ci"), 0o755); err != nil {
		t.Fatal(err)
	}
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
	writeFixture("Makefile", "build:\n\t$(GO) build \\\n\t\t-buildvcs=false ./cmd/database\nshow:\n\t@echo '$(shell $(GO) list ./...)'\n")
	writeFixture("Dockerfile", "RUN go build \\\n    -trimpath -buildvcs=false ./cmd/database\n")
	writeFixture("dev.Dockerfile", "FROM scratch\n")
	writeFixture("scripts/bad.sh", "#!/bin/sh\ngo build ./cmd/database # -buildvcs=false\ngo list -buildvcs=false ./... && go build ./cmd/database\ngo build\npackages=\"$(go list ./...)\"\ngo list -buildvcs=false ./... & go build ./cmd/database\ngo build $(go list -buildvcs=false ./...)\ngo build `go list -buildvcs=false ./cmd/database`\ngo list -buildvcs=false ./... & go build>/dev/null\ngo list -f '$(go list -buildvcs=false {{.ImportPath}})' ./cmd/database\nif (( $# == 0 )); then go build ./cmd/database; fi\ngo list -f '-buildvcs=false' ./cmd/database\ngo build -buildvcs=false -buildvcs=true ./cmd/database\ngo list -buildvcs false ./cmd/database\ngo list -buildvcs -f '-buildvcs=false' ./cmd/database\ngo list >$(printf /dev/null) -f '-buildvcs=false' ./cmd/database\ngo list -modcacherw -f '-buildvcs=false' ./cmd/database\ngo list -f $(printf \"\") -buildvcs=false ./cmd/database\ngo list -buildvcs=false >$(printf /dev/null)< /dev/null -buildvcs=true ./cmd/database\ngo list -buildvcs=false $(printf \"\") -f $(printf fmt) -buildvcs=true ./cmd/database\ngo list -buildvcs=false >| /dev/null -buildvcs=true ./cmd/database\ngo list -buildvcs=false -modcacherw -buildvcs ./cmd/database\ngo list -buildvcs=false -f=$(printf \"fmt -buildvcs=true\") ./cmd/database\ngo list -buildvcs=false $(printf \"\")$(printf \"\") -buildvcs=true ./cmd/database\ngo list -buildvcs=false -f \"1\">|/dev/null -buildvcs=true ./cmd/database\ngo -C . list ./cmd/database\ngo -C . -- list ./cmd/database\ngo list -buildvcs=false -f=\\>$(printf \"fmt -buildvcs=true\") ./cmd/database\ngo list -buildvcs=false -f=\\>`printf \"fmt -buildvcs=true\"` ./cmd/database\n")
	writeFixture("scripts/good.sh", "#!/bin/sh\ngo build 2>&1 \\\n  -buildvcs=false ./cmd/database\npackages=\"$(go list -buildvcs=false ./...)\"\ngo list -buildvcs=false -f '{{.ImportPath}}' ./cmd/database\ngo list -buildvcs=false>/dev/null ./cmd/database\ngo list -buildvcs -buildvcs=false ./cmd/database\ngo list >$(printf /dev/null) -buildvcs=false ./cmd/database\ngo list -modcacherw -buildvcs=false ./cmd/database\ngo list >| /dev/null -buildvcs=false ./cmd/database\ngo -C . list -buildvcs=false ./cmd/database\ngo -C . -- list -buildvcs=false ./cmd/database\ngo list -buildvcs=false -f='__unquoted_subst__' ./cmd/database\n")
	writeFixture("scripts/ci/helper.py", "import asyncio, subprocess\nsubprocess.check_output([\n    \"go\",\n    \"list\",\n    \"-buildvcs=false\",\n    \"./...\",\n])\nasyncio.create_subprocess_exec(\"go\", \"list\", \"-buildvcs=false\", \"./cmd/database\")\nsubprocess.check_output([\"go\", \"list\", \"-buildvcs\", \"-buildvcs=false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"list\", \"-modcacherw\", \"-buildvcs=false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"-C\", \".\", \"list\", \"-buildvcs=false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"-C\", \".\", \"--\", \"list\", \"-buildvcs=false\", \"./cmd/database\"])\n")
	writeFixture("scripts/ci/test_probe.py", "import asyncio, subprocess\nsubprocess.check_output([\n    \"go\",\n    \"list\",\n    \"./...\",\n])\nasyncio.create_subprocess_exec(\"go\", \"list\", \"./cmd/database\")\nsubprocess.check_output([\"go\", \"list\", \"-f\", \"-buildvcs=false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"build\", \"-buildvcs=false\", \"-buildvcs=true\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"list\", \"-buildvcs\", \"false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"list\", \"-buildvcs\", \"-f\", \"-buildvcs=false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"list\", \"-modcacherw\", \"-f\", \"-buildvcs=false\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"list\", \"-buildvcs=false\", \"-modcacherw\", \"-buildvcs\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"-C\", \".\", \"list\", \"./cmd/database\"])\nsubprocess.check_output([\"go\", \"-C\", \".\", \"--\", \"list\", \"./cmd/database\"])\n")

	violations := findBuildVCSViolations(t, dir)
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
		"Makefile:5:",
		"scripts/bad.sh:2:",
		"scripts/bad.sh:3:",
		"scripts/bad.sh:4:",
		"scripts/bad.sh:5:",
		"scripts/bad.sh:6:",
		"scripts/bad.sh:7:",
		"scripts/bad.sh:8:",
		"scripts/bad.sh:9:",
		"scripts/bad.sh:10:",
		"scripts/bad.sh:11:",
		"scripts/bad.sh:12:",
		"scripts/bad.sh:13:",
		"scripts/bad.sh:14:",
		"scripts/bad.sh:15:",
		"scripts/bad.sh:16:",
		"scripts/bad.sh:17:",
		"scripts/bad.sh:18:",
		"scripts/bad.sh:19:",
		"scripts/bad.sh:20:",
		"scripts/bad.sh:21:",
		"scripts/bad.sh:22:",
		"scripts/bad.sh:23:",
		"scripts/bad.sh:24:",
		"scripts/bad.sh:25:",
		"scripts/bad.sh:26:",
		"scripts/bad.sh:27:",
		"scripts/bad.sh:28:",
		"scripts/bad.sh:29:",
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

func findBuildVCSViolations(t *testing.T, root string) []string {
	t.Helper()
	var violations []string
	violations = append(violations, findGoExecBuildVCSViolations(t, root)...)
	violations = append(violations, findPythonBuildVCSViolations(t, root)...)
	violations = append(violations, findShellBuildVCSViolations(t, root)...)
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
	sub := strings.TrimRight(args[i], ")")
	if sub != "build" && sub != "list" {
		return nil, false
	}
	return args[i+1:], true
}

func argsDisableBuildVCS(args []string) bool {
	disabled := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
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

func findShellBuildVCSViolations(t *testing.T, root string) []string {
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
		expandInSingleQuotes := filepath.Base(path) == "Makefile"
		for _, logical := range logicalLines(readFile(t, path)) {
			code := stripTrailingComment(logical.text)
			if code == "" {
				continue
			}
			for _, segment := range splitShellSegments(code, expandInSingleQuotes) {
				if shellSegmentMissingBuildVCS(segment, expandInSingleQuotes) {
					violations = append(violations, rel+":"+strconv.Itoa(logical.startLine)+": go build/list invocation must pass -buildvcs=false so git worktree runs succeed")
				}
			}
		}
	}
	return violations
}

type logicalLine struct {
	startLine int
	text      string
}

func logicalLines(content string) []logicalLine {
	raw := strings.Split(content, "\n")
	var result []logicalLine
	for i := 0; i < len(raw); i++ {
		start := i + 1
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

func stripTrailingComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '#' && !inSingle && !inDouble && isCommentStartBoundary(line, i) {
			return strings.TrimSpace(line[:i])
		}
	}
	return strings.TrimSpace(line)
}

func isCommentStartBoundary(line string, i int) bool {
	if i == 0 {
		return true
	}
	switch line[i-1] {
	case ' ', '\t', ';', '|', '&', '(':
		return true
	default:
		return false
	}
}

func splitShellSegments(line string, expandInSingleQuotes bool) []string {
	var segments []string
	var collect func(s string)
	collect = func(s string) {
		inSingle := false
		inDouble := false
		escaped := false
		start := 0
		for i := 0; i < len(s); i++ {
			ch := s[i]
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' && !inSingle {
				escaped = true
				continue
			}
			if ch == '\'' && !inDouble {
				inSingle = !inSingle
				continue
			}
			if ch == '"' && !inSingle {
				inDouble = !inDouble
				continue
			}
			if (!inSingle || expandInSingleQuotes) && ch == '$' && i+1 < len(s) && s[i+1] == '(' {
				if end := findMatchingParen(s, i+2); end > i+2 {
					collect(s[i+2 : end])
					i = end
					continue
				}
			}
			if !inSingle && ch == '`' {
				if end := findClosingBacktick(s, i+1); end > i+1 {
					collect(s[i+1 : end])
					i = end
					continue
				}
			}
			if inSingle || inDouble {
				continue
			}
			if isShellCommandSeparator(s, i) {
				if seg := strings.TrimSpace(s[start:i]); seg != "" {
					segments = append(segments, seg)
				}
				if (ch == '|' && i+1 < len(s) && s[i+1] == '|') || (ch == '&' && i+1 < len(s) && s[i+1] == '&') {
					i++
				}
				start = i + 1
			}
		}
		if seg := strings.TrimSpace(s[start:]); seg != "" {
			segments = append(segments, seg)
		}
	}
	collect(line)
	return segments
}

func findClosingBacktick(s string, start int) int {
	escaped := false
	for i := start; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '`' {
			return i
		}
	}
	return -1
}

func findMatchingParen(s string, start int) int {
	depth := 1
	inSingle := false
	inDouble := false
	escaped := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble {
			continue
		}
		if ch == '(' {
			depth++
		} else if ch == ')' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isShellCommandSeparator(s string, i int) bool {
	ch := s[i]
	if ch == ';' {
		return true
	}
	if ch == '|' {
		return !(i > 0 && s[i-1] == '>')
	}
	if ch != '&' {
		return false
	}
	if i > 0 && (s[i-1] == '>' || s[i-1] == '<') {
		return false
	}
	if i+1 < len(s) && s[i+1] == '>' {
		return false
	}
	return true
}

type shellWord struct {
	text             string
	hasUnquotedSubst bool
}

func shellSegmentMissingBuildVCS(segment string, expandInSingleQuotes bool) bool {
	words := shellCommandWords(segment, expandInSingleQuotes)
	texts := make([]string, len(words))
	for i, w := range words {
		texts[i] = w.text
	}
	for i := 0; i+1 < len(words); i++ {
		cmd := strings.TrimLeft(words[i].text, "@-(")
		if cmd != "go" && cmd != "$(GO)" && cmd != "$GO" {
			continue
		}
		flagTexts, matched := goBuildOrListArgs(texts[i+1:])
		if !matched {
			continue
		}
		flagOffset := len(words) - len(flagTexts)
		for _, w := range words[flagOffset:] {
			if w.hasUnquotedSubst {
				return true
			}
		}
		return !argsDisableBuildVCS(flagTexts)
	}
	return false
}

func shellCommandWords(s string, expandInSingleQuotes bool) []shellWord {
	var args []shellWord
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	hasToken := false
	wordQuoted := false
	wordHasUnquotedSubst := false
	skipNextWord := false
	flush := func() {
		if !hasToken {
			return
		}
		word := shellWord{text: cur.String(), hasUnquotedSubst: wordHasUnquotedSubst}
		cur.Reset()
		hasToken = false
		wordQuoted = false
		wordHasUnquotedSubst = false
		if skipNextWord {
			skipNextWord = false
			return
		}
		args = append(args, word)
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			cur.WriteByte(ch)
			hasToken = true
			wordQuoted = true
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			hasToken = true
			wordQuoted = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			hasToken = true
			wordQuoted = true
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			hasToken = true
			wordQuoted = true
			continue
		}
		if (!inSingle || expandInSingleQuotes) && ch == '$' && i+1 < len(s) && s[i+1] == '(' {
			if end := findMatchingParen(s, i+2); end > i+2 {
				if s[i+2:end] == "GO" {
					cur.WriteString("$(GO)")
				} else if !inDouble && !inSingle {
					wordHasUnquotedSubst = true
				}
				hasToken = true
				i = end
				continue
			}
		}
		if !inSingle && ch == '`' {
			if end := findClosingBacktick(s, i+1); end > i+1 {
				if !inDouble {
					wordHasUnquotedSubst = true
				}
				hasToken = true
				i = end
				continue
			}
		}
		if !inSingle && !inDouble && (ch == ' ' || ch == '\t') {
			flush()
			continue
		}
		if !inSingle && !inDouble && (ch == '>' || ch == '<') {
			if hasToken && !wordQuoted && !wordHasUnquotedSubst && isAllDigits(cur.String()) {
				cur.Reset()
				hasToken = false
				wordQuoted = false
			} else {
				flush()
			}
			i = consumeRedirection(s, i, &skipNextWord)
			continue
		}
		if !inSingle && !inDouble && ch == '&' && i+1 < len(s) && s[i+1] == '>' {
			flush()
			i = consumeRedirection(s, i+1, &skipNextWord)
			continue
		}
		cur.WriteByte(ch)
		hasToken = true
	}
	flush()
	return args
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func consumeRedirection(s string, opIndex int, skipNextWord *bool) int {
	i := opIndex
	if s[i] == '<' && i+2 < len(s) && s[i+1] == '<' && s[i+2] == '<' {
		i += 2
	} else if i+1 < len(s) && (s[i+1] == s[i] || s[i+1] == '&' || (s[i] == '>' && s[i+1] == '|') || (s[i] == '<' && s[i+1] == '>')) {
		i++
	}
	if i+1 >= len(s) {
		return i
	}
	if s[i+1] == ' ' || s[i+1] == '\t' {
		*skipNextWord = true
		return i
	}
	inSingle := false
	inDouble := false
	escaped := false
	for i+1 < len(s) {
		i++
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if !inSingle && ch == '$' && i+1 < len(s) && s[i+1] == '(' {
			if end := findMatchingParen(s, i+2); end > i+2 {
				i = end
				continue
			}
		}
		if !inSingle && ch == '`' {
			if end := findClosingBacktick(s, i+1); end > i+1 {
				i = end
				continue
			}
		}
		if !inSingle && !inDouble && (ch == ' ' || ch == '\t' || ch == '>' || ch == '<') {
			return i - 1
		}
	}
	return i
}

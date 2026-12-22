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
	writeFixture("Makefile", "build:\n\t$(GO) build \\\n\t\t-buildvcs=false -ldflags '$(LDFLAGS)' ./cmd/database\nshow:\n\t@echo '$(shell $(GO) list ./...)'\nprobe:\n\t$(GO) list -buildvcs=false $(EXTRA) -buildvcs=true ./cmd/database\nprobe_brace:\n\t$(GO) list -buildvcs=false ${EXTRA} -buildvcs=true ./cmd/database\n")
	writeFixture("Dockerfile", "RUN go build \\\n    -trimpath -buildvcs=false -ldflags=\"-X a=${VERSION}\" ./cmd/database\n")
	writeFixture("dev.Dockerfile", "FROM scratch\n")
	writeFixture("scripts/bad.sh", "#!/bin/sh\ngo build ./cmd/database # -buildvcs=false\ngo list -buildvcs=false ./... && go build ./cmd/database\ngo build\npackages=\"$(go list ./...)\"\ngo list -buildvcs=false ./... & go build ./cmd/database\ngo build $(go list -buildvcs=false ./...)\ngo build `go list -buildvcs=false ./cmd/database`\ngo list -buildvcs=false ./... & go build>/dev/null\ngo list -f '$(go list -buildvcs=false {{.ImportPath}})' ./cmd/database\nif (( $# == 0 )); then go build ./cmd/database; fi\ngo list -f '-buildvcs=false' ./cmd/database\ngo build -buildvcs=false -buildvcs=true ./cmd/database\ngo list -buildvcs false ./cmd/database\ngo list -buildvcs -f '-buildvcs=false' ./cmd/database\ngo list >$(printf /dev/null) -f '-buildvcs=false' ./cmd/database\ngo list -modcacherw -f '-buildvcs=false' ./cmd/database\ngo list -f $(printf \"\") -buildvcs=false ./cmd/database\ngo list -buildvcs=false >$(printf /dev/null)< /dev/null -buildvcs=true ./cmd/database\ngo list -buildvcs=false $(printf \"\") -f $(printf fmt) -buildvcs=true ./cmd/database\ngo list -buildvcs=false >| /dev/null -buildvcs=true ./cmd/database\ngo list -buildvcs=false -modcacherw -buildvcs ./cmd/database\ngo list -buildvcs=false -f=$(printf \"fmt -buildvcs=true\") ./cmd/database\ngo list -buildvcs=false $(printf \"\")$(printf \"\") -buildvcs=true ./cmd/database\ngo list -buildvcs=false -f \"1\">|/dev/null -buildvcs=true ./cmd/database\ngo -C . list ./cmd/database\ngo -C . -- list ./cmd/database\ngo list -buildvcs=false -f=\\>$(printf \"fmt -buildvcs=true\") ./cmd/database\ngo list -buildvcs=false -f=\\>`printf \"fmt -buildvcs=true\"` ./cmd/database\ngo list \"$(printf %s -f=)-buildvcs=false\" ./cmd/database\ngo list \"`printf %s -f=`-buildvcs=false\" ./cmd/database\ngo -C cmd/database -- list -buildvcs=false -f=\\>|go list ./cmd/database\ngo list -buildvcs=\"$(printf %s false)\" ./cmd/database\npkg=\"${PKG:-$(go list ./cmd/database)}\"\ngo list -buildvcs=false $EXTRA -buildvcs=true ./cmd/database\ngo list -buildvcs=false -f=\"${@}\" ./cmd/database\ngo list -buildvcs=false -f=\"${opts[@]}\" ./cmd/database\ngo list -buildvcs=false \"$1\" -buildvcs=true ./cmd/database\ngo list -buildvcs=false -f=\"${FMT:-$@}\" ./cmd/database\npkg=\"${PKG:-'$(go list ./cmd/database)'}\"\n")
	writeFixture("scripts/good.sh", "#!/bin/sh\ngo build 2>&1 \\\n  -buildvcs=false ./cmd/database\npackages=\"$(go list -buildvcs=false ./...)\"\ngo list -buildvcs=false -f '{{.ImportPath}}' ./cmd/database\ngo list -buildvcs=false>/dev/null ./cmd/database\ngo list -buildvcs -buildvcs=false ./cmd/database\ngo list >$(printf /dev/null) -buildvcs=false ./cmd/database\ngo list -modcacherw -buildvcs=false ./cmd/database\ngo list >| /dev/null -buildvcs=false ./cmd/database\ngo -C . list -buildvcs=false ./cmd/database\ngo -C . -- list -buildvcs=false ./cmd/database\ngo list -buildvcs=false -f='__unquoted_subst__' ./cmd/database\ngo list -buildvcs=false -f \"$(printf %s \"{{.Name}}\")\" ./cmd/database\ngo list -buildvcs=false -f=\"$(printf %s \"{{.Name}}\")\" ./cmd/database\ngo list -buildvcs=false -- \"$(printf %s ./cmd/database)\"\ngo list -buildvcs=false \"./cmd/${NAME}\"\ngo list -buildvcs=false ./cmd/$NAME\nname=$(basename \"$(\n    go list -buildvcs=false ./cmd/database\n)\")\n")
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
		"Makefile:7:",
		"Makefile:9:",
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
		"scripts/bad.sh:30:",
		"scripts/bad.sh:31:",
		"scripts/bad.sh:32:",
		"scripts/bad.sh:33:",
		"scripts/bad.sh:34:",
		"scripts/bad.sh:35:",
		"scripts/bad.sh:36:",
		"scripts/bad.sh:37:",
		"scripts/bad.sh:38:",
		"scripts/bad.sh:39:",
		"scripts/bad.sh:40:",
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
	words := make([]shellWord, len(args))
	for i, arg := range args {
		words[i] = shellWord{text: arg}
	}
	return shellWordsDisableBuildVCS(words)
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
		isMakefile := filepath.Base(path) == "Makefile"
		for _, logical := range logicalLines(readFile(t, path)) {
			for _, cmd := range lexShellCommands(logical.text, isMakefile) {
				if shellCommandMissingBuildVCS(cmd) {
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

type shellWord struct {
	text                     string
	quotedDynamic            bool
	mayExpandToMultipleWords bool
	firstDynamicPos          int
}

func shellCommandMissingBuildVCS(words []shellWord) bool {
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
		return !shellWordsDisableBuildVCS(words[flagOffset:])
	}
	return false
}

func isQuotedDynamicFlagValue(w shellWord) bool {
	if !w.quotedDynamic || w.mayExpandToMultipleWords || w.firstDynamicPos <= 0 {
		return false
	}
	eq := strings.IndexByte(w.text, '=')
	if eq <= 0 || w.firstDynamicPos <= eq {
		return false
	}
	name := w.text[:eq]
	if !strings.HasPrefix(name, "-") || name == "-" {
		return false
	}
	if strings.HasPrefix(name, "--") {
		name = name[1:]
	}
	return name != "-buildvcs"
}

func shellWordsDisableBuildVCS(words []shellWord) bool {
	disabled := false
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w.firstDynamicPos > 0 && !strings.HasPrefix(w.text, "-") {
			break
		}
		if w.mayExpandToMultipleWords {
			return false
		}
		if w.quotedDynamic {
			if isQuotedDynamicFlagValue(w) {
				continue
			}
			return false
		}
		arg := w.text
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
		if i+1 < len(words) && words[i+1].mayExpandToMultipleWords {
			return false
		}
		i++
	}
	return disabled
}

type shellLexer struct {
	s                  string
	isMakefile         bool
	ignoreSingleQuotes bool
	i                  int
	commands           [][]shellWord
	current            []shellWord
	cur                strings.Builder
	hasToken           bool
	wordQuoted         bool
	wordQuotedDyn      bool
	wordMultiWordDyn   bool
	wordFirstDynPos    int
	skipNext           bool
}

func lexShellCommands(line string, isMakefile bool) [][]shellWord {
	return lexShellCommandsMode(line, isMakefile, false)
}

func lexShellCommandsMode(line string, isMakefile, ignoreSingleQuotes bool) [][]shellWord {
	l := &shellLexer{
		s:                  line,
		isMakefile:         isMakefile,
		ignoreSingleQuotes: ignoreSingleQuotes,
		wordFirstDynPos:    -1,
	}
	l.scan(false)
	return l.commands
}

func (l *shellLexer) markDynamic(singleWord bool) {
	if l.wordFirstDynPos < 0 {
		l.wordFirstDynPos = l.cur.Len()
	}
	l.hasToken = true
	if singleWord {
		l.wordQuotedDyn = true
	} else {
		l.wordMultiWordDyn = true
	}
}

func (l *shellLexer) flushWord() {
	if !l.hasToken {
		return
	}
	w := shellWord{
		text:                     l.cur.String(),
		quotedDynamic:            l.wordQuotedDyn,
		mayExpandToMultipleWords: l.wordMultiWordDyn,
		firstDynamicPos:          l.wordFirstDynPos,
	}
	l.cur.Reset()
	l.hasToken = false
	l.wordQuoted = false
	l.wordQuotedDyn = false
	l.wordMultiWordDyn = false
	l.wordFirstDynPos = -1
	if l.skipNext {
		l.skipNext = false
		return
	}
	l.current = append(l.current, w)
}

func (l *shellLexer) flushCommand() {
	l.flushWord()
	l.skipNext = false
	if len(l.current) > 0 {
		l.commands = append(l.commands, l.current)
		l.current = nil
	}
}

func (l *shellLexer) scan(stopAtCloseParen bool) {
	inSingle := false
	inDouble := false
	parenDepth := 0
	for ; l.i < len(l.s); l.i++ {
		ch := l.s[l.i]
		if ch == '\\' && !inSingle {
			if l.i+1 < len(l.s) {
				l.i++
				l.cur.WriteByte(l.s[l.i])
			}
			l.hasToken = true
			l.wordQuoted = true
			continue
		}
		if ch == '\'' && !inDouble && !l.ignoreSingleQuotes {
			inSingle = !inSingle
			l.hasToken = true
			l.wordQuoted = true
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			l.hasToken = true
			l.wordQuoted = true
			continue
		}
		if (!inSingle || l.isMakefile) && ch == '$' && l.i+1 < len(l.s) && l.s[l.i+1] == '(' {
			l.consumeDollarParen(inSingle || inDouble)
			continue
		}
		if (!inSingle || l.isMakefile) && ch == '$' && l.i+1 < len(l.s) && l.s[l.i+1] == '{' {
			l.consumeDollarBrace(inSingle || inDouble)
			continue
		}
		if !inSingle && ch == '$' && l.i+1 < len(l.s) && isShellVarStart(l.s[l.i+1]) {
			l.consumeDollarVar(inDouble)
			continue
		}
		if !inSingle && ch == '`' {
			l.consumeBacktick(inDouble)
			continue
		}
		if inSingle || inDouble {
			l.cur.WriteByte(ch)
			l.hasToken = true
			continue
		}
		if stopAtCloseParen {
			if ch == '(' {
				parenDepth++
			} else if ch == ')' {
				if parenDepth == 0 {
					l.flushCommand()
					return
				}
				parenDepth--
			}
		}
		if ch == '#' && !l.hasToken {
			break
		}
		if ch == ' ' || ch == '\t' {
			l.flushWord()
			continue
		}
		if ch == ';' || ch == '|' || (ch == '&' && !(l.i+1 < len(l.s) && l.s[l.i+1] == '>')) {
			l.flushCommand()
			if (ch == '|' && l.i+1 < len(l.s) && l.s[l.i+1] == '|') || (ch == '&' && l.i+1 < len(l.s) && l.s[l.i+1] == '&') {
				l.i++
			}
			continue
		}
		if ch == '>' || ch == '<' || (ch == '&' && l.i+1 < len(l.s) && l.s[l.i+1] == '>') {
			if ch != '&' && l.hasToken && !l.wordQuoted && !l.wordQuotedDyn && !l.wordMultiWordDyn && isAllDigits(l.cur.String()) {
				l.cur.Reset()
				l.hasToken = false
			} else {
				l.flushWord()
			}
			l.consumeRedirectionOp(ch == '&')
			continue
		}
		l.cur.WriteByte(ch)
		l.hasToken = true
	}
	if l.i > len(l.s) {
		l.i = len(l.s)
	}
	l.flushCommand()
}

func (l *shellLexer) consumeDollarParen(quoted bool) {
	start := l.i + 2
	sub := &shellLexer{s: l.s, isMakefile: l.isMakefile, i: start, wordFirstDynPos: -1}
	sub.scan(true)
	end := min(sub.i, len(l.s))
	inner := l.s[start:end]
	l.i = end
	if l.isMakefile && isSimpleMakeVar(inner) {
		if inner == "GO" {
			l.cur.WriteString("$(GO)")
			l.hasToken = true
			return
		}
		l.markDynamic(quoted)
		return
	}
	l.commands = append(l.commands, sub.commands...)
	l.markDynamic(quoted)
}

func (l *shellLexer) consumeDollarBrace(quoted bool) {
	start := l.i + 2
	depth := 1
	end := start
	for end < len(l.s) && depth > 0 {
		if l.s[end] == '{' {
			depth++
		} else if l.s[end] == '}' {
			depth--
			if depth == 0 {
				break
			}
		}
		end++
	}
	inner := l.s[start:end]
	l.i = end
	if inner == "GO" {
		l.cur.WriteString("$(GO)")
		l.hasToken = true
		return
	}
	if l.isMakefile && !isSimpleMakeVar(inner) {
		l.commands = append(l.commands, lexShellCommandsMode(inner, true, quoted)...)
	} else if !l.isMakefile && (strings.Contains(inner, "$(") || strings.Contains(inner, "`")) {
		l.commands = append(l.commands, lexShellCommandsMode(inner, false, quoted)...)
	}
	if isMultiWordBraceExpansion(inner) {
		l.markDynamic(false)
		return
	}
	l.markDynamic(quoted)
}

func isIdentChar(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
}

func isMultiWordBraceExpansion(inner string) bool {
	if inner == "@" || strings.Contains(inner, "[@]") || strings.Contains(inner, "$@") || strings.Contains(inner, "${@") {
		return true
	}
	if len(inner) > 1 && inner[0] == '@' {
		return !isIdentChar(inner[1])
	}
	return false
}

func isShellVarStart(c byte) bool {
	return isIdentChar(c) || c == '@' || c == '*' || c == '?' || c == '!' || c == '#' || c == '-' || c == '$'
}

func (l *shellLexer) consumeDollarVar(quoted bool) {
	next := l.s[l.i+1]
	if (next >= '0' && next <= '9') || next == '@' || next == '*' || next == '?' || next == '!' || next == '#' || next == '-' || next == '$' {
		l.i++
		l.markDynamic(quoted && next != '@')
		return
	}
	start := l.i + 1
	end := start
	for end < len(l.s) && isIdentChar(l.s[end]) {
		end++
	}
	name := l.s[start:end]
	l.i = end - 1
	if name == "GO" {
		l.cur.WriteString("$GO")
		l.hasToken = true
		return
	}
	l.markDynamic(quoted)
}

func isSimpleMakeVar(inner string) bool {
	if inner == "" {
		return false
	}
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if !isIdentChar(c) && c != '-' {
			return false
		}
	}
	return true
}

func (l *shellLexer) consumeBacktick(quoted bool) {
	start := l.i + 1
	end := start
	escaped := false
	for end < len(l.s) {
		if escaped {
			escaped = false
			end++
			continue
		}
		if l.s[end] == '\\' {
			escaped = true
			end++
			continue
		}
		if l.s[end] == '`' {
			break
		}
		end++
	}
	inner := l.s[start:end]
	l.commands = append(l.commands, lexShellCommands(inner, l.isMakefile)...)
	l.i = end
	l.markDynamic(quoted)
}

func (l *shellLexer) consumeRedirectionOp(leadingAmp bool) {
	if leadingAmp {
		l.i++
	}
	op := l.s[l.i]
	if op == '<' && l.i+2 < len(l.s) && l.s[l.i+1] == '<' && l.s[l.i+2] == '<' {
		l.i += 2
	} else if l.i+1 < len(l.s) && (l.s[l.i+1] == op || l.s[l.i+1] == '&' || (op == '>' && l.s[l.i+1] == '|') || (op == '<' && l.s[l.i+1] == '>')) {
		l.i++
	}
	l.skipNext = true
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

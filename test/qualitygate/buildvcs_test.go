package qualitygate_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestGoBuildInvocationsDisableVCSStamping(t *testing.T) {
	root := repositoryRoot(t)
	checkGoExecBuilds(t, root)
	checkShellAndMakefileBuilds(t, root)
}

func checkGoExecBuilds(t *testing.T, root string) {
	t.Helper()
	fileSet := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			name := entry.Name()
			if name == ".git" || name == "bin" || name == "testdata" {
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
			if !isExecCommandGoBuild(call) {
				return true
			}
			if !callHasStringArg(call.Args[2:], "-buildvcs=false") {
				pos := fileSet.Position(call.Pos())
				t.Errorf("%s:%d: exec.Command(\"go\", \"build\", ...) must include \"-buildvcs=false\" so git worktree builds succeed", rel, pos.Line)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk Go sources: %v", err)
	}
}

func isExecCommandGoBuild(call *ast.CallExpr) bool {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || selector.Sel == nil || selector.Sel.Name != "Command" {
		return false
	}
	ident, ok := selector.X.(*ast.Ident)
	if !ok || ident.Name != "exec" {
		return false
	}
	if len(call.Args) < 2 {
		return false
	}
	return stringLiteralValue(call.Args[0]) == "go" && stringLiteralValue(call.Args[1]) == "build"
}

func callHasStringArg(args []ast.Expr, want string) bool {
	for _, arg := range args {
		if stringLiteralValue(arg) == want {
			return true
		}
	}
	return false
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

func checkShellAndMakefileBuilds(t *testing.T, root string) {
	t.Helper()
	candidates := []string{filepath.Join(root, "Makefile")}
	for _, dir := range []string{filepath.Join(root, "scripts"), filepath.Join(root, "scripts", "ci")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, entry := range entries {
			ext := filepath.Ext(entry.Name())
			if !entry.IsDir() && (ext == ".sh" || ext == ".py") && !strings.HasPrefix(entry.Name(), "test_") {
				candidates = append(candidates, filepath.Join(dir, entry.Name()))
			}
		}
	}
	for _, path := range candidates {
		rel, _ := filepath.Rel(root, path)
		lines := strings.Split(readFile(t, path), "\n")
		for index, rawLine := range lines {
			line := strings.TrimSpace(rawLine)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if !lineInvokesGoBuildOrList(line) {
				continue
			}
			if !strings.Contains(line, "-buildvcs=false") {
				t.Errorf("%s:%d: go build/list invocation must pass -buildvcs=false so git worktree runs succeed", rel, index+1)
			}
		}
	}
}

func lineInvokesGoBuildOrList(line string) bool {
	for _, pattern := range []string{
		"go build ", "$(GO) build ", `"$GO" build `, "$GO build ",
		"go list ", "$(GO) list ", `"$GO" list `, "$GO list ",
		`"go", "build"`, `"go", "list"`,
	} {
		if strings.Contains(line, pattern) {
			return true
		}
	}
	return false
}

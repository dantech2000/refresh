// Package conventions checks the rules of this repo that no linter and no
// compiler holds. Each test reads the source of the product code.
package conventions

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// root is the repo, seen from this package.
const root = "../.."

// file is one parsed Go file of the product code.
type file struct {
	path string // relative to the repo
	dir  string
	test bool
	ast  *ast.File
}

// productCode parses every Go file under cmd and internal.
func productCode(t *testing.T) (*token.FileSet, []file) {
	t.Helper()
	fset := token.NewFileSet()
	var files []file
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			parsed, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			files = append(files, file{path: rel, dir: filepath.ToSlash(filepath.Dir(rel)), test: strings.HasSuffix(rel, "_test.go"), ast: parsed})
			return nil
		})
		if err != nil {
			t.Fatalf("reading %s: %v", top, err)
		}
	}
	return fset, files
}

// A package whose code starts a goroutine has a test that imports goleak:
// its TestMain fails the package when a test leaves a goroutine behind.
func TestGoroutinePackagesCheckForLeaks(t *testing.T) {
	fset, files := productCode(t)
	starts := map[string]token.Position{}
	checked := map[string]bool{}
	for _, f := range files {
		if f.test {
			if slices.ContainsFunc(f.ast.Imports, func(i *ast.ImportSpec) bool { return i.Path.Value == strconv.Quote("go.uber.org/goleak") }) {
				checked[f.dir] = true
			}
			continue
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			if _, seen := starts[f.dir]; seen {
				return false
			}
			switch n := n.(type) {
			case *ast.GoStmt:
				starts[f.dir] = fset.Position(n.Pos())
			case *ast.CallExpr:
				// The Go method of a sync.WaitGroup or of an errgroup.
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Go" {
					starts[f.dir] = fset.Position(n.Pos())
				}
			}
			return true
		})
	}
	for dir, at := range starts {
		if !checked[dir] {
			t.Errorf("%s starts a goroutine (%s:%d) and no test of the package imports goleak: add a TestMain with goleak.VerifyTestMain", dir, at.Filename, at.Line)
		}
	}
}

// A package is named for what it provides.
func TestPackageNames(t *testing.T) {
	_, files := productCode(t)
	banned := []string{"common", "types", "helpers", "helper", "util", "utils", "misc", "shared", "base"}
	for _, f := range files {
		if name := strings.TrimSuffix(f.ast.Name.Name, "_test"); slices.Contains(banned, name) {
			t.Errorf("%s: package %s says nothing about what it provides", f.path, name)
		}
	}
}

// An error is told apart with errors.Is and errors.As, never by its text:
// the text of an AWS or a Kubernetes error changes between versions.
func TestNoErrorTextMatching(t *testing.T) {
	fset, files := productCode(t)
	matchers := []string{"Contains", "HasPrefix", "HasSuffix", "EqualFold", "Index", "MatchString"}
	for _, f := range files {
		if f.test {
			continue
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			var operands []ast.Expr
			switch n := n.(type) {
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && slices.Contains(matchers, sel.Sel.Name) {
					operands = n.Args
				}
			case *ast.BinaryExpr:
				if n.Op == token.EQL || n.Op == token.NEQ {
					operands = []ast.Expr{n.X, n.Y}
				}
			case *ast.SwitchStmt:
				if n.Tag != nil {
					operands = []ast.Expr{n.Tag}
				}
			}
			if slices.ContainsFunc(operands, isErrorText) {
				at := fset.Position(n.Pos())
				t.Errorf("%s:%d matches the text of an error: use errors.Is, errors.As, or awsx.Classify", f.path, at.Line)
			}
			return true
		})
	}
}

// isErrorText reports whether e is a call of the Error method with no
// argument, such as err.Error().
func isErrorText(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Error"
}

// A lifecycle test waits for a goroutine with a handshake. A sleep makes
// the test slow when it is long and flaky when it is short.
func TestLifecycleTestsDoNotSleep(t *testing.T) {
	fset, files := productCode(t)
	lifecycle := []string{"internal/change", "internal/noderoll", "internal/tui"}
	for _, f := range files {
		if !f.test || !slices.ContainsFunc(lifecycle, func(dir string) bool { return f.dir == dir || strings.HasPrefix(f.dir, dir+"/") }) {
			continue
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, isIdent := sel.X.(*ast.Ident); isIdent && pkg.Name == "time" && sel.Sel.Name == "Sleep" {
				at := fset.Position(n.Pos())
				t.Errorf("%s:%d sleeps: wait for the goroutine with a channel or with the clock of the test", f.path, at.Line)
			}
			return true
		})
	}
}

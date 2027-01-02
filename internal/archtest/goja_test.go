//go:build !race

// Not under the race detector: each is one goroutine reading the source of the
// whole repository. CI runs them plain (scripts/ci/race-excluded-tests.sh).

package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// gojaImport is the JavaScript engine operator code runs in (code-js agents,
// code hooks).
const gojaImport = "github.com/dop251/goja"

// limitsInstaller is the function that caps a runtime's one-call allocators
// (internal/providers/codejs/limits.go). goja checks a run's time budget only
// between instructions, so one native call such as "x".repeat(n) can allocate
// GiBs before any budget fires; a runtime made without the caps lets operator
// code take down the shared process.
const limitsInstaller = "InstallLimits"

// TestGojaRuntimes_EveryRuntimeInstallsTheAllocationLimits holds that every
// function under internal/ or cmd/ that makes a goja runtime also installs the
// allocation limits on it, so a new runtime cannot forget them.
func TestGojaRuntimes_EveryRuntimeInstallsTheAllocationLimits(t *testing.T) {
	root := moduleRoot(t)
	pkgs := listForProcesses(t, root, inTreeModules(t, root))
	var sites int
	for _, p := range pkgs {
		if !underCoreTree(p.path) {
			continue
		}
		for _, f := range p.files {
			src, err := os.ReadFile(filepath.Join(p.dir, f))
			if err != nil {
				t.Fatal(err)
			}
			n, problems, err := gojaRuntimeSites(p.path+"/"+f, src)
			if err != nil {
				t.Fatalf("parse %s/%s: %v", p.path, f, err)
			}
			sites += n
			for _, pr := range problems {
				t.Error(pr)
			}
		}
	}
	// The code-js provider and the code hook runner each make one; a census
	// that finds none has stopped looking.
	if sites < 2 {
		t.Errorf("found %d goja runtimes; want at least the code-js provider's and the code hooks'", sites)
	}
}

// TestGojaRuntimes_ReportsARuntimeWithoutLimits shows the rule can fail.
func TestGojaRuntimes_ReportsARuntimeWithoutLimits(t *testing.T) {
	src := []byte(`package fixture

import js "github.com/dop251/goja"

func capped() { rt := js.New(); codejs.InstallLimits(rt) }

func bare() { _ = js.New() }

var lit = func() { _ = js.New() }
`)
	n, problems, err := gojaRuntimeSites("internal/fixture/f.go", src)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 || len(problems) != 2 {
		t.Fatalf("got %d sites, problems %v; want 3 sites and 2 problems", n, problems)
	}
	if !strings.Contains(problems[0], "bare") || !strings.Contains(problems[1], "outside a function") {
		t.Errorf("problems: %v", problems)
	}
}

// gojaRuntimeSites counts the goja.New calls in one file and reports each
// whose enclosing function declaration does not call InstallLimits. A call
// outside any function declaration (a package-level func literal) is
// reported: there is no function to check it against.
func gojaRuntimeSites(file string, src []byte) (int, []string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, src, 0)
	if err != nil {
		return 0, nil, err
	}
	name := ""
	for _, imp := range f.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == gojaImport {
			name = "goja"
			if imp.Name != nil {
				name = imp.Name.Name
			}
		}
	}
	if name == "" {
		return 0, nil, nil
	}
	isNew := func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return false
		}
		s, ok := c.Fun.(*ast.SelectorExpr)
		if !ok || s.Sel.Name != "New" {
			return false
		}
		x, ok := s.X.(*ast.Ident)
		return ok && x.Name == name
	}
	var sites int
	var problems []string
	inFunc := map[token.Pos]bool{}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		var news []token.Pos
		installs := false
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if isNew(n) {
				news = append(news, n.Pos())
				inFunc[n.Pos()] = true
			}
			if c, ok := n.(*ast.CallExpr); ok {
				switch fn := c.Fun.(type) {
				case *ast.Ident:
					installs = installs || fn.Name == limitsInstaller
				case *ast.SelectorExpr:
					installs = installs || fn.Sel.Name == limitsInstaller
				}
			}
			return true
		})
		sites += len(news)
		if len(news) > 0 && !installs {
			for _, p := range news {
				problems = append(problems, fmt.Sprintf("%s: %s makes a goja runtime without calling %s", fset.Position(p), fd.Name.Name, limitsInstaller))
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if isNew(n) && !inFunc[n.Pos()] {
			sites++
			problems = append(problems, fmt.Sprintf("%s: a goja runtime made outside a function declaration; make it in one that calls %s", fset.Position(n.Pos()), limitsInstaller))
		}
		return true
	})
	return sites, problems, nil
}

// gojaCompileSites are the only calls that may hand source text to goja's
// parser or compiler. codejs.CompileBody bounds what a body can do to them: one
// nested deep enough ends the process, and so did a short constant expression.
// The others compile a constant of the package's own.
var gojaCompileSites = map[string]int{
	"internal/providers/codejs/nesting.go": 2, // CompileBody: goja.Parse, goja.CompileAST
	"internal/providers/codejs/limits.go":  1,
	"internal/providers/codejs/sandbox.go": 2, // the two preludes, with numbers filled in
}

// gojaCompilers are goja's functions and methods that take source text, or an
// AST made from it.
var gojaCompilers = map[string]bool{
	"Parse": true, "ParseFile": true, "ParseFunction": true, "Compile": true, "MustCompile": true, "CompileAST": true,
	"RunString": true, "RunScript": true,
}

// TestGojaCompile_BodiesGoThroughCompileBody holds that no code under internal/
// or cmd/ compiles JavaScript past CompileBody.
func TestGojaCompile_BodiesGoThroughCompileBody(t *testing.T) {
	root := moduleRoot(t)
	found := map[string]int{}
	for _, p := range listForProcesses(t, root, inTreeModules(t, root)) {
		if !underCoreTree(p.path) {
			continue
		}
		for _, f := range p.files {
			src, err := os.ReadFile(filepath.Join(p.dir, f))
			if err != nil {
				t.Fatal(err)
			}
			file := p.path + "/" + f
			calls, err := gojaCompileCalls(file, src)
			if err != nil {
				t.Fatal(err)
			}
			if len(calls) == 0 {
				continue
			}
			found[file] = len(calls)
			if len(calls) != gojaCompileSites[file] {
				t.Errorf("%s hands JavaScript to goja %d times (%s), %d allowed; compile a body with codejs.CompileBody",
					file, len(calls), strings.Join(calls, ", "), gojaCompileSites[file])
			}
		}
	}
	for f := range gojaCompileSites {
		if found[f] == 0 {
			t.Errorf("%s no longer hands JavaScript to goja; remove it from the list", f)
		}
	}
}

// TestGojaCompile_ReportsACallPastCompileBody shows the rule can fail.
func TestGojaCompile_ReportsACallPastCompileBody(t *testing.T) {
	calls, err := gojaCompileCalls("f.go", []byte(`package fixture

import (
	"regexp"
	js "github.com/dop251/goja"
	"github.com/dop251/goja/parser"
)

var re = regexp.MustCompile("a")

func f(rt *js.Runtime) { js.Compile("", "", false); parser.ParseFile(nil, "", "", 0); rt.RunString(""); rt.RunProgram(nil) }
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls, " "); got != "js.Compile parser.ParseFile rt.RunString" {
		t.Errorf("calls = %q", got)
	}
}

// gojaCompileCalls names the calls in one file that hand JavaScript to goja. A
// file that does not import goja has none. A call through a package counts when
// the package is goja's; RunString and RunScript count on any value.
func gojaCompileCalls(file string, src []byte) ([]string, error) {
	f, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
	if err != nil {
		return nil, err
	}
	pkgs := map[string]bool{} // import name to whether it is goja's
	usesGoja := false
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		name := p[strings.LastIndex(p, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		pkgs[name] = p == gojaImport || strings.HasPrefix(p, gojaImport+"/")
		usesGoja = usesGoja || pkgs[name]
	}
	if !usesGoja {
		return nil, nil
	}
	var calls []string
	ast.Inspect(f, func(n ast.Node) bool {
		s, ok := n.(*ast.SelectorExpr)
		if !ok || !gojaCompilers[s.Sel.Name] {
			return true
		}
		x, _ := s.X.(*ast.Ident)
		if x == nil {
			calls = append(calls, "(…)."+s.Sel.Name)
		} else if goja, isPkg := pkgs[x.Name]; goja || !isPkg {
			calls = append(calls, x.Name+"."+s.Sel.Name)
		}
		return true
	})
	return calls, nil
}

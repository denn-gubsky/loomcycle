package dispatch_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// Every stream handler of the worker service opens its stream through
// openStream, which holds a grant's streams before their first frame to a
// bound; past it each handler has a bound of its own (attaches paced, idle
// Op streams, requests out, link calls), pinned by the tests in
// limits_test.go.
func TestStreamHandlers_EachOpensThroughTheStreamBound(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	bodies := map[string]*ast.BlockStmt{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || len(fd.Recv.List) != 1 {
				continue
			}
			if star, ok := fd.Recv.List[0].Type.(*ast.StarExpr); ok {
				if id, ok := star.X.(*ast.Ident); ok && id.Name == "Dispatcher" {
					bodies[fd.Name.Name] = fd.Body
				}
			}
		}
	}
	for _, sd := range workspacepb.WorkspaceService_ServiceDesc.Streams {
		body := bodies[sd.StreamName]
		if body == nil {
			t.Errorf("no (*Dispatcher).%s handler found", sd.StreamName)
			continue
		}
		calls := false
		ast.Inspect(body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "openStream" {
					calls = true
				}
			}
			return !calls
		})
		if !calls {
			t.Errorf("(*Dispatcher).%s does not open its stream through openStream", sd.StreamName)
		}
	}
	if len(workspacepb.WorkspaceService_ServiceDesc.Methods) != 0 {
		t.Errorf("the worker service has unary methods now; bound them and extend this census")
	}
}

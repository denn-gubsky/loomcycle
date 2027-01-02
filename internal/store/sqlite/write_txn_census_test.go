package sqlite

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// writeFirstHelpers are helpers that take a transaction and write before they
// read, so a BeginTx whose first use is one of them is a write-first transaction.
var writeFirstHelpers = map[string]bool{
	"deleteDraftTx":        true,
	"replaceRecoveryCodes": true,
	"supersedeResets":      true,
	"userCreateOwner":      true,
	"userCreate":           true,
}

// beginTxExempt are functions whose BeginTx may read first, with the reason.
var beginTxExempt = map[string]string{
	// The boot-time table rebuild runs on one pinned connection with foreign keys
	// off, before the store serves anything: no other writer can commit between
	// its reads and its writes.
	"rebuildTables": "boot-time rebuild on a pinned connection, before any other writer",
}

// TestWriteTxns_EveryReadThenWriteTransactionBeginsImmediate is the census for H-3
// (code review 2026-11-29): a database/sql BeginTx is a DEFERRED SQLite transaction,
// which fails with SQLITE_BUSY when it reads, another connection commits, and it then
// writes. So in this package a BeginTx transaction's first statement must write (an
// ExecContext, or a helper in writeFirstHelpers); a transaction that reads first
// opens with beginWrite or immediateTx.
func TestWriteTxns_EveryReadThenWriteTransactionBeginsImmediate(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var bad []string
	seen, writes := 0, 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			for _, v := range callVars(fn.Body, "beginWrite") {
				writes++
				if !defersRollback(fn.Body, v.Name) {
					bad = append(bad, fset.Position(v.Pos()).String()+" "+fn.Name.Name+": no deferred "+v.Name+".Rollback()")
				}
			}
			for _, v := range callVars(fn.Body, "BeginTx") {
				seen++
				if _, ok := beginTxExempt[fn.Name.Name]; ok {
					continue
				}
				if first := firstTxUse(fn.Body, v); first != "write" {
					bad = append(bad, fset.Position(v.Pos()).String()+" "+fn.Name.Name+": first use of "+v.Name+" is "+first)
				}
			}
		}
	}
	if seen == 0 {
		t.Fatal("the census found no BeginTx at all; it is not reading this package")
	}
	if writes == 0 {
		t.Fatal("the census found no beginWrite at all; it is not reading this package")
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Errorf("%s: a transaction that reads before it writes must open with beginWrite (BEGIN IMMEDIATE), "+
			"and a beginWrite must defer its Rollback so a panic cannot leave the database write-locked", b)
	}
}

// TestWriteTxns_TheSharedLayerOpensNoDeferredTransaction extends the census to
// sqlshared, whose callers read first as often as not and through helpers a walk
// of one function cannot see. So the rule there is stricter: on SQLite the layer
// opens no transaction itself and runs in the backend's immediateTx
// (sqlshared.SQLiteDB). The one Begin it holds is the Postgres pool's.
func TestWriteTxns_TheSharedLayerOpensNoDeferredTransaction(t *testing.T) {
	const dir = "../sqlshared"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	inTx := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "InTx":
					inTx++
				case "Begin", "BeginTx":
					if receiverType(fn) != "pgxDB" {
						t.Errorf("%s %s: %s opens a deferred transaction on SQLite; use DB.InTx",
							fset.Position(call.Pos()), fn.Name.Name, sel.Sel.Name)
					}
				}
				return true
			})
		}
	}
	if inTx == 0 {
		t.Fatal("the census found no InTx at all; it is not reading sqlshared")
	}
}

// receiverType is the name of fn's receiver type, or "".
func receiverType(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}
	typ := fn.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// defersRollback reports whether body defers a call of v.Rollback(), directly or
// inside a deferred closure.
func defersRollback(body *ast.BlockStmt, v string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		d, ok := n.(*ast.DeferStmt)
		if !ok {
			return true
		}
		ast.Inspect(d, func(m ast.Node) bool {
			if sel, ok := m.(*ast.SelectorExpr); ok && sel.Sel.Name == "Rollback" {
				if x, ok := sel.X.(*ast.Ident); ok && x.Name == v {
					found = true
				}
			}
			return true
		})
		return true
	})
	return found
}

// callVars is each identifier assigned the result of a .<method>(...) call.
func callVars(body *ast.BlockStmt, method string) []*ast.Ident {
	var out []*ast.Ident
	ast.Inspect(body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Rhs) != 1 || len(as.Lhs) == 0 {
			return true
		}
		call, ok := as.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == method {
			if id, ok := as.Lhs[0].(*ast.Ident); ok {
				out = append(out, id)
			}
		}
		return true
	})
	return out
}

// firstTxUse classifies the first call, after v is assigned, that uses v: "write"
// for v.ExecContext or a write-first helper, else what it is.
func firstTxUse(body *ast.BlockStmt, v *ast.Ident) string {
	var calls []*ast.CallExpr
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if ok && call.Pos() > v.Pos() {
			calls = append(calls, call)
		}
		return true
	})
	sort.Slice(calls, func(i, j int) bool { return calls[i].Pos() < calls[j].Pos() })
	for _, call := range calls {
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == v.Name {
				switch sel.Sel.Name {
				case "ExecContext":
					return "write"
				case "Rollback":
					continue // the deferred rollback, registered first
				}
				return v.Name + "." + sel.Sel.Name
			}
		}
		for _, arg := range call.Args {
			if id, ok := arg.(*ast.Ident); ok && id.Name == v.Name {
				name := "a helper"
				switch f := call.Fun.(type) {
				case *ast.Ident:
					name = f.Name
				case *ast.SelectorExpr:
					name = f.Sel.Name
				}
				if writeFirstHelpers[name] {
					return "write"
				}
				return name + "(…, " + v.Name + ", …)"
			}
		}
	}
	return "nothing"
}

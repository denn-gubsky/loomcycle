package builtin

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// promoterSetActive maps each RFC HP family's pointer write to the least
// number of production callers it has today, so the census below cannot pass
// by finding nothing (a moved file, a renamed method).
var promoterSetActive = map[string]int{
	"AgentDefSetActive":             2,
	"AgentDefSetActiveRetireOthers": 1,
	"SkillDefSetActive":             3,
	"HookDefSetActive":              2,
	"MCPServerDefSetActive":         2,
	"TeamDefSetActive":              4,
}

// promoterArgFromEnd is how far from the end of the argument list the
// promoter sits, for the writes where it is not the last argument:
// AgentDefSetActiveRetireOthers takes refuseOperatorAuthored after it.
var promoterArgFromEnd = map[string]int{
	"AgentDefSetActiveRetireOthers": 2,
}

// TestDefPromoterCensus_EverySetActiveCallerPassesTheDerivedPromoter (RFC HP
// §2): every production write of an agent, skill, hook, MCP server or team
// active pointer passes the promoter derived from its ctx —
// tools.AuthorDefPromoter, or TeamDef.promoter, which reads it. A caller that
// passed a literal (store.DefPromoter{}, a hand-built class) would record a
// holder the member guard trusts without it being who promoted, or leave the
// name "unknown" on a path nobody noticed. Store implementations and tests are
// out of scope: they are the writers and fixtures, not callers.
func TestDefPromoterCensus_EverySetActiveCallerPassesTheDerivedPromoter(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	fset := token.NewFileSet()
	found := map[string]int{}
	var bad, unguarded []string
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			slash := filepath.ToSlash(path)
			if d.IsDir() {
				if strings.HasSuffix(slash, "/internal/store") || strings.Contains(slash, "/internal/store/") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				writes := false
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					if _, guarded := promoterSetActive[sel.Sel.Name]; !guarded {
						return true
					}
					writes = true
					found[sel.Sel.Name]++
					back := promoterArgFromEnd[sel.Sel.Name]
					if back == 0 {
						back = 1
					}
					if len(call.Args) < back || !isDerivedPromoter(sel.Sel.Name, call.Args[len(call.Args)-back]) {
						bad = append(bad, fset.Position(call.Pos()).String()+" "+sel.Sel.Name)
					}
					return true
				})
				if writes && !callsFunc(fn.Body, "memberPromoteGuard") {
					unguarded = append(unguarded, fset.Position(fn.Pos()).String()+" "+fn.Name.Name)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Errorf("%s: the promoter is not derived from ctx (pass tools.AuthorDefPromoter(ctx))", b)
	}
	// RFC HP §3: a function that writes an active pointer asks the member
	// promote guard itself, so no promote path — a new op included — reaches
	// the write without it. The guard is a no-op off the member plane.
	sort.Strings(unguarded)
	for _, u := range unguarded {
		t.Errorf("%s writes an active pointer without calling memberPromoteGuard", u)
	}
	for name, least := range promoterSetActive {
		if found[name] < least {
			t.Errorf("found %d production callers of %s, want at least %d: has the census stopped seeing them?", found[name], name, least)
		}
	}
}

// isDerivedPromoter reports whether arg is the ctx-derived promoter: a call
// of tools.AuthorDefPromoter, or for a team the TeamDef.promoter method.
func isDerivedPromoter(method string, arg ast.Expr) bool {
	call, ok := arg.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "tools" && sel.Sel.Name == "AuthorDefPromoter" {
		return true
	}
	return method == "TeamDefSetActive" && sel.Sel.Name == "promoter"
}

// TestDefPromoterCensus_TheTeamPromoterReadsTheDerivedHolder: the team's
// promoter method is accepted by the census above only because it records
// the holder from tools.AuthorDefPromoter; this pins that it still does.
func TestDefPromoterCensus_TheTeamPromoterReadsTheDerivedHolder(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "teamdef.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var calls bool
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "promoter" || fn.Recv == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "AuthorDefPromoter" {
				calls = true
			}
			return true
		})
	}
	if !calls {
		t.Error("TeamDef.promoter no longer records the holder from tools.AuthorDefPromoter")
	}
}

// callsFunc reports whether body calls the package function or method name.
func callsFunc(body ast.Node, name string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return !found
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			found = found || fun.Name == name
		case *ast.SelectorExpr:
			found = found || fun.Sel.Name == name
		}
		return !found
	})
	return found
}

// nameFreeingOps are the ops that free a held name without writing a pointer
// (the next create then takes it), or that disable or restore the version the
// pointer names for the whole tenant, and the call each must make to ask the
// member promote guard (RFC HP §1).
var nameFreeingOps = []struct{ file, fn, guard string }{
	{"agentdef.go", "execRetire", "guardRetireOfActive"}, // retiring the active version clears the pointer
	{"agentdef_activation.go", "guardRetireOfActive", "memberPromoteGuard"},
	{"hookdef.go", "execDelete", "memberPromoteGuard"},
	{"teamdef.go", "execDelete", "memberPromoteGuard"},
	// These families keep the pointer on a retired version: retiring it
	// disables the name tenant-wide and restoring it brings it back.
	{"skilldef.go", "execRetire", "guardRetireOfActiveDef"},
	{"hookdef.go", "execRetire", "guardRetireOfActiveDef"},
	{"mcpserverdef.go", "execRetire", "guardRetireOfActiveDef"},
	{"teamdef.go", "execRetire", "guardRetireOfActiveDef"},
	{"def_holder.go", "guardRetireOfActiveDef", "memberPromoteGuard"},
}

// TestDefPromoterCensus_EveryNameFreeingOpAsksTheGuard: a delete, or a retire
// that clears the pointer, leaves the name held by nobody, so it must ask the
// same holder question as a promote, or it launders a colleague's name.
func TestDefPromoterCensus_EveryNameFreeingOpAsksTheGuard(t *testing.T) {
	for _, op := range nameFreeingOps {
		f, err := parser.ParseFile(token.NewFileSet(), op.file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		seen := false
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != op.fn {
				continue
			}
			seen = true
			if !callsFunc(fn.Body, op.guard) {
				t.Errorf("%s %s no longer calls %s", op.file, op.fn, op.guard)
			}
		}
		if !seen {
			t.Errorf("%s has no %s: follow the rename", op.file, op.fn)
		}
	}
}

//go:build !race

// Not under the race detector: each is one goroutine reading the source of the
// whole repository. CI runs them plain (scripts/ci/race-excluded-tests.sh).

package archtest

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

// builtinDir holds the definition tools the census below reads.
var builtinDir = filepath.Join("..", "tools", "builtin")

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
	"ScheduleDefSetActive":          4,
	"WebhookDefSetActive":           3,
	"A2AAgentDefSetActive":          2,
	"A2AServerCardDefSetActive":     2,
	"MemoryBackendDefSetActive":     2,
	"DocumentSourceDefSetActive":    2,
}

// operatorOnlyFamilies are the families no member can write, nor a run without
// an operator's grant, so their pointers record no promoter and ask no guard:
// the reason each may stay off the map above.
var operatorOnlyFamilies = map[string]string{
	"OutboundWebhookDef": "refused to every caller below the operator plane",
	"FontDef":            "refused to every caller below the operator plane",
	"DesignSystemDef":    "written by the operator plane, and by a run only for the designs its agent's design_def_scopes name, a grant an operator gives; never by a member",
}

// retiresWithoutAsking are the functions that retire a guarded family's
// version and ask nobody: the reason each may.
var retiresWithoutAsking = map[string]string{
	"retireRemovedConfigTeams": "the server retires teams its own yaml wrote and no longer has; no caller reaches it",
	"recordFanoutResult":       "the scheduler retires a schedule that has fired its max_fires; no caller reaches it",
	"retireIfSpent":            "the scheduler retires a schedule that has fired its max_fires; no caller reaches it",
}

// The census sees a store method by its name. One that moves a family's active
// pointer must be called <Family>DefSetActive..., and one that retires or
// deletes versions <Family>DefSetRetired..., <Family>DefRetire... or
// <Family>DefDelete... (AgentDefSetActiveRetireOthers and
// AgentDefRetireAllByName are such). A method named otherwise is not checked.
// The Snapshot* methods are the snapshot restore's own and are left out.
const setActiveInfix = "DefSetActive"

var retireInfixes = []string{"DefSetRetired", "DefRetire", "DefDelete"}

// guardedRetireMethods lists the store methods that retire or delete versions
// of a guarded family. A family with no pointer write at all (credentials,
// volumes, clients) has no active version to hold.
func guardedRetireMethods(t *testing.T) []string {
	return storeDefMethods(t, func(n string) bool {
		for _, infix := range retireInfixes {
			if fam, _, ok := strings.Cut(n, infix); ok {
				_, guarded := promoterSetActive[fam+setActiveInfix]
				return guarded
			}
		}
		return false
	})
}

// storeDefMethods lists the methods of the store interfaces whose name matches.
func storeDefMethods(t *testing.T, match func(string) bool) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "store", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			it, ok := n.(*ast.InterfaceType)
			if !ok {
				return true
			}
			for _, m := range it.Methods.List {
				for _, name := range m.Names {
					if match(name.Name) {
						out = append(out, name.Name)
					}
				}
			}
			return true
		})
	}
	sort.Strings(out)
	return out
}

// TestDefPromoterCensus_EveryFamilyOfTheStoreIsGuardedOrOperatorOnly takes the
// families from the store interface, not from a list: six families once had a
// pointer any member could move because the list above did not name them. A
// new *DefSetActive must be guarded, or be named operator-only with a reason.
func TestDefPromoterCensus_EveryFamilyOfTheStoreIsGuardedOrOperatorOnly(t *testing.T) {
	methods := storeDefMethods(t, func(n string) bool { return strings.Contains(n, setActiveInfix) })
	if len(methods) < len(promoterSetActive)+len(operatorOnlyFamilies) {
		t.Fatalf("the store interface shows %d *DefSetActive methods, fewer than are listed here: %v", len(methods), methods)
	}
	for _, m := range methods {
		_, guarded := promoterSetActive[m]
		_, exempt := operatorOnlyFamilies[strings.TrimSuffix(m, "SetActive")]
		if guarded == exempt {
			t.Errorf("%s: want it in exactly one of promoterSetActive and operatorOnlyFamilies (guarded=%v, operator-only=%v)", m, guarded, exempt)
		}
	}
}

// TestDefPromoterCensus_EveryRetireOfAGuardedFamilyAsksTheGuard: every
// production function that retires or deletes versions of a guarded family
// asks whose version it is, since retiring the active one switches the name
// off for the tenant.
func TestDefPromoterCensus_EveryRetireOfAGuardedFamilyAsksTheGuard(t *testing.T) {
	retires := map[string]bool{}
	for _, m := range guardedRetireMethods(t) {
		retires[m] = false
	}
	for _, m := range []string{"AgentDefRetireAllByName", "HookDefDelete", "TeamDefDelete"} {
		if _, ok := retires[m]; !ok {
			t.Errorf("the census no longer finds %s in the store interface", m)
		}
	}
	exemptSeen := map[string]bool{}
	eachProductionFunc(t, func(file string, fn *ast.FuncDecl) {
		for m := range retires {
			if !callsFunc(fn.Body, m) {
				continue
			}
			retires[m] = true
			if _, exempt := retiresWithoutAsking[fn.Name.Name]; exempt {
				exemptSeen[fn.Name.Name] = true
				continue
			}
			if !callsFunc(fn.Body, "guardRetireOfActive") && !callsFunc(fn.Body, "guardRetireOfActiveDef") && !callsFunc(fn.Body, "memberPromoteGuard") {
				t.Errorf("%s %s calls %s without asking who holds the name", file, fn.Name.Name, m)
			}
		}
	})
	for m, seen := range retires {
		if !seen {
			t.Errorf("no production function calls %s: has the census stopped seeing them?", m)
		}
	}
	for fn := range retiresWithoutAsking {
		if !exemptSeen[fn] {
			t.Errorf("%s is exempt and retires nothing: drop it from retiresWithoutAsking", fn)
		}
	}
}

// eachProductionFunc visits every function with a body under internal and cmd,
// tests and the store implementations left out.
func eachProductionFunc(t *testing.T, visit func(file string, fn *ast.FuncDecl)) {
	t.Helper()
	root := moduleRoot(t)
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if strings.HasSuffix(filepath.ToSlash(path), "/internal/store") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			for _, decl := range f.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
					visit(path, fn)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// promoterArg is the promoter's place in every guarded pointer write: ctx,
// tenant, name, def id, the promoting agent, then the promoter. What a write
// takes after it (refuseOperatorAuthored, what the guard saw) does not move it.
const promoterArg = 5

// TestDefPromoterCensus_EverySetActiveCallerPassesTheDerivedPromoter (RFC HP
// §2): every production write of a guarded family's active pointer
// passes the promoter derived from its ctx —
// tools.AuthorDefPromoter, or TeamDef.promoter, which reads it. A caller that
// passed a literal (store.DefPromoter{}, a hand-built class) would record a
// holder the member guard trusts without it being who promoted, or leave the
// name "unknown" on a path nobody noticed. Store implementations and tests are
// out of scope: they are the writers and fixtures, not callers.
func TestDefPromoterCensus_EverySetActiveCallerPassesTheDerivedPromoter(t *testing.T) {
	root := moduleRoot(t)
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
					if len(call.Args) <= promoterArg || !isDerivedPromoter(sel.Sel.Name, call.Args[promoterArg]) {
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

// conditionalWrites maps each write that can be held to what the caller's
// guards saw (store.DefSeen) to its number of arguments without it.
var conditionalWrites = map[string]int{
	"AgentDefSetActive":             6,
	"AgentDefSetActiveRetireOthers": 7,
	"AgentDefSetRetired":            3,
	"AgentDefRetireAllByName":       4,
	"TeamDefSetActive":              6,
	"TeamDefSetRetired":             3,
	"TeamDefDelete":                 3,
	"HookDefSetActive":              6,
	"HookDefSetRetired":             3,
	"HookDefDelete":                 3,
}

// writesUnconditionally are the functions that make such a write whatever is
// in force: the reason each may.
var writesUnconditionally = map[string]string{
	"reconcileConfigTeam":      "the server writes its own yaml's teams before it serves; no caller reaches it",
	"retireRemovedConfigTeams": "the server retires teams its own yaml wrote and no longer has; no caller reaches it",
}

// TestDefPromoterCensus_EveryConditionalWritePassesWhatItSaw: what a write was
// allowed against is an optional argument, so leaving it out compiles and
// reopens the window between the guard and the write.
func TestDefPromoterCensus_EveryConditionalWritePassesWhatItSaw(t *testing.T) {
	found := map[string]bool{}
	exemptSeen := map[string]bool{}
	eachProductionFunc(t, func(file string, fn *ast.FuncDecl) {
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			without, conditional := conditionalWrites[sel.Sel.Name]
			if !conditional {
				return true
			}
			found[sel.Sel.Name] = true
			if len(call.Args) > without {
				return true
			}
			if _, exempt := writesUnconditionally[fn.Name.Name]; exempt {
				exemptSeen[fn.Name.Name] = true
				return true
			}
			t.Errorf("%s %s calls %s without what its guard saw (defSeen)", file, fn.Name.Name, sel.Sel.Name)
			return true
		})
	})
	for m := range conditionalWrites {
		if !found[m] {
			t.Errorf("no production function calls %s: has the census stopped seeing them?", m)
		}
	}
	for fn := range writesUnconditionally {
		if !exemptSeen[fn] {
			t.Errorf("%s is exempt and writes nothing unconditionally: drop it from writesUnconditionally", fn)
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
	f, err := parser.ParseFile(fset, filepath.Join(builtinDir, "teamdef.go"), nil, 0)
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
	{"scheduledef.go", "execRetire", "guardRetireOfActiveDef"},
	{"webhookdef.go", "execRetire", "guardRetireOfActiveDef"},
	{"a2aagentdef.go", "execRetire", "guardRetireOfActiveDef"},
	{"a2aservercarddef.go", "execRetire", "guardRetireOfActiveDef"},
	{"memorybackenddef.go", "execRetire", "guardRetireOfActiveDef"},
	{"documentsourcedef.go", "execRetire", "guardRetireOfActiveDef"},
	{"def_holder.go", "guardRetireOfActiveDef", "memberPromoteGuard"},
}

// TestDefPromoterCensus_EveryNameFreeingOpAsksTheGuard: a delete, or a retire
// that clears the pointer, leaves the name held by nobody, so it must ask the
// same holder question as a promote, or it launders a colleague's name.
func TestDefPromoterCensus_EveryNameFreeingOpAsksTheGuard(t *testing.T) {
	for _, op := range nameFreeingOps {
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(builtinDir, op.file), nil, 0)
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

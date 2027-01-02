package builtin

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// execCreateRefusals is how many refusals AgentDef create makes ITSELF, outside
// gateNewDef: a missing name, gateNewDef's own verdict, the description cap
// (a property of the row, not of the definition), the clash with a team's own
// agent of the same full name (which that agent, passing gateNewDef under
// this name, must not trip over itself), the two store writes, and taking a
// no-trace agent's mode off (admitNoTraceDrop): that is about the name's
// stored version history, which a team's local agent does not have — a team
// version is not a lineage of the agent, and a walk refuses a no-trace member.
// The eighth is a member making its version active over a name another holds
// (memberPromoteGuard, RFC HP): it is about the name's active pointer, which a
// team's local agent does not have. The ninth is dropping a read mode the
// name's lineage holds (admitToolModesChange): like the no-trace check, it is
// about the name's stored version history, which a team's local agent does
// not have. The tenth is taking the override lock (allow_overrides: false)
// off the name's lineage (admitOverrideLockChange), for the same reason. The
// eleventh and twelfth are a dedup create with retire_others (RFC HO D6): the
// member activation check and the pointer move that retires the name's other
// versions — about the name's active pointer and version history again. The
// thirteenth is a failed read of what the name resolves to now (defSeen),
// which the pointer move is held to: a team's local agent has no pointer. The
// fourteenth is an overlay key that would not be read as written
// (checkAgentOverlayKeys): a local agent's body is judged for that with the
// team's overlay, and only when it is sent (teamgraph.KeyIssues).
const execCreateRefusals = 14

// refusalFuncs are the functions that build a refusal's result.
var refusalFuncs = map[string]bool{
	"errResult":           true,
	"codeRefusal":         true,
	"defWriteFailed":      true,
	"newVersionNotActive": true,
}

// A team's local agents pass gateNewDef and nothing else of AgentDef create.
// So a gate added to execCreate directly is one a local agent does not pass —
// the drift this pins. It counts the refusals execCreate returns: one more
// means a new check was written there.
func TestAgentDefCreate_GatesLiveInGateNewDef(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "agentdef.go", nil, 0)
	if err != nil {
		t.Fatalf("parse agentdef.go: %v", err)
	}
	var create *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "execCreate" {
			create = fn
		}
	}
	if create == nil {
		t.Fatal("agentdef.go has no execCreate — this test must follow the rename")
	}
	refusals, gated := 0, false
	ast.Inspect(create.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if refusalFuncs[fun.Name] {
				refusals++
			}
		case *ast.SelectorExpr:
			if fun.Sel.Name == "gateNewDef" {
				gated = true
			}
		}
		return true
	})
	if !gated {
		t.Error("execCreate no longer calls gateNewDef: AgentDef create and a team's local agents would pass different gates")
	}
	if refusals != execCreateRefusals {
		t.Errorf("execCreate returns %d refusals, expected %d. A new check on what an agent definition may be belongs in "+
			"gateNewDef, which a team's local agents also pass; one written into execCreate is skipped by them. "+
			"If the new refusal really is about AgentDef create alone, update execCreateRefusals and say why there.",
			refusals, execCreateRefusals)
	}
}

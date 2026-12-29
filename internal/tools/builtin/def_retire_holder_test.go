package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// TestRetireOfActive_OnlyTheNamesHolderRetiresOrRestoresIt: for the families
// whose retire keeps the tenant's active pointer (skill, hook, MCP server,
// team), retiring the ACTIVE version disables the name for every run in the
// tenant, so it asks the same holder question as a promote (RFC HP §1). A
// member off-run and a member's run are refused retiring, and restoring, an
// operator's active version; the operator retires and restores it; a member
// retires its own and a run retires what a run promoted; and a version that is
// not the active one is retired and restored as before. HookDef is refused in
// every run before any of this, so only its off-run cases apply.
func TestRetireOfActive_OnlyTheNamesHolderRetiresOrRestoresIt(t *testing.T) {
	member := []string{auth.ScopeRunsCreate}
	for _, f := range append(guardPathFamilies(t), triggerGuardPathFamilies(t)...) {
		if f.name == "agent" {
			// AgentDef clears the pointer on retire and has its own test
			// (guardRetireOfActive).
			continue
		}
		t.Run(f.name, func(t *testing.T) {
			ops := signIn(f.base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant})
			dev := signIn(f.base, tools.TierMember, "dev", member)
			devRun := tools.WithRunID(signIn(f.base, tools.TierRun, "dev", member), "r_dev")
			slug := strings.ReplaceAll(f.name, "_", "-")
			create := func(name string) string {
				return `{"op":"create","name":"` + name + `","promote":true,"overlay":` + f.overlay + `}`
			}
			retire := func(id string, retired bool) string {
				r := "true"
				if !retired {
					r = "false"
				}
				return `{"op":"retire","def_id":"` + id + `","retired":` + r + `}`
			}
			mustExec := func(ctx context.Context, who, input string) map[string]any {
				t.Helper()
				out, text, refused := f.exec(ctx, input)
				if refused {
					t.Fatalf("%s %s: %s", who, input, text)
				}
				return out
			}
			isRetired := func(id string) bool {
				t.Helper()
				return mustExec(ops, "get", `{"op":"get","def_id":"`+id+`"}`)["retired"] == true
			}

			held := "ops-" + slug
			activeID := mustExec(ops, "operator", create(held))["def_id"].(string)
			members := []struct {
				who string
				ctx context.Context
			}{{"member", dev}, {"member's run", devRun}}
			// HookDef is refused inside every run before any of this
			// (hooks are written through the operator surfaces only).
			inRun := f.name != "hook"
			if !inRun {
				members = members[:1]
			}
			for _, m := range members {
				if _, text, refused := f.exec(m.ctx, retire(activeID, true)); !refused || !strings.Contains(text, "held by an operator") {
					t.Errorf("%s retired the operator's active version: refused=%v %s", m.who, refused, text)
				}
				if isRetired(activeID) {
					t.Errorf("%s's retire left the operator's version retired", m.who)
					mustExec(ops, "operator", retire(activeID, false))
				}
			}

			// A version that is not the active one moves nothing: unaffected.
			proposal := mustExec(dev, "member fork", `{"op":"fork","name":"`+held+`","promote":false,"overlay":{}}`)["def_id"].(string)
			mustExec(dev, "member", retire(proposal, true))
			if inRun {
				mustExec(devRun, "member's run", retire(proposal, false))
			}

			// The operator retires its own; a member may not bring it back.
			mustExec(ops, "operator", retire(activeID, true))
			for _, m := range members {
				if _, text, refused := f.exec(m.ctx, retire(activeID, false)); !refused || !strings.Contains(text, "held by an operator") {
					t.Errorf("%s restored the operator's retired active version: refused=%v %s", m.who, refused, text)
				}
				if !isRetired(activeID) {
					t.Errorf("%s's restore brought the operator's version back", m.who)
					mustExec(ops, "operator", retire(activeID, true))
				}
			}
			mustExec(ops, "operator", retire(activeID, false))

			// A member's own name, retired and restored by the member.
			mine := mustExec(dev, "member", create("mine-"+slug))["def_id"].(string)
			mustExec(dev, "member", retire(mine, true))
			mustExec(dev, "member", retire(mine, false))

			// A name a run promoted, retired by a later run.
			if inRun {
				runs := mustExec(devRun, "member's run", create("run-"+slug))["def_id"].(string)
				mustExec(devRun, "member's run", retire(runs, true))
			}
		})
	}
}

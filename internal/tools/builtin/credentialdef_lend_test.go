package builtin

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IK — lend_to on CredentialDef, and set_lend_to.

// orchestratorRun is the orchestrator agent's own run.
func (f placedFixture) orchestratorRun() context.Context {
	return tools.WithAgentName(f.user(true), "orchestrator")
}

func (f placedFixture) lendOf(t *testing.T, name string) []string {
	t.Helper()
	m, err := f.tool.Engine.Get(context.Background(), credential.Identity{TenantID: "tnt", Scope: "agent", ScopeID: "orchestrator", Name: name})
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return m.LendTo
}

func lendList(out map[string]any) string {
	return fmt.Sprint(out["lend_to"])
}

func TestCredentialLend_AgentLendsItsOwnCredentialAndGetAndListShowIt(t *testing.T) {
	f := newPlacedFixture(t)
	run := f.orchestratorRun()
	out, res := credExec(t, f.tool, run, `{"op":"create","scope":"agent","name":"forge","value":"own","allowed_urls":["https://forge.example/acme"],"lend_to":["x/reviewer","x/reviewer"]}`)
	if res.IsError || lendList(out) != "[x/reviewer]" {
		t.Fatalf("create with lend_to: %s", res.Text)
	}
	if out, _ := credExec(t, f.tool, run, `{"op":"get","scope":"agent","name":"forge"}`); lendList(out) != "[x/reviewer]" {
		t.Errorf("get: lend_to = %v", out["lend_to"])
	}
	out, _ = credExec(t, f.tool, run, `{"op":"list","scope":"agent"}`)
	creds, _ := out["credentials"].([]any)
	if len(creds) != 1 || lendList(creds[0].(map[string]any)) != "[x/reviewer]" {
		t.Errorf("list: %v", out)
	}
	// A rotation without lend_to keeps it; set_lend_to changes it and
	// nothing else.
	if _, res := credExec(t, f.tool, run, `{"op":"create","scope":"agent","name":"forge","value":"own-2"}`); res.IsError {
		t.Fatalf("rotate: %s", res.Text)
	}
	if got := fmt.Sprint(f.lendOf(t, "forge")); got != "[x/reviewer]" {
		t.Errorf("lend_to after a rotation = %s, want kept", got)
	}
	out, res = credExec(t, f.tool, run, `{"op":"set_lend_to","scope":"agent","name":"forge","lend_to":["x/other"]}`)
	if res.IsError || lendList(out) != "[x/other]" {
		t.Fatalf("set_lend_to: %s", res.Text)
	}
	resolved, _, err := f.tool.Engine.ResolveFor(netguard.WithPinnable(context.Background()), "tnt", "orchestrator", "", "forge", "https://forge.example/acme/app.git")
	if err != nil || resolved.Value != "own-2" {
		t.Errorf("value after set_lend_to = %q err=%v, want unchanged", resolved.Value, err)
	}
	if e := f.audit.last(t); e.Action != "credential_lend_set" || e.CredentialAgent != "orchestrator" || e.CredentialPlacedBy != "" {
		t.Errorf("audit = %+v, want credential_lend_set by the agent", e)
	}
	if out, res := credExec(t, f.tool, run, `{"op":"set_lend_to","scope":"agent","name":"forge","lend_to":[]}`); res.IsError || lendList(out) != "[]" {
		t.Errorf("clearing: %s", res.Text)
	}
}

func TestCredentialLend_LendToOutsideAgentScopeOrOnAKeyIsRefused(t *testing.T) {
	f := newPlacedFixture(t)
	for name, tc := range map[string]struct {
		ctx  context.Context
		body string
	}{
		"tenant scope":                       {f.orchestratorRun(), `{"op":"create","scope":"tenant","name":"forge","value":"v","lend_to":["x/reviewer"]}`},
		"user scope":                         {f.orchestratorRun(), `{"op":"create","scope":"user","name":"forge","value":"v","lend_to":["x/reviewer"]}`},
		"a crypto key":                       {f.orchestratorRun(), `{"op":"create","scope":"agent","usage":"crypto","key_type":"aes-256-gcm","name":"k","value":"v","lend_to":["x/reviewer"]}`},
		"a bad entry":                        {f.orchestratorRun(), `{"op":"create","scope":"agent","name":"forge","value":"v","lend_to":["x//y"]}`},
		"set_lend_to on a tenant credential": {f.orchestratorRun(), `{"op":"set_lend_to","scope":"tenant","name":"forge","lend_to":["x/reviewer"]}`},
		"set_lend_to with no lend_to":        {f.orchestratorRun(), `{"op":"set_lend_to","scope":"agent","name":"forge"}`},
		"a placement for a user":             {f.tenantOp(), strings.Replace(placedCreate, `}`, `,"lend_to":["x/reviewer"]}`, 1)},
	} {
		if _, res := credExec(t, f.tool, tc.ctx, tc.body); !res.IsError {
			t.Errorf("%s: accepted, want refused", name)
		}
	}
	if _, res := credExec(t, f.tool, f.orchestratorRun(), `{"op":"set_lend_to","scope":"agent","name":"missing","lend_to":["x/reviewer"]}`); !res.IsError || !strings.Contains(res.Text, "no credential") {
		t.Errorf("set_lend_to on a missing credential: %s", res.Text)
	}
}

// The agent cannot change the lend of a credential an operator placed for it:
// set_lend_to is refused from its run. A member's run does not replace the
// placed value either, though the member holds the agent; an operator's does,
// and drops the placer's lend rather than lending it.
func TestCredentialLend_AnAgentCannotChangeLendToOnAPlacedCredential(t *testing.T) {
	f := newPlacedFixture(t)
	if out, res := credExec(t, f.tool, f.tenantOp(), strings.Replace(agentPlace, `}`, `,"lend_to":["x/reviewer"]}`, 1)); res.IsError || lendList(out) != "[x/reviewer]" {
		t.Fatalf("placement with lend_to: %s", res.Text)
	}
	run := f.orchestratorRun()
	_, res := credExec(t, f.tool, run, `{"op":"set_lend_to","scope":"agent","name":"forge","lend_to":["x/*"]}`)
	if !res.IsError || !strings.Contains(res.Text, "placed for this agent") {
		t.Errorf("the agent's set_lend_to on a placed credential = %s, want refused", res.Text)
	}
	if _, res := credExec(t, f.tool, run, `{"op":"set_lend_to","scope":"agent","name":"forge","lend_to":[]}`); !res.IsError {
		t.Errorf("the agent cleared the placer's lend: %s", res.Text)
	}
	// A scope_id from inside a run is refused before anything is read.
	if _, res := credExec(t, f.tool, tools.WithRunID(f.tenantOp(), "run-1"), `{"op":"set_lend_to","scope":"agent","scope_id":"orchestrator","name":"forge","lend_to":["x/*"]}`); !res.IsError {
		t.Errorf("a placer's set_lend_to from inside a run: %s", res.Text)
	}
	if got := fmt.Sprint(f.lendOf(t, "forge")); got != "[x/reviewer]" {
		t.Fatalf("lend_to after the refusals = %s, want the placer's", got)
	}

	// The placer changes it, outside a run, without the value.
	other := auth.WithPrincipal(f.tenantOp(), auth.Principal{TenantID: "tnt", Subject: "other-op", Scopes: []string{auth.ScopeTenant}})
	if _, res := credExec(t, f.tool, other, `{"op":"set_lend_to","scope":"agent","scope_id":"orchestrator","name":"forge","lend_to":["x/*"]}`); !res.IsError || !strings.Contains(res.Text, "conflict") {
		t.Errorf("another operator's set_lend_to = %s, want conflict", res.Text)
	}
	out, res := credExec(t, f.tool, f.tenantOp(), `{"op":"set_lend_to","scope":"agent","scope_id":"orchestrator","name":"forge","lend_to":["x/*"]}`)
	if res.IsError || lendList(out) != "[x/*]" || out["placed_by"] != "top" {
		t.Fatalf("the placer's set_lend_to: %s", res.Text)
	}
	if e := f.audit.last(t); e.Action != "credential_lend_set" || e.CredentialPlacedBy != "top" || e.CredentialAgent != "orchestrator" {
		t.Errorf("audit = %+v", e)
	}
	out, _ = credExec(t, f.tool, f.tenantOp(), `{"op":"list","scope":"agent","scope_id":"orchestrator"}`)
	creds, _ := out["credentials"].([]any)
	if len(creds) != 1 || lendList(creds[0].(map[string]any)) != "[x/*]" {
		t.Errorf("the placer's list: %v", out)
	}
	resolved, _, err := f.tool.Engine.ResolveFor(netguard.WithPinnable(context.Background()), "tnt", "orchestrator", "", "forge", "https://forge.example/acme/app.git")
	if err != nil || resolved.Value != "tok-a" {
		t.Errorf("value after the placer's set_lend_to = %q err=%v, want the placed value", resolved.Value, err)
	}

	const takeOver = `{"op":"create","scope":"agent","name":"forge","value":"own","allowed_urls":["https://forge.example/acme"]}`
	for _, body := range []string{takeOver, `{"op":"delete","scope":"agent","name":"forge"}`} {
		if _, res := credExec(t, f.tool, run, body); !res.IsError || !strings.Contains(res.Text, "was placed for this agent by an operator") {
			t.Errorf("a member's run, %s = %s, want refused", body, res.Text)
		}
	}
	if resolved, _, err := f.tool.Engine.ResolveFor(netguard.WithPinnable(context.Background()), "tnt", "orchestrator", "", "forge", "https://forge.example/acme/app.git"); err != nil || resolved.Value != "tok-a" {
		t.Fatalf("value after a member's run tried to take it over = %q err=%v, want the placed value", resolved.Value, err)
	}

	// The agent's own create, in an operator's run, takes the name over: the
	// placed value and its lend are gone, and only the agent's own value is
	// lent if it says so.
	opRun := tools.WithAgentName(tools.WithRunID(f.tenantOp(), "run-2"), "orchestrator")
	out, res = credExec(t, f.tool, opRun, takeOver)
	if res.IsError || out["placed_by"] != nil || out["lend_to"] != nil {
		t.Errorf("the agent's create over a placed credential = %s, want its own row lent to no one", res.Text)
	}
}

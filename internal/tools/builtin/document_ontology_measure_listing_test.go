package builtin

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// agentReader is an in-run caller (not the operator plane) whose subject is in groups.
func (f *declaredFixture) agentReader(groups ...string) context.Context {
	f.t.Helper()
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "tnt", ID: "reader", Groups: groups}, Now: time.Now()})
	if err != nil {
		f.t.Fatal(err)
	}
	return tools.WithRunPolicy(f.agent, tools.RunPolicy{
		Memory: tools.MemoryPolicyValue{AllowedScopes: []string{"tenant"}},
		SqlMem: tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant"}},
		ACL:    eff,
	})
}

func describedMeasureNames(out ontologyDescription) map[string]bool {
	names := map[string]bool{}
	for _, m := range out.Measures {
		names[m.Name] = true
	}
	return names
}

// TestDescribeOntology_ANonMemberSeesNeitherTheMeasureNorItsGroup: measure tells a caller
// outside a measure's @acl group neither that it exists nor what its group is called, so
// describe_ontology must not list it to that caller either (code review 2026-11-29, F-4).
// A member sees the measures of its group and no other; an operator sees every one.
func TestDescribeOntology_ANonMemberSeesNeitherTheMeasureNorItsGroup(t *testing.T) {
	f := newDeclaredFixture(t)

	_, res := docExec(t, f.d, f.agentReader("others"), `{"op":"describe_ontology"}`)
	if res.IsError {
		t.Fatalf("describe_ontology as a non-member: %s", res.Text)
	}
	for _, leak := range []string{`"standing"`, `"ghostly"`, "analysts", "ghosts"} {
		if strings.Contains(res.Text, leak) {
			t.Errorf("a non-member's describe_ontology carries %s", leak)
		}
	}

	member := describedMeasureNames(describeOntologyVia(t, f.d, f.agentReader("analysts")))
	if !member["standing"] || member["ghostly"] {
		t.Errorf("a member of analysts is listed %v, want standing and not ghostly (its group is not the tenant's)", member)
	}

	operator := describedMeasureNames(describeOntologyVia(t, f.d, f.ctx))
	if !operator["standing"] || !operator["ghostly"] {
		t.Errorf("an operator is listed %v, want every measure", operator)
	}
}

package mcp

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// The caller digest keeps its sections apart (RFC IK review): a run lent
// nothing whose per-run credentials spell out a lend must not get the key of
// a child that was really lent, or it would share that child's session,
// opened with the parent's credential.
func TestCallerOf_ACredentialsMapThatSpellsALendIsAnotherCaller(t *testing.T) {
	run := func(id tools.RunIdentityValue) context.Context {
		return tools.WithAgentName(tools.WithRunIdentity(context.Background(), id), "worker")
	}
	lent := run(tools.RunIdentityValue{TenantID: "acme", CredentialsNoUserScope: true,
		CredentialLend: &runident.CredentialLend{Parent: "orchestrator", Child: "reviewer", Names: []string{"forge"}}})
	crafted := run(tools.RunIdentityValue{TenantID: "acme", CredentialsNoUserScope: true,
		UserCredentials: map[string]string{"lend": "orchestrator", "reviewer": "forge"}})
	if callerOf(lent) == callerOf(crafted) {
		t.Error("a credentials map spelling a lend has the lent child's key")
	}
	// Names moved into the lend's other fields are another caller too.
	a := run(tools.RunIdentityValue{CredentialLend: &runident.CredentialLend{Parent: "p", Child: "c", Names: []string{"x", "y"}}})
	b := run(tools.RunIdentityValue{CredentialLend: &runident.CredentialLend{Parent: "p", Child: "c", Names: []string{"x"}},
		UserCredentials: map[string]string{}})
	if callerOf(a) == callerOf(b) {
		t.Error("two different lends share a key")
	}
}

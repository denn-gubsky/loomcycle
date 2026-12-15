package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
)

// CredentialDefAgentScopeHas finds a name in any agent's scope of the tenant,
// and only there: not in a user or tenant scope, nor in another tenant.
func TestCredentialDefAgentScopeHas_FindsTheNameInAnyAgentScopeOfTheTenant(t *testing.T) {
	fx := freshSchema(t, pgDSNFromEnv(t))
	defer fx.cleanup()
	ctx := context.Background()
	for _, r := range []credentialdef.Row{
		{TenantID: "acme", Scope: "agent", ScopeID: "builder", Name: "forge"},
		{TenantID: "acme", Scope: "user", ScopeID: "alice", Name: "mine"},
		{TenantID: "acme", Scope: "tenant", Name: "shared"},
		{TenantID: "other", Scope: "agent", ScopeID: "builder", Name: "elsewhere"},
	} {
		r.Backend, r.Definition = "inline", json.RawMessage(`{}`)
		if _, err := fx.store.CredentialDefPut(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]bool{"forge": true, "mine": false, "shared": false, "elsewhere": false, "absent": false} {
		got, err := fx.store.CredentialDefAgentScopeHas(ctx, "acme", name)
		if err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", name, got, err, want)
		}
	}
}

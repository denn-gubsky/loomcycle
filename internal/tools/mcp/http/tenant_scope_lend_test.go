package http

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IK: a discovery handshake resolves its stored credentials at tenant
// scope, so the ctx it resolves with carries no agent, no user and no lend.
func TestTenantScope_DropsTheRunsCredentialLend(t *testing.T) {
	ident := tools.RunIdentityValue{TenantID: "t", UserID: "u", CredentialsNoUserScope: true,
		CredentialLend: &runident.CredentialLend{Parent: "x/orchestrator", Child: "x/reviewer", Names: []string{"forge"}}}
	ctx := tools.WithAgentName(tools.WithRunIdentity(context.Background(), ident), "x/reviewer")
	got := tenantScope(ctx, ident)
	if ri := tools.RunIdentity(got); ri.CredentialLend != nil || ri.UserID != "" || ri.TenantID != "t" {
		t.Errorf("tenant-scope identity = %+v, want tenant t with no user and no lend", ri)
	}
	if tools.AgentName(got) != "" {
		t.Errorf("tenant-scope agent = %q, want none", tools.AgentName(got))
	}
}

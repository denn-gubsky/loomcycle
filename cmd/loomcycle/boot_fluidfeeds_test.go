package main

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HR D20: an mcp feed's call carries the surface's tenant and user and
// the declaring agent, and never a bearer or per-run credential, even when
// the context it is made from holds a run's.
func TestFeedRunCtx_CarriesNoRunSecrets(t *testing.T) {
	parent := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{
		TenantID: "other", UserID: "mallory", UserBearer: "sk-run-bearer",
		UserCredentials: map[string]string{"default": "sk-run-cred"},
	})
	parent = tools.WithAgentName(parent, "someone-else")
	exp := store.WorkspaceExposure{TenantID: "acme", UserID: "alice"}
	ctx := feedRunCtx(parent, exp, fluid.StoredFeed{Source: fluid.FeedSource{Agent: "dash"}})
	id := tools.RunIdentity(ctx)
	if id.TenantID != "acme" || id.UserID != "alice" {
		t.Fatalf("identity = %s/%s, want the surface's", id.TenantID, id.UserID)
	}
	if id.UserBearer != "" || len(id.UserCredentials) != 0 {
		t.Fatal("a run's bearer or per-run credentials reached a feed's call")
	}
	if got := tools.AgentName(ctx); got != "dash" {
		t.Fatalf("agent = %q, want the declaring agent", got)
	}
}

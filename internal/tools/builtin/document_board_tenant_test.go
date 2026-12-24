package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A team's board may be a chunk every user of the tenant sees. It takes the
// grants the Document tool takes for the scope, and a scope that is not one is
// refused rather than read as another.
func TestDocumentBoard_TenantScopeNeedsTheTenantGrant(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := tenantDocCtx(base, nil)
	s := seedACLDocs(t, d, ctx)

	if err := d.SetChunkStatus(ctx, "tenant", s.publicChunk, "review"); err != nil {
		t.Fatalf("SetChunkStatus: %v", err)
	}
	if status, ok, err := d.GetChunkStatus(ctx, "tenant", s.publicChunk); err != nil || !ok || status != "review" {
		t.Errorf("status = %q, %v, %v; want review", status, ok, err)
	}
	// Only the status moved.
	got, _ := docExec(t, d, ctx, `{"op":"get_chunk","scope":"tenant","id":"`+s.publicChunk+`"}`)
	if got["title"] != "Notes part" || got["body"] != "savepoint nesting public" {
		t.Errorf("the board write changed the chunk: %v", got)
	}

	if err := d.SetChunkStatus(base, "tenant", s.publicChunk, "done"); err == nil {
		t.Error("a run without the tenant grant wrote a tenant board")
	}
	if _, _, err := d.GetChunkStatus(ctx, "everyone", s.publicChunk); err == nil {
		t.Error("an unknown scope was accepted")
	}
}

// The board write is an update_chunk, so what refuses the caller that refuses
// it too. It wrote the row directly before, past every gate: a walk's caller
// picks the chunk and the team names the states, which made it a way to set any
// status on any chunk of the scope.
func TestDocumentBoard_WritesPassTheToolsGates(t *testing.T) {
	d, base, _ := documentFixture(t)
	open := tenantDocCtx(base, nil)
	s := seedACLDocs(t, d, open)
	statusOf := func(id string) string {
		t.Helper()
		status, _, err := d.GetChunkStatus(open, "tenant", id)
		if err != nil {
			t.Fatal(err)
		}
		return status
	}
	deny := func(verb string) context.Context {
		return tenantDocCtx(base, aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{verb}, Resources: []string{"document:tenant:/kb/secret/**"}}))
	}

	err := d.SetChunkStatus(deny("write"), "tenant", s.secretChunk, "taken")
	if err == nil || !strings.Contains(err.Error(), "access-control") {
		t.Errorf("write under a denied path: %v, want an access-control refusal", err)
	}
	if err := d.SetChunkStatus(deny("write"), "tenant", s.publicChunk, "review"); err != nil {
		t.Errorf("write outside the denied path: %v", err)
	}
	if _, _, err := d.GetChunkStatus(deny("read"), "tenant", s.secretChunk); err == nil || !strings.Contains(err.Error(), "access-control") {
		t.Errorf("read under a denied path: %v, want an access-control refusal", err)
	}

	readOnly := tools.WithRunPolicy(open, tools.RunPolicy{
		Memory:    tools.MemoryPolicyValue{AllowedScopes: []string{"tenant"}},
		SqlMem:    tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant"}},
		ToolModes: map[string]string{"Document": config.ToolModeRead},
	})
	if err := d.SetChunkStatus(readOnly, "tenant", s.secretChunk, "taken"); err == nil {
		t.Error("a run holding Document read-only wrote the board")
	}
	if got := statusOf(s.secretChunk); got != "" {
		t.Errorf("a refused write set the status to %q", got)
	}
}

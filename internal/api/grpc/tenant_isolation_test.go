package grpc

import (
	"context"
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// These regression tests close the gRPC cross-tenant isolation gap: the gRPC
// handlers authenticate + enforce scope but historically did NO tenant/subject
// row-filtering (that lived only in the HTTP handlers), so a scoped principal
// could read/stream/act across tenants over gRPC that HTTP folds away. Each
// test drives the handler directly with an auth.Principal-bearing ctx (the same
// ctx the interceptor stamps in the live path).

func tenantTestServer(t *testing.T) (*Server, store.Store) {
	t.Helper()
	st := newTestStore(t)
	adapter := New(Config{Store: st, CancelReg: cancel.NewRegistry()})
	return adapter, st
}

// seedRun creates a session + run in the given tenant and returns the agent id.
func seedRun(t *testing.T, st store.Store, tenant, user, agentID string) string {
	t.Helper()
	ctx := context.Background()
	sess, err := st.CreateSession(ctx, tenant, "default", user)
	if err != nil {
		t.Fatalf("CreateSession(%s): %v", tenant, err)
	}
	if _, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID: agentID, UserID: user, TenantID: tenant,
	}); err != nil {
		t.Fatalf("CreateRun(%s): %v", tenant, err)
	}
	return agentID
}

func scopedCtx(tenant, subject string, scopes ...string) context.Context {
	return auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: tenant, Subject: subject, Scopes: scopes})
}

// TestGrpcGetAgent_CrossTenantFoldsNotFound: a tenant-acme principal must not
// read a tenant-evil run's metadata over gRPC — it folds to NotFound (the
// opaque posture HTTP handleGetAgent gets from tenantStore.GetRunByAgentID).
func TestGrpcGetAgent_CrossTenantFoldsNotFound(t *testing.T) {
	adapter, st := tenantTestServer(t)
	seedRun(t, st, "evil", "mallory", "a_evil")
	seedRun(t, st, "acme", "alice", "a_acme")

	acme := scopedCtx("acme", "alice", auth.ScopeRunsRead)

	if _, err := adapter.GetAgent(acme, &loomcyclepb.GetAgentRequest{AgentId: "a_evil"}); status.Code(err) != codes.NotFound {
		t.Errorf("cross-tenant GetAgent code=%s, want NotFound", status.Code(err))
	}
	if _, err := adapter.GetAgent(acme, &loomcyclepb.GetAgentRequest{AgentId: "a_acme"}); err != nil {
		t.Errorf("own-tenant GetAgent: %v, want ok", err)
	}
	// An admin principal crosses tenants by design.
	admin := scopedCtx("acme", "ops", auth.ScopeAdmin)
	if _, err := adapter.GetAgent(admin, &loomcyclepb.GetAgentRequest{AgentId: "a_evil"}); err != nil {
		t.Errorf("admin GetAgent cross-tenant: %v, want ok", err)
	}
}

// TestGrpcGetTranscript_CrossTenantFoldsNotFound: a cross-tenant session's
// transcript folds to NotFound (a transcript exposes the whole conversation).
func TestGrpcGetTranscript_CrossTenantFoldsNotFound(t *testing.T) {
	adapter, st := tenantTestServer(t)
	ctx := context.Background()
	evilSess, _ := st.CreateSession(ctx, "evil", "default", "mallory")
	acmeSess, _ := st.CreateSession(ctx, "acme", "default", "alice")

	acme := scopedCtx("acme", "alice", auth.ScopeRunsRead)
	if _, err := adapter.GetTranscript(acme, &loomcyclepb.GetTranscriptRequest{SessionId: evilSess.ID}); status.Code(err) != codes.NotFound {
		t.Errorf("cross-tenant GetTranscript code=%s, want NotFound", status.Code(err))
	}
	if _, err := adapter.GetTranscript(acme, &loomcyclepb.GetTranscriptRequest{SessionId: acmeSess.ID}); err != nil {
		t.Errorf("own-tenant GetTranscript: %v, want ok", err)
	}
}

// TestGrpcListUserAgents_DropsCrossTenant: when the same user_id has runs in
// two tenants, a scoped principal sees only its own tenant's rows.
func TestGrpcListUserAgents_DropsCrossTenant(t *testing.T) {
	adapter, st := tenantTestServer(t)
	// Same user id "shared" owns a run under each tenant.
	seedRun(t, st, "evil", "shared", "a_evil_shared")
	seedRun(t, st, "acme", "shared", "a_acme_shared")

	acme := scopedCtx("acme", "shared", auth.ScopeRunsRead)
	resp, err := adapter.ListUserAgents(acme, &loomcyclepb.ListUserAgentsRequest{UserId: "shared"})
	if err != nil {
		t.Fatalf("ListUserAgents: %v", err)
	}
	for _, a := range resp.GetAgents() {
		if a.GetAgentId() == "a_evil_shared" {
			t.Errorf("scoped ListUserAgents leaked a cross-tenant run: %s", a.GetAgentId())
		}
	}
	if len(resp.GetAgents()) != 1 || resp.GetAgents()[0].GetAgentId() != "a_acme_shared" {
		t.Errorf("scoped list = %v, want only a_acme_shared", resp.GetAgents())
	}
}

// Another tenant's newer runs for a colliding user id must not crowd a scoped
// principal's own runs out of the store's row bound.
func TestGrpcListUserAgents_TenantSeesAllOwnRunsPastOtherTenantsNewer(t *testing.T) {
	adapter, st := tenantTestServer(t)
	for i := 0; i < 5; i++ {
		seedRun(t, st, "acme", "shared", fmt.Sprintf("a_acme_%d", i))
	}
	for i := 0; i < 150; i++ {
		seedRun(t, st, "evil", "shared", fmt.Sprintf("a_evil_%d", i))
	}

	resp, err := adapter.ListUserAgents(scopedCtx("acme", "shared", auth.ScopeRunsRead), &loomcyclepb.ListUserAgentsRequest{UserId: "shared"})
	if err != nil {
		t.Fatalf("ListUserAgents: %v", err)
	}
	if len(resp.GetAgents()) != 5 {
		t.Errorf("acme saw %d agents, want all 5 of its own", len(resp.GetAgents()))
	}
}

// The store reads tenant "" as "all tenants", but a non-admin principal whose
// tenant is "" is confined to tenant "". The RPC's post-filter keeps it there.
func TestGrpcListUserAgents_EmptyTenantPrincipalSeesOnlyEmptyTenant(t *testing.T) {
	adapter, st := tenantTestServer(t)
	seedRun(t, st, "", "shared", "a_default")
	seedRun(t, st, "evil", "shared", "a_evil")

	resp, err := adapter.ListUserAgents(scopedCtx("", "shared", auth.ScopeRunsRead), &loomcyclepb.ListUserAgentsRequest{UserId: "shared"})
	if err != nil {
		t.Fatalf("ListUserAgents: %v", err)
	}
	if len(resp.GetAgents()) != 1 || resp.GetAgents()[0].GetAgentId() != "a_default" {
		t.Errorf("empty-tenant principal saw %v, want only a_default", resp.GetAgents())
	}
}

// TestGrpcChannelScope_ConfinedToSubjectAndAdmin locks the channel-scope gate:
// a member may touch only its own user scope, another subject folding to
// NotFound; a tenant operator any user's; the global scope is admin-only.
func TestGrpcChannelScope_ConfinedToSubjectAndAdmin(t *testing.T) {
	tenantAlice := scopedCtx("acme", "alice", auth.ScopeChannelRead, auth.ScopeChannelPublish)

	// Own user scope — allowed.
	if err := principalMayUseChannelScope(tenantAlice, "user", "alice"); err != nil {
		t.Errorf("own user scope denied: %v", err)
	}
	// Another subject — opaque NotFound.
	if err := principalMayUseChannelScope(tenantAlice, "user", "bob"); status.Code(err) != codes.NotFound {
		t.Errorf("cross-subject user scope code=%s, want NotFound", status.Code(err))
	}
	// Operator global scope — admin-only → PermissionDenied for a tenant token.
	if err := principalMayUseChannelScope(tenantAlice, "global", ""); status.Code(err) != codes.PermissionDenied {
		t.Errorf("global scope for tenant token code=%s, want PermissionDenied", status.Code(err))
	}
	if err := principalMayUseChannelScope(tenantAlice, "", ""); status.Code(err) != codes.PermissionDenied {
		t.Errorf("default(global) scope for tenant token code=%s, want PermissionDenied", status.Code(err))
	}
	// A tenant operator — any user's scope of its tenant, not the global one.
	operator := scopedCtx("acme", "ops", auth.ScopeTenant)
	if err := principalMayUseChannelScope(operator, "user", "bob"); err != nil {
		t.Errorf("tenant operator denied a user's scope: %v", err)
	}
	if err := principalMayUseChannelScope(operator, "global", ""); status.Code(err) != codes.PermissionDenied {
		t.Errorf("global scope for a tenant operator code=%s, want PermissionDenied", status.Code(err))
	}
	// An isolated member stays on its own, whatever its tenant.
	if err := principalMayUseChannelScope(scopedCtx("acme", "alice", auth.ScopeUser), "user", "bob"); status.Code(err) != codes.NotFound {
		t.Errorf("isolated member on another's user scope code=%s, want NotFound", status.Code(err))
	}
	// Admin bypasses all of it.
	admin := scopedCtx("acme", "ops", auth.ScopeAdmin)
	for _, sc := range []struct{ scope, id string }{{"user", "bob"}, {"global", ""}} {
		if err := principalMayUseChannelScope(admin, sc.scope, sc.id); err != nil {
			t.Errorf("admin denied scope=%q id=%q: %v", sc.scope, sc.id, err)
		}
	}
}

// An isolated member (substrate:user alone) reads only its own runs: GetAgent
// returns the run's prompt-bearing result, spec and draft, so another user's
// run in the same tenant folds into the same NotFound a missing one gets. A
// tenant operator keeps the whole-tenant view.
func TestGrpcGetAgent_IsolatedMemberCannotReadAnotherUsersRun(t *testing.T) {
	adapter, st := tenantTestServer(t)
	seedRun(t, st, "acme", "alice", "a_alice")
	seedRun(t, st, "acme", "bob", "a_bob")

	bob := scopedCtx("acme", "bob", auth.ScopeUser)
	if _, err := adapter.GetAgent(bob, &loomcyclepb.GetAgentRequest{AgentId: "a_alice"}); status.Code(err) != codes.NotFound {
		t.Errorf("isolated member reading another user's run: code=%s, want NotFound", status.Code(err))
	}
	if _, err := adapter.GetAgent(bob, &loomcyclepb.GetAgentRequest{AgentId: "a_bob"}); err != nil {
		t.Errorf("isolated member reading its own run: %v, want ok", err)
	}
	if _, err := adapter.GetAgent(scopedCtx("acme", "op", auth.ScopeTenant), &loomcyclepb.GetAgentRequest{AgentId: "a_alice"}); err != nil {
		t.Errorf("tenant operator reading a member's run: %v, want ok", err)
	}
}

// An isolated member lists only its own runs: naming a co-tenant's user_id
// yields an empty list (HTTP handleListUserAgents' otherUsersRuns rule), its
// own user_id yields its runs, and a tenant operator keeps the tenant view.
func TestGrpcListUserAgents_IsolatedMemberSeesOnlyItsOwnRuns(t *testing.T) {
	adapter, st := tenantTestServer(t)
	seedRun(t, st, "acme", "alice", "a_alice")
	seedRun(t, st, "acme", "bob", "a_bob")

	list := func(ctx context.Context, user string) []string {
		t.Helper()
		resp, err := adapter.ListUserAgents(ctx, &loomcyclepb.ListUserAgentsRequest{UserId: user})
		if err != nil {
			t.Fatalf("ListUserAgents(%s): %v", user, err)
		}
		var ids []string
		for _, a := range resp.GetAgents() {
			ids = append(ids, a.GetAgentId())
		}
		return ids
	}

	bob := scopedCtx("acme", "bob", auth.ScopeUser)
	if got := list(bob, "alice"); len(got) != 0 {
		t.Errorf("isolated member listing a co-tenant's runs = %v, want empty", got)
	}
	if got := list(bob, "bob"); len(got) != 1 || got[0] != "a_bob" {
		t.Errorf("isolated member listing its own runs = %v, want [a_bob]", got)
	}
	if got := list(scopedCtx("acme", "op", auth.ScopeTenant), "alice"); len(got) != 1 || got[0] != "a_alice" {
		t.Errorf("tenant operator listing a member's runs = %v, want [a_alice]", got)
	}
}

// A transcript is a session's whole history: an isolated member reads only its
// own, as tenantStore.GetSession confines it on HTTP.
func TestGrpcGetTranscript_IsolatedMemberCannotReadAnotherUsersSession(t *testing.T) {
	adapter, st := tenantTestServer(t)
	ctx := context.Background()
	aliceSess, _ := st.CreateSession(ctx, "acme", "default", "alice")
	bobSess, _ := st.CreateSession(ctx, "acme", "default", "bob")

	bob := scopedCtx("acme", "bob", auth.ScopeUser)
	if _, err := adapter.GetTranscript(bob, &loomcyclepb.GetTranscriptRequest{SessionId: aliceSess.ID}); status.Code(err) != codes.NotFound {
		t.Errorf("isolated member reading another user's transcript: code=%s, want NotFound", status.Code(err))
	}
	if _, err := adapter.GetTranscript(bob, &loomcyclepb.GetTranscriptRequest{SessionId: bobSess.ID}); err != nil {
		t.Errorf("isolated member reading its own transcript: %v, want ok", err)
	}
}

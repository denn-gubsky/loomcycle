package tools

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// offRunSqlScopes are the SQL Memory scopes an off-run caller may name before
// its access rules narrow them, a fresh slice each call. `run` is not one: an
// off-run call has no run, and granting it would trade a clear "not granted"
// refusal for a confusing "requires an active run" one.
func offRunSqlScopes() []string { return []string{"agent", "user", "tenant"} }

// OffRunIdentity is the run identity of an off-run call made by an
// authenticated principal p: its own subject and tenant, and its isolation
// bit, with the transport's synthetic agent id. The MCP-direct builtins and
// the HTTP SQL Memory routes (RFC HN) both stamp it, so a user-scope or
// tenant-scope table one of them writes is the one the other reads. A value,
// not a ctx setter, so each plane's stamping stays visible to the spawn
// boundary's census of what a plane stamps.
func OffRunIdentity(p auth.Principal, agentID string) RunIdentityValue {
	return RunIdentityValue{
		UserID:   p.Subject,
		AgentID:  agentID,
		TenantID: p.TenantID,
		// RFC BX P2b: ConfineIsolatedScope reads this to keep an isolated
		// member off the tenant scope whatever its policy lists.
		Isolated: auth.IsIsolated(p, true),
	}
}

// OffRunSqlMemPolicy is the SQL Memory grant of an off-run call (RFC HN P0):
// every off-run scope, narrowed by the caller's access rules exactly as a run's
// sql_scopes are at its start — a scope it may not read is dropped, one it may
// read but not write is read-only, and one it may not define in refuses
// CREATE/ALTER/DROP (DefineDeniedScopesByACL). No principal (stdio, open mode)
// is the operator: nothing to narrow.
//
// Before this the MCP plane stamped the three scopes for every principal and
// asked nothing per scope, so a rule that denied a member `read
// sqlmem:tenant` held in its runs and not over MCP.
func OffRunSqlMemPolicy(ctx context.Context, p auth.Principal, ok bool) SqlMemPolicyValue {
	var eff *authz.Effective
	if ok {
		eff = p.Effective
	}
	allowed := NarrowScopesByACL(ctx, eff, "sqlmem", offRunSqlScopes())
	return SqlMemPolicyValue{
		AllowedScopes:      allowed,
		ReadOnlyScopes:     ReadOnlyScopesByACL(ctx, eff, "sqlmem", allowed),
		DefineDeniedScopes: DefineDeniedScopesByACL(ctx, eff, allowed, TierForPrincipal(p, ok, p.TenantID) == TierOperatorPlane),
	}
}

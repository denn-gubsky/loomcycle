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

// WithOffRunPrincipal stamps the identity and tier of an off-run call made by
// an authenticated principal p: the run identity the data tools key on (the
// principal's own subject and tenant, its isolation bit) and who is calling.
// agentID is the transport's synthetic agent id. The MCP-direct builtins and
// the HTTP SQL Memory routes (RFC HN) both build their ctx with it, so a
// user-scope or tenant-scope table one of them writes is the one the other
// reads.
func WithOffRunPrincipal(ctx context.Context, p auth.Principal, agentID string) context.Context {
	ctx = WithRunIdentity(ctx, RunIdentityValue{
		UserID:   p.Subject,
		AgentID:  agentID,
		TenantID: p.TenantID,
		// RFC BX P2b: ConfineIsolatedScope reads this to keep an isolated
		// member off the tenant scope whatever its policy lists.
		Isolated: auth.IsIsolated(p, true),
	})
	return WithCallerTier(ctx, TierForPrincipal(p, true, p.TenantID))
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

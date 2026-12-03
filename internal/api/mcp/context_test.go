package mcp

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/skillmatch"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// TestOperatorCtx_AttachesAllRequiredPolicies pins the load-bearing
// invariant: operatorCtx must enrich ctx with every policy value the
// builtin tools (Memory, Channel, AgentDef, Evaluation, Context) check
// at Execute time. Without all 5 attaches, the corresponding MCP
// wrapper handler returns "no scope configured" tool errors on every
// call — the v0.8.15 launch bug found in code review.
//
// If a future tool grows a new policy value, add the attach to
// operatorCtx and the assertion here in the same change.
func TestOperatorCtx_AttachesAllRequiredPolicies(t *testing.T) {
	ctx := operatorCtx(authz.WithMode(context.Background(), authz.ModeCompat))

	// RunIdentity: scope=user memory ops derive scope_id from
	// UserID; scope=agent ops use AgentID via tools.AgentName.
	rid := tools.RunIdentity(ctx)
	if rid.UserID == "" {
		t.Errorf("RunIdentity.UserID is empty; scope=user memory ops would fail")
	}
	if rid.AgentID == "" {
		t.Errorf("RunIdentity.AgentID is empty")
	}

	// AgentName: scope=agent memory ops use this as scope_id.
	if name := tools.AgentName(ctx); name == "" {
		t.Errorf("tools.AgentName(ctx) is empty; scope=agent ops would fail")
	}

	// MemoryPolicy: empty AllowedScopes ⇒ every memory op fails.
	mp := tools.PolicyOf(ctx).Memory
	if len(mp.AllowedScopes) == 0 {
		t.Errorf("MemoryPolicy.AllowedScopes empty; all Memory ops would fail")
	}
	wantMemScopes := map[string]bool{"agent": false, "user": false, "global": false}
	for _, s := range mp.AllowedScopes {
		if _, ok := wantMemScopes[s]; ok {
			wantMemScopes[s] = true
		}
	}
	for scope, present := range wantMemScopes {
		if !present {
			t.Errorf("MemoryPolicy.AllowedScopes missing %q", scope)
		}
	}

	// ChannelPolicy: this plane holds every channel, so assert that it ALLOWS
	// one — not merely that the allowlist is non-empty.
	//
	// The weaker assertion is what let the bug live: the plane declared
	// Publish: []string{"*"} intending "everything", the list was non-empty so
	// this passed, and the matcher (exact name or a trailing "/*" prefix, and
	// nothing else) never matched a real channel — so the plane silently held
	// NO channel authority at all.
	cp := tools.PolicyOf(ctx).Channel
	for _, side := range []string{"publish", "subscribe"} {
		all, list := cp.GrantsFor(side)
		if !all && !builtin.ChannelAllowed("any-channel-name", list) {
			t.Errorf("ChannelPolicy grants no %s on an arbitrary channel (all=%v list=%v); %s ops would fail",
				side, all, list, side)
		}
	}

	// AgentDefPolicy: empty Scopes ⇒ every mutation op fails.
	ap := tools.PolicyOf(ctx).AgentDef
	if len(ap.Scopes) == 0 {
		t.Errorf("AgentDefPolicy.Scopes empty; all AgentDef ops would fail")
	}
	if ap.SelfName == "" {
		t.Errorf("AgentDefPolicy.SelfName empty; `self` scope check would always fail")
	}

	// EvaluationPolicy: needs submit_any + read_any for full operator access.
	ep := tools.PolicyOf(ctx).Evaluation
	wantEvalScopes := map[string]bool{"submit_any": false, "read_any": false}
	for _, s := range ep.Scopes {
		if _, ok := wantEvalScopes[s]; ok {
			wantEvalScopes[s] = true
		}
	}
	for scope, present := range wantEvalScopes {
		if !present {
			t.Errorf("EvaluationPolicy.Scopes missing %q (operator-direct evaluation ops would fail)", scope)
		}
	}

	// HistoryPolicy: empty Scopes ⇒ Context.history refuses.
	hp := tools.PolicyOf(ctx).History
	if len(hp.Scopes) == 0 {
		t.Errorf("HistoryPolicy.Scopes empty; Context.history would refuse")
	}

	// SkillPolicy (RFC BA): the operator ctx grants FULL skill authority,
	// which is now an EMPTY pattern allowlist (empty = allow all). The old
	// semantics were inverted — empty used to mean default-deny. Assert the
	// stamped policy allows an arbitrary name (i.e. it is not a deny-all).
	skp := tools.PolicyOf(ctx).Skill
	if skillmatch.DeniesAll(skp.Patterns) || !skillmatch.Allowed(skp.Patterns, "any-skill") {
		t.Errorf("operator SkillPolicy must allow all skills; got patterns %v", skp.Patterns)
	}

	// ScheduleDefPolicy: empty Scopes ⇒ MCP `scheduledef` meta-tool
	// refuses every op with default-deny. v1.x RFC E regression: this
	// was missing from operatorCtx for one release and made every MCP
	// scheduledef call return tool_refused silently.
	sdp := tools.ScheduleDefPolicy(ctx)
	if len(sdp.Scopes) == 0 {
		t.Errorf("ScheduleDefPolicy.Scopes empty; all ScheduleDef ops via MCP would fail")
	}
	if sdp.SelfName == "" {
		t.Errorf("ScheduleDefPolicy.SelfName empty; `self` scope check would always fail")
	}

	// VolumeDefPolicy: empty Scopes ⇒ MCP `volumedef` meta-tool refuses
	// create/delete/purge with default-deny. RFC AH Phase 5 regression guard.
	vdp := tools.PolicyOf(ctx).VolumeDef
	if len(vdp.Scopes) == 0 {
		t.Errorf("VolumeDefPolicy.Scopes empty; VolumeDef create/delete/purge via MCP would fail")
	}
}

// TestMcpPrincipalCtx_NoPrincipal_MatchesOperatorCtx pins RFC AG's
// no-principal contract: when no authenticated principal is on ctx (the
// stdio / open-mode path), mcpPrincipalCtx must be byte-identical to the
// historical operatorCtx — same synthetic identity, same full-operator
// policies. A drift here would change behavior for every stdio MCP launch.
func TestMcpPrincipalCtx_NoPrincipal_MatchesOperatorCtx(t *testing.T) {
	got := mcpPrincipalCtx(authz.WithMode(context.Background(), authz.ModeCompat))
	want := operatorCtx(authz.WithMode(context.Background(), authz.ModeCompat))

	g, w := tools.RunIdentity(got), tools.RunIdentity(want)
	if g.UserID != w.UserID || g.AgentID != w.AgentID || g.TenantID != w.TenantID {
		t.Errorf("RunIdentity drift: got {U:%q A:%q T:%q} want {U:%q A:%q T:%q}",
			g.UserID, g.AgentID, g.TenantID, w.UserID, w.AgentID, w.TenantID)
	}
	if g.UserID != operatorUserID {
		t.Errorf("no-principal UserID = %q, want synthetic %q", g.UserID, operatorUserID)
	}
	if tools.AgentName(got) != tools.AgentName(want) {
		t.Errorf("AgentName drift: got %q want %q", tools.AgentName(got), tools.AgentName(want))
	}
	// Operator plane is granted on the no-principal path (operator-trust).
	if !tools.OperatorTokenDefPolicy(got).Admin {
		t.Errorf("no-principal path must grant OperatorTokenDef admin")
	}
}

// TestMcpPrincipalCtx_AuthenticatedPrincipal_KeysOnSubject is the RFC AG
// §3.1a fail-before guard: an authenticated MCP call must stamp identity
// from the PRINCIPAL (UserID = principal.Subject, TenantID =
// principal.TenantID), NOT the synthetic operatorUserID. This is the fix
// for the Document-Assistant mismatch — an MCP-created document landing
// under "mcp-operator" was invisible to the Web UI (which reads
// principal.Subject). Reverting the `UserID: p.Subject` stamp in
// mcpPrincipalCtx back to operatorUserID must break this test.
func TestMcpPrincipalCtx_AuthenticatedPrincipal_KeysOnSubject(t *testing.T) {
	p := auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeAdmin}}
	ctx := mcpPrincipalCtx(auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), p))

	rid := tools.RunIdentity(ctx)
	if rid.UserID != "alice" {
		t.Errorf("RunIdentity.UserID = %q, want principal subject %q (user-scoped tools would key on the wrong id)", rid.UserID, "alice")
	}
	if rid.TenantID != "acme" {
		t.Errorf("RunIdentity.TenantID = %q, want principal tenant %q", rid.TenantID, "acme")
	}
	// Agent-scope scope_id stays the synthetic operator name (determinism).
	if name := tools.AgentName(ctx); name != operatorAgentName {
		t.Errorf("AgentName = %q, want synthetic %q (agent-scope determinism)", name, operatorAgentName)
	}
}

// TestMcpPrincipalCtx_NonAdminPrincipal_DeniesOperatorPlane pins the
// floor for RFC AG Phase 2 (when the route opens to tenant tokens): a
// non-admin principal keeps its own identity + the "any"-within-tenant def
// scopes, but the OPERATOR PLANE (token mint, cross-tenant history,
// cross-agent evaluation) stays default-deny. An admin principal gets the
// full plane. This guards against a tenant principal silently inheriting
// operator authority through the shared policy grant.
func historyHasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

func TestMcpPrincipalCtx_NonAdminPrincipal_DeniesOperatorPlane(t *testing.T) {
	admin := mcpPrincipalCtx(auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "root", Scopes: []string{auth.ScopeAdmin}}))
	tenant := mcpPrincipalCtx(auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{"substrate:tenant"}}))

	// Operator plane: admin yes, tenant no.
	if !tools.OperatorTokenDefPolicy(admin).Admin {
		t.Errorf("admin principal must grant OperatorTokenDef admin")
	}
	if tools.OperatorTokenDefPolicy(tenant).Admin {
		t.Errorf("non-admin principal must NOT grant OperatorTokenDef admin (mint plane leak)")
	}
	// History (RFC BE): admin gets the cross-tenant `global` scope; a tenant
	// principal gets the own-tenant scopes (self/user/tenant) but NOT `global`.
	if !historyHasScope(tools.PolicyOf(admin).History.Scopes, "global") {
		t.Errorf("admin principal must grant cross-tenant History (global); got %v", tools.PolicyOf(admin).History.Scopes)
	}
	if historyHasScope(tools.PolicyOf(tenant).History.Scopes, "global") {
		t.Errorf("non-admin principal must NOT grant cross-tenant History (global); got %v", tools.PolicyOf(tenant).History.Scopes)
	}
	if len(tools.PolicyOf(tenant).History.Scopes) == 0 {
		t.Errorf("non-admin principal should still get own-tenant History scopes; got none")
	}
	// Evaluation is not part of the operator plane: a tenant operator gets
	// every op, as on HTTP and gRPC, and the tool confines it to its tenant.
	if !historyHasScope(tools.PolicyOf(tenant).Evaluation.Scopes, "read_any") {
		t.Errorf("a tenant operator's Evaluation grant must include read_any; got %v", tools.PolicyOf(tenant).Evaluation.Scopes)
	}

	// Def families: both admin and tenant get "any" within their stamped
	// tenant (confinement is the TenantID stamp + lookup filter, not a scope
	// narrowing — RFC AG §3.1).
	if len(tools.PolicyOf(tenant).AgentDef.Scopes) == 0 {
		t.Errorf("non-admin principal must still get def-family scopes (tenant-confined)")
	}
}

// TestOperatorCtx_PreservesParentValues ensures operatorCtx layers on
// top of an existing ctx rather than replacing it — values attached
// upstream (e.g., cancellation, request ID) survive.
func TestOperatorCtx_PreservesParentValues(t *testing.T) {
	type customKey struct{}
	parent := context.WithValue(authz.WithMode(context.Background(), authz.ModeCompat), customKey{}, "parent-marker")
	enriched := operatorCtx(parent)
	if got, _ := enriched.Value(customKey{}).(string); got != "parent-marker" {
		t.Errorf("operatorCtx dropped parent ctx value; got %q want %q", got, "parent-marker")
	}
}

// TestMCPPolicies_TenantTokenMayWriteMemorySqlAndDocuments pins the capability an
// operator asked for by name: an MCP session on a substrate:tenant token can write
// to Memory, SQL Memory and Documents at TENANT scope.
//
// Both halves of this were broken, and one had been broken since v1.2.0:
//
//   - MemoryPolicy granted [agent, user, global] — no `tenant`, so the tenant
//     keyspace was unreachable.
//   - SqlMemPolicy was NEVER stamped, so every sql_* op over MCP failed
//     default-deny with "this agent has no sql_scopes configured", at ANY scope.
//     Verified against a live deployment, not inferred. Documents hid it, because
//     the Document tool talks to sqlmem directly rather than through the Memory
//     tool's policy check.
//
// A tenant-scoped Document needs BOTH grants (structure in SQL Memory, bodies in
// k/v Memory), so this asserts them together.
func TestMCPPolicies_TenantTokenMayWriteMemorySqlAndDocuments(t *testing.T) {
	for _, tc := range []struct {
		name   string
		scopes []string
	}{
		{"tenant token", []string{auth.ScopeTenant}},
		{"admin token", []string{auth.ScopeAdmin}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := auth.Principal{TenantID: "acme", Subject: "alice", Scopes: tc.scopes}
			ctx := mcpPrincipalCtx(auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), p))

			mem := tools.PolicyOf(ctx).Memory.AllowedScopes
			if !containsStr(mem, "tenant") {
				t.Errorf("memory_scopes = %v, missing `tenant` — the tenant keyspace is unreachable", mem)
			}
			sql := tools.PolicyOf(ctx).SqlMem.AllowedScopes
			if len(sql) == 0 {
				t.Fatalf("sql_scopes is EMPTY — every sql_* op over MCP fails default-deny")
			}
			if !containsStr(sql, "tenant") {
				t.Errorf("sql_scopes = %v, missing `tenant` — a tenant Document's structure cannot be written", sql)
			}
			for _, want := range []string{"agent", "user"} {
				if !containsStr(sql, want) {
					t.Errorf("sql_scopes = %v, missing %q", sql, want)
				}
			}

			// Confinement is the TENANT STAMP, not the scope list — a tenant token
			// reaches only its own tenant's tenant scope.
			if got := tools.RunIdentity(ctx).TenantID; got != "acme" {
				t.Errorf("TenantID = %q, want the principal's tenant; without it the scope list would not confine anything", got)
			}
		})
	}
}

// TestMCPPolicies_SqlScopesOmitsRun: an MCP-direct call has no run, so granting
// `run` would trade a clear "not configured" refusal for a confusing "requires an
// active run" one.
func TestMCPPolicies_SqlScopesOmitsRun(t *testing.T) {
	ctx := operatorCtx(authz.WithMode(context.Background(), authz.ModeCompat))
	if containsStr(tools.PolicyOf(ctx).SqlMem.AllowedScopes, "run") {
		t.Error("sql_scopes should not include `run` on a plane that has no run")
	}
}

// TestMcpPrincipalCtx_StampsIsolatedBit is the RFC BX P2b defense-in-depth
// guard: mcpPrincipalCtx must stamp RunIdentity.Isolated server-side from the
// principal's scopes, so ConfineIsolatedScope would still confine an isolated
// (substrate:user-topped) principal to its own data scope if this MCP-direct
// path is ever reached. Only a principal that holds substrate:user WITHOUT
// tenant/admin is isolated; tenant, admin, and the no-principal operator path
// are all unconfined. Reverting the `Isolated:` stamp in mcpPrincipalCtx must
// break the isolated case.
func TestMcpPrincipalCtx_StampsIsolatedBit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		scopes []string
		want   bool
	}{
		{"isolated member", []string{auth.ScopeUser, auth.ScopeRunsCreate, auth.ScopeRunsRead}, true},
		{"tenant operator", []string{auth.ScopeTenant}, false},
		{"admin", []string{auth.ScopeAdmin}, false},
		// A token holding BOTH user and tenant has tenant-shared authority → not isolated.
		{"user+tenant", []string{auth.ScopeUser, auth.ScopeTenant}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := auth.Principal{TenantID: "acme", Subject: "alice", Scopes: tc.scopes}
			ctx := mcpPrincipalCtx(auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), p))
			if got := tools.RunIdentity(ctx).Isolated; got != tc.want {
				t.Errorf("RunIdentity.Isolated = %v, want %v (the isolation confinement would be wrong for this principal)", got, tc.want)
			}
		})
	}
	// No-principal operator path is never isolated (full operator authority).
	if tools.RunIdentity(operatorCtx(authz.WithMode(context.Background(), authz.ModeCompat))).Isolated {
		t.Error("operatorCtx (no-principal) must never be isolated")
	}
}

func containsStr(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

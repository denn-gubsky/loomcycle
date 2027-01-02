package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

const testTokenPepper = "pep-rfcl"

// tokenAuthServer builds a Server backed by in-memory SQLite + a legacy
// AuthToken + a token pepper — enough to exercise resolvePrincipal and
// the principal-stamping middleware.
func tokenAuthServer(t *testing.T, legacy string) (*Server, store.Store) {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	hookReg := hooks.NewSet()
	cfg := &config.Config{}
	cfg.Env.AuthToken = legacy
	cfg.Env.ListenAddr = "127.0.0.1:8787" // the default; an empty one counts as public
	cfg.Env.OperatorTokenPepper = testTokenPepper
	s := &Server{
		cfgHolder:      config.NewHolder(cfg),
		cancelReg:      cancel.NewRegistry(),
		sessionLocks:   runner.NewSessionLockMap(),
		hookDispatcher: hooks.NewDispatcher(hookReg, nil),
		sem:            concurrency.New(8, 16, 30000),
		store:          st,
		// A server that mints tokens runs with the store-backed audit
		// stream once it has more than one principal (AuditStreamMintGuard);
		// a test of the refusal turns it off.
		auditStream: true,
	}
	return s, st
}

func seedToken(t *testing.T, st store.Store, plaintext, tenant, subject string, scopes []string, retiredAt time.Time) {
	t.Helper()
	_, err := st.OperatorTokenDefCreate(context.Background(), store.OperatorTokenDefRow{
		DefID:         "def_" + subject,
		Name:          subject,
		TenantID:      tenant,
		Subject:       subject,
		TokenHash:     auth.HashToken(testTokenPepper, plaintext),
		AllowedScopes: scopes,
		RetiredAt:     retiredAt,
	})
	if err != nil {
		t.Fatalf("seed token: %v", err)
	}
}

func TestSessionOwnershipOK_Matrix(t *testing.T) {
	sess := store.Session{TenantID: "acme", UserID: "alice"}
	cases := []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"no principal (open mode)", context.Background(), true},
		{"legacy principal exempt", auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "default", Subject: "default", Legacy: true}), true},
		{"owner matches", auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "alice"}), true},
		// A person reads only its own conversations: a same-tenant DIFFERENT
		// subject that is not a tenant operator is refused, isolated or not.
		{"same tenant, different subject, member", auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "mallory", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}}), false},
		{"same tenant, different subject, no scopes", auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "mallory"}), false},
		// A tenant operator reads every session of its tenant.
		{"same tenant, tenant operator", auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "op", Scopes: []string{auth.ScopeTenant}}), true},
		// The cross-TENANT boundary stays hard (the security property).
		{"wrong tenant blocked", auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "evil", Subject: "alice"}), false},
		// Super-admin crosses tenants by design.
		{"super-admin sees all", auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "x", Scopes: []string{auth.ScopeAdmin}}), true},
		// RFC BX P2b: an ISOLATED member (substrate:user) is confined to its OWN
		// sessions — its own is allowed, a same-tenant DIFFERENT subject is
		// DENIED. This is the regression guard for the code-review CRITICAL
		// finding.
		{"isolated owner matches", auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeUser}}), true},
		{"isolated, same tenant different subject BLOCKED", auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "mallory", Scopes: []string{auth.ScopeUser}}), false},
	}
	for _, c := range cases {
		if got := sessionOwnershipOK(c.ctx, sess); got != c.want {
			t.Errorf("%s: sessionOwnershipOK = %v, want %v", c.name, got, c.want)
		}
	}
}

// A continuation runs under the SESSION'S tenant. Without the tenant gate, a
// token from another TENANT could POST to this session id and execute against
// it (cross-tenant memory, transcript replay, fairness evasion). Session ids
// are not secrets. Whole-tenant model: a cross-TENANT continuation gets an
// opaque 404; a same-tenant DIFFERENT subject is allowed (collaboration).
func TestHandleMessages_RejectsCrossTenantSession(t *testing.T) {
	s, st := tokenAuthServer(t, "")
	sess, err := st.CreateSession(context.Background(), "acme", "agentx", "alice")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	body := `{"segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`

	mkReq := func(tenant, subject string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+sess.ID+"/messages", strings.NewReader(body))
		r.SetPathValue("id", sess.ID)
		r.Header.Set("Content-Type", "application/json")
		r = r.WithContext(auth.WithPrincipal(authz.WithMode(r.Context(), authz.ModeCompat), auth.Principal{
			TenantID: tenant, Subject: subject, Scopes: []string{auth.ScopeRunsCreate},
		}))
		rr := httptest.NewRecorder()
		s.handleMessages(rr, r)
		return rr
	}

	// Cross-TENANT → opaque 404 (the security property stays hard).
	if rr := mkReq("evil", "mallory"); rr.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant continuation: status=%d, want 404 (tenant gate not enforced?)", rr.Code)
	}
	// The session's own subject passes the gate (not the ownership 404).
	if rr := mkReq("acme", "alice"); rr.Code == http.StatusNotFound {
		t.Fatalf("owner continuation got 404 — the tenant gate rejected a legitimate caller")
	}
	// A DIFFERENT subject in the SAME tenant that is a member continues only
	// its own sessions: a person's conversations are its own.
	if rr := mkReq("acme", "bob"); rr.Code != http.StatusNotFound {
		t.Fatalf("same-tenant member continuation of another user's session: status=%d, want 404", rr.Code)
	}
}

func TestResolvePrincipal_TokenSubstrateHit(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	seedToken(t, st, "lct_alice", "acme", "alice", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, time.Time{})

	p, ok := s.resolvePrincipal(context.Background(), "lct_alice")
	if !ok {
		t.Fatal("expected resolution")
	}
	if p.TenantID != "acme" || p.Subject != "alice" || p.Legacy {
		t.Errorf("got %+v", p)
	}
	if !auth.HasScope(p.Scopes, auth.ScopeRunsCreate) {
		t.Errorf("scopes = %v", p.Scopes)
	}
}

func TestResolvePrincipal_UnknownTokenFalls(t *testing.T) {
	s, _ := tokenAuthServer(t, "legacy")
	if _, ok := s.resolvePrincipal(context.Background(), "lct_nope"); ok {
		t.Error("unknown token must not resolve")
	}
}

func TestResolvePrincipal_ExpiredVsGrace(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	// Expired: retired_at in the past → no resolution.
	seedToken(t, st, "lct_old", "acme", "old", []string{auth.ScopeAdmin}, time.Now().Add(-time.Hour))
	if _, ok := s.resolvePrincipal(context.Background(), "lct_old"); ok {
		t.Error("expired token must not resolve")
	}
	// Grace: retired_at in the future → still valid.
	seedToken(t, st, "lct_grace", "acme", "grace", []string{auth.ScopeAdmin}, time.Now().Add(time.Hour))
	if _, ok := s.resolvePrincipal(context.Background(), "lct_grace"); !ok {
		t.Error("token within the rotation grace window must still resolve")
	}
}

func TestResolvePrincipal_LegacyFallbackAndNoLockout(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy-secret")
	// No admin token yet → legacy works, yields the synthetic default
	// admin principal.
	p, ok := s.resolvePrincipal(context.Background(), "legacy-secret")
	if !ok || !p.Legacy || p.TenantID != "default" || p.Subject != "default" {
		t.Fatalf("legacy fallback: ok=%v p=%+v", ok, p)
	}
	if !auth.HasScope(p.Scopes, auth.ScopeAdmin) {
		t.Error("legacy principal must be admin")
	}
	// Once an admin-scoped token exists, the legacy fallback is disabled.
	seedToken(t, st, "lct_admin", "acme", "ops", []string{auth.ScopeAdmin}, time.Time{})
	if _, ok := s.resolvePrincipal(context.Background(), "legacy-secret"); ok {
		t.Error("legacy fallback must be disabled once an admin token exists (no-lockout gate)")
	}
	// ...but the admin token itself still resolves.
	if _, ok := s.resolvePrincipal(context.Background(), "lct_admin"); !ok {
		t.Error("admin token must resolve")
	}
}

func TestRequiredScopeFor(t *testing.T) {
	cases := []struct {
		method, path, want string
	}{
		{"POST", "/v1/runs", auth.ScopeRunsCreate},
		// RFC Y fan-out is a create op (exact path, not the /v1/runs/ prefix).
		{"POST", "/v1/runs:batch", auth.ScopeRunsCreate},
		{"POST", "/v1/sessions/s_1/messages", auth.ScopeRunsCreate},
		// Cancel is POST /v1/agents/{id}/cancel — must be runs:create (was a
		// dead DELETE case → any-authenticated).
		{"POST", "/v1/agents/a_1/cancel", auth.ScopeRunsCreate},
		// Interrupt resolve = write, list = read (were any-authenticated).
		{"POST", "/v1/runs/r_1/interrupts/i_1/resolve", auth.ScopeRunsCreate},
		{"GET", "/v1/runs/r_1/interrupts", auth.ScopeRunsRead},
		// Compact + operator steering input both MUTATE run state → runs:create
		// (exp7 I1: /input previously fell through to any-authenticated, so a
		// read-only bearer could steer a run).
		{"POST", "/v1/runs/r_1/compact", auth.ScopeRunsCreate},
		{"POST", "/v1/runs/r_1/input", auth.ScopeRunsCreate},
		{"GET", "/v1/agents/a_1", auth.ScopeRunsRead},
		{"GET", "/v1/users/alice/agents", auth.ScopeRunsRead},
		// Per-user channel surface uses the channel scopes (were
		// any-authenticated / wrongly runs:read for peek).
		{"POST", "/v1/users/alice/channels/work/publish", auth.ScopeChannelPublish},
		{"POST", "/v1/users/alice/channels/work/ack", auth.ScopeChannelPublish},
		{"GET", "/v1/users/alice/channels/work/peek", auth.ScopeChannelRead},
		// Token minting admits a tenant operator, whose tool grant confines it
		// to its own scrape tokens; the names listing and runtime admin STAY
		// operator-only (substrate:admin).
		{"POST", "/v1/_operatortokendef", auth.ScopeTenant},
		{"GET", "/v1/_operatortokendef/names", auth.ScopeAdmin},
		{"GET", "/v1/_resolver", auth.ScopeAdmin},
		{"GET", "/v1/_secrets/status", auth.ScopeAdmin},
		{"POST", "/v1/_pause", auth.ScopeAdmin},
		{"GET", "/metrics", auth.ScopeAdmin},
		// RFC AG Phase 2: /v1/_mcp (the loomcycle-as-MCP-server HTTP transport) is
		// now substrate:tenant — the transport is per-principal (mcpPrincipalCtx
		// stamps the tenant + a per-tool gate withholds the admin meta-tools), so
		// the route gate only decides "may open a session". substrate:admin still
		// satisfies it (admin sessions unchanged).
		{"POST", "/v1/_mcp", auth.ScopeTenant},
		{"DELETE", "/v1/_mcp", auth.ScopeTenant},
		// RFC AF: def-authoring (8 families, incl. _mcpserverdef) + hooks are
		// tenant-confined (substrate:tenant; substrate:admin still satisfies). The
		// handlers confine a non-admin principal to its own tenant.
		{"POST", "/v1/_agentdef", auth.ScopeTenant},
		{"GET", "/v1/_agentdef/names", auth.ScopeTenant},
		{"POST", "/v1/_skilldef", auth.ScopeTenant},
		{"POST", "/v1/_teamdef", auth.ScopeTenant},
		{"GET", "/v1/_teamdef/names", auth.ScopeTenant},
		{"POST", "/v1/_hookdef", auth.ScopeTenant},
		{"GET", "/v1/_hookdef/names", auth.ScopeTenant},
		{"POST", "/v1/_mcpserverdef", auth.ScopeTenant},
		{"GET", "/v1/_mcpserverdef/names", auth.ScopeTenant},
		{"POST", "/v1/_scheduledef", auth.ScopeTenant},
		{"POST", "/v1/_webhookdef", auth.ScopeTenant},
		{"POST", "/v1/_memorybackenddef", auth.ScopeTenant},
		{"POST", "/v1/_documentsourcedef", auth.ScopeTenant},
		{"POST", "/v1/_a2aagentdef", auth.ScopeTenant},
		{"POST", "/v1/_a2aservercarddef", auth.ScopeTenant},
		{"GET", "/v1/_a2aservercarddef/names", auth.ScopeTenant},
		// RFC AS Phase 1: the unified Library list views are tenant-reachable
		// (the handler tenant-scopes the result, #575). Without this, the
		// /v1/_* catch-all below 403'd a tenant token before the scoped
		// handler ran — so #575's tenant branch was unreachable.
		{"GET", "/v1/_library/agents", auth.ScopeTenant},
		{"GET", "/v1/_library/skills", auth.ScopeTenant},
		{"GET", "/v1/_library/mcp-servers", auth.ScopeTenant},
		// RFC BY: user-facing read surfaces are MEMBER-READ (runs:read), not
		// substrate:tenant — a delegated user token (isolated or tenant-mode)
		// reaches its own history + the runnable-agent catalog. /v1/_history moved
		// off isTenantConfinedDefPath (was ScopeTenant); the handler caps a member
		// to [self, user] history scopes, and discovery tiers by access mode.
		{"POST", "/v1/_history", auth.ScopeRunsRead},
		{"GET", "/v1/_runnable-agents", auth.ScopeRunsRead},
		// Evaluation outside a run: runs:read so an isolated user reaches its
		// submit_self; the token's grant, not the gate, decides the ops. The
		// /v1/_* catch-all would make it admin-only.
		{"POST", "/v1/_evaluation", auth.ScopeRunsRead},
		// RFC AS: the schedules surface (list-all + per-def ops) is tenant-
		// reachable; the handlers confine a tenant to its own schedule defs.
		{"GET", "/v1/_schedules/list-all", auth.ScopeTenant},
		{"GET", "/v1/_schedules/sd_1/state", auth.ScopeTenant},
		{"POST", "/v1/_schedules/sd_1/run-now", auth.ScopeTenant},
		{"POST", "/v1/_schedules/sd_1/pause", auth.ScopeTenant},
		{"POST", "/v1/_schedules/sd_1/resume", auth.ScopeTenant},
		// RFC AS: the audit/event log is tenant-reachable (handleListEvents
		// scopes the result via the event's owning session's tenant).
		{"GET", "/v1/_events", auth.ScopeTenant},
		// RFC FZ Part E: the audit chain export; the handler confines a tenant
		// operator to its own chain.
		{"GET", "/v1/_audit", auth.ScopeTenant},
		// The routing view is tenant-reachable; the handler strips infra detail
		// for a non-admin caller.
		{"GET", "/v1/_routing", auth.ScopeTenant},
		// Configured model aliases — tenant-readable so a tenant operator's UI
		// can offer aliases in a model picker (non-secret global config).
		{"GET", "/v1/_models", auth.ScopeTenant},
		// RFC BV: the memory browse/search/embed-admin family is tenant-confined
		// (memory rows carry a tenant_id; every handler sources the tenant from the
		// principal). The def family /v1/_memorybackenddef is ScopeTenant via a
		// DIFFERENT path (isTenantConfinedDefPath) and must not be swept up here.
		{"GET", "/v1/_memory/scopes", auth.ScopeTenant},
		{"GET", "/v1/_memory/scopes/user", auth.ScopeTenant},
		{"GET", "/v1/_memory/scopes/user/alice/keys", auth.ScopeTenant},
		{"GET", "/v1/_memory/scopes/user/alice/keys/voice", auth.ScopeTenant},
		{"PUT", "/v1/_memory/scopes/user/alice/keys/voice", auth.ScopeTenant},
		{"DELETE", "/v1/_memory/scopes/user/alice/keys/voice", auth.ScopeTenant},
		{"POST", "/v1/_memory/scopes/user/alice/restore/voice", auth.ScopeTenant},
		{"GET", "/v1/_memory/embed_stats", auth.ScopeTenant},
		{"POST", "/v1/_memory/reembed", auth.ScopeTenant},
		{"POST", "/v1/_memory/backfill_embeddings", auth.ScopeTenant},
		{"POST", "/v1/_memory/search", auth.ScopeTenant},
		// The document maintenance passes are tenant operators', like the memory
		// sweeps (reembed/backfill above): the handlers confine the tenant through
		// browseCtx, and members are carved out (memberpath.CarvedOut).
		{"POST", "/v1/_document/reindex", auth.ScopeTenant},
		{"POST", "/v1/_document/derive_units", auth.ScopeTenant},
		{"POST", "/v1/_document/describe_images", auth.ScopeTenant},
		// The projection pass is not carved out of member access, so it stays
		// operator-admin: opening it would widen a member's reach too.
		{"POST", "/v1/_document/project", auth.ScopeAdmin},
		// repair-tenant is a cross-tenant bulk rewrite — STAYS operator-admin even
		// though it matches the /v1/_memory/ prefix (it is excluded first).
		{"POST", "/v1/_memory/repair-tenant", auth.ScopeAdmin},
		// Migration 0066: the channel admin family is tenant-confined (channel
		// rows carry a tenant_id; handlers source the tenant from the principal,
		// list filters by tenant, cross-tenant `global` create stays admin-only).
		// Re-gated off the /v1/_* catch-all to ScopeTenant (mirrors memory/RFC BV).
		{"GET", "/v1/_channels", auth.ScopeTenant},
		{"POST", "/v1/_channels", auth.ScopeTenant},
		{"POST", "/v1/_channels/team-updates/publish", auth.ScopeTenant},
		{"POST", "/v1/_channels/team-updates/subscribe", auth.ScopeTenant},
		{"DELETE", "/v1/_channels/team-updates", auth.ScopeTenant},
		{"POST", "/v1/_channels/team-updates/purge", auth.ScopeTenant},
		// The MemoryBackendDef def family stays tenant via isTenantConfinedDefPath,
		// NOT via the /v1/_memory/ prefix (no slash after "memory").
		{"POST", "/v1/_memorybackenddef", auth.ScopeTenant},
		{"GET", "/v1/_memorybackenddef/names", auth.ScopeTenant},
		// RFC CE: the DocumentSourceDef def family is ScopeTenant via
		// isTenantConfinedDefPath (mirrors _memorybackenddef) — gRPC/MCP already
		// grant ScopeTenant, so the HTTP route must not be stricter.
		{"POST", "/v1/_documentsourcedef", auth.ScopeTenant},
		{"GET", "/v1/_documentsourcedef/names", auth.ScopeTenant},
		// RFC AQ: the embedded preset/env-template read endpoints fall under the
		// /v1/_* operator-admin default (the operator plane is admin-only).
		{"GET", "/v1/_presets", auth.ScopeAdmin},
		{"GET", "/v1/_presets/base", auth.ScopeAdmin},
		{"GET", "/v1/_env_template", auth.ScopeAdmin},
		// Consumer gateway endpoints are NOT admin.
		{"POST", "/v1/_llm/chat", auth.ScopeLLMGateway},
		{"POST", "/v1/chat/completions", auth.ScopeLLMGateway},
		{"POST", "/v1/embeddings", auth.ScopeLLMGateway},
		{"GET", "/healthz", ""},
		{"GET", "/readyz", ""},
		// S2 default-deny: an UNLISTED mutating route falls through to
		// ScopeAdmin (not any-authenticated), so a forgotten new state-changing
		// endpoint can't silently ship reachable by a narrow tenant token. An
		// unlisted READ keeps the any-authenticated default (tenant-gated in the
		// handler).
		{"POST", "/v1/widgets", auth.ScopeAdmin},
		{"PUT", "/v1/widgets/w_1", auth.ScopeAdmin},
		{"PATCH", "/v1/widgets/w_1", auth.ScopeAdmin},
		{"DELETE", "/v1/widgets/w_1", auth.ScopeAdmin},
		{"GET", "/v1/widgets", ""},
	}
	for _, c := range cases {
		if got := requiredScopeFor(c.method, c.path); got != c.want {
			t.Errorf("requiredScopeFor(%s %s) = %q, want %q", c.method, c.path, got, c.want)
		}
	}
}

func TestAuthMiddleware_403InsufficientScope(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	// A narrow token: runs:read only.
	seedToken(t, st, "lct_ro", "acme", "ro", []string{auth.ScopeRunsRead}, time.Time{})

	var reached bool
	h := s.authMiddleware(passthroughHandler(&reached))
	// POST /v1/runs requires runs:create — the read-only token is refused.
	req := httptest.NewRequest("POST", "/v1/runs", nil)
	req.Header.Set("Authorization", "Bearer lct_ro")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if reached {
		t.Error("handler should not have been reached")
	}
	if wa := rec.Header().Get("WWW-Authenticate"); wa != `Bearer scope="runs:create"` {
		t.Errorf("WWW-Authenticate = %q, want the runs:create hint", wa)
	}
}

// Every scope refusal at the route gate answers with the API's JSON error
// envelope and names the scope it lacks, so a client can branch on the code and
// tell its operator which grant is missing without parsing WWW-Authenticate.
// The header and the "insufficient scope" text stay: clients match on both.
func TestAuthMiddleware_ScopeRefusalIsJSONNamingTheRequiredScope(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	seedToken(t, st, "lct_tenant", "acme", "op", []string{auth.ScopeTenant}, time.Time{})
	seedToken(t, st, "lct_isolated", "acme", "iso", []string{auth.ScopeUser}, time.Time{})
	seedToken(t, st, "lct_member", "acme", "mem", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, time.Time{})

	cases := []struct {
		name, token, method, path, scope string
	}{
		{"tenant operator on the runtime admin plane", "lct_tenant", http.MethodPost, "/v1/_pause", auth.ScopeAdmin},
		{"isolated user on the LLM gateway", "lct_isolated", http.MethodPost, "/v1/_llm/chat", auth.ScopeLLMGateway},
		{"member writing a token budget", "lct_member", http.MethodPut, "/v1/_limits", auth.ScopeTenant},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var reached bool
			req := httptest.NewRequest(c.method, c.path, nil)
			req.Header.Set("Authorization", "Bearer "+c.token)
			rec := httptest.NewRecorder()
			s.authMiddleware(passthroughHandler(&reached)).ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden || reached {
				t.Fatalf("status = %d (handler reached %v), want 403 at the gate", rec.Code, reached)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			if wa := rec.Header().Get("WWW-Authenticate"); wa != `Bearer scope="`+c.scope+`"` {
				t.Errorf("WWW-Authenticate = %q, want the %s hint", wa, c.scope)
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("body is not JSON: %v: %q", err, rec.Body.String())
			}
			want := map[string]any{"code": "insufficient_scope", "error": "insufficient scope", "required_scope": c.scope}
			if len(body) != len(want) {
				t.Errorf("body = %v, want exactly %v", body, want)
			}
			for k, v := range want {
				if body[k] != v {
					t.Errorf("body[%q] = %v, want %q", k, body[k], v)
				}
			}
		})
	}
}

// TestAuthMiddleware_RFCAFTenantToken drives the full RFC AF posture through
// the real middleware: a substrate:tenant token is ADMITTED on the
// tenant-confined def + hook plane and (RFC AG Phase 2) may OPEN an MCP session
// on /v1/_mcp, but is REFUSED (403) on the operator plane (token minting,
// runtime admin). Inside an MCP session the per-tool gate still withholds the
// admin-only meta-tools — covered by the internal/api/mcp tool-gate tests.
func TestAuthMiddleware_RFCAFTenantToken(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	seedToken(t, st, "lct_tenant", "jobember", "svc", []string{auth.ScopeTenant}, time.Time{})

	admitted := []struct{ method, path string }{
		{"POST", "/v1/_agentdef"}, // def authoring — confined
		{"GET", "/v1/_agentdef/names"},
		{"POST", "/v1/_hookdef"},          // hook definitions — confined like agentdef
		{"POST", "/v1/_mcpserverdef"},     // dynamic MCP ingestion — confined
		{"POST", "/v1/_mcp"},              // RFC AG Phase 2: may OPEN an MCP session
		{"POST", "/v1/_operatortokendef"}, // its own tenant's scrape tokens (the tool confines)
	}
	for _, c := range admitted {
		var reached bool
		h := s.authMiddleware(passthroughHandler(&reached))
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Header.Set("Authorization", "Bearer lct_tenant")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if !reached || rec.Code == http.StatusForbidden {
			t.Errorf("substrate:tenant on %s %s: code=%d reached=%v, want admitted", c.method, c.path, rec.Code, reached)
		}
	}

	refused := []struct{ method, path string }{
		{"GET", "/v1/_operatortokendef/names"}, // every token's name — operator-only
		{"POST", "/v1/_pause"},                 // runtime admin
	}
	for _, c := range refused {
		var reached bool
		h := s.authMiddleware(passthroughHandler(&reached))
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Header.Set("Authorization", "Bearer lct_tenant")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || reached {
			t.Errorf("substrate:tenant on %s %s: code=%d reached=%v, want 403 + not reached", c.method, c.path, rec.Code, reached)
		}
	}
}

// runMW drives a (method, path) through the real authMiddleware with the given
// bearer, returning whether the inner handler was reached + the status code.
func runMW(t *testing.T, s *Server, method, path, token string) (reached bool, code int) {
	t.Helper()
	h := s.authMiddleware(passthroughHandler(&reached))
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return reached, rec.Code
}

// TestTenantMemberAccessible: the RFC CB member-access predicate — every
// ScopeTenant collaboration/data route opens; the operator-control carve-outs,
// the ScopeAdmin routes, and the non-tenant routes do not.
func TestTenantMemberAccessible(t *testing.T) {
	open := []struct{ method, path string }{
		{"GET", "/v1/_library/agents"}, {"POST", "/v1/_agentdef"}, {"GET", "/v1/_agentdef/names"},
		{"POST", "/v1/_hookdef"}, {"GET", "/v1/_hookdef/names"},
		{"POST", "/v1/_document"}, {"POST", "/v1/_path"}, {"POST", "/v1/_credentialdef"},
		{"GET", "/v1/_memory/scopes"}, {"POST", "/v1/_memory/search"}, {"GET", "/v1/_schedules/list-all"},
		{"GET", "/v1/_channels"}, {"POST", "/v1/_channels"}, {"GET", "/v1/_ontology"},
		{"GET", "/v1/_usage"}, {"GET", "/v1/_routing"}, {"GET", "/v1/_models"}, {"GET", "/v1/_retention"},
		{"GET", "/v1/_volumes"}, {"POST", "/v1/_mcp"}, {"GET", "/v1/_resident"}, {"GET", "/v1/_limits"}, {"GET", "/v1/_walk_groups"},
	}
	for _, c := range open {
		if !tenantMemberAccessible(c.method, c.path) {
			t.Errorf("tenantMemberAccessible(%s %s) = false, want true (opened)", c.method, c.path)
		}
	}
	closed := []struct{ method, path string }{
		{"POST", "/v1/_users"}, {"PATCH", "/v1/_users/alice"}, {"DELETE", "/v1/_users/alice"},
		{"POST", "/v1/_users/alice/tokens"}, {"POST", "/v1/_erasure"}, {"GET", "/v1/_erasure"},
		{"PUT", "/v1/_limits"}, {"DELETE", "/v1/_limits"}, {"PUT", "/v1/_walk_groups"}, {"DELETE", "/v1/_walk_groups"}, {"POST", "/v1/_crypto"},
		{"POST", "/v1/_operatortokendef"}, {"GET", "/v1/_tenants"}, {"POST", "/v1/_pause"},
		{"POST", "/v1/_memory/repair-tenant"}, {"POST", "/v1/runs"}, {"GET", "/v1/_me"},
		{"GET", "/v1/_audit"},
	}
	for _, c := range closed {
		if tenantMemberAccessible(c.method, c.path) {
			t.Errorf("tenantMemberAccessible(%s %s) = true, want false", c.method, c.path)
		}
	}
}

// TestAuthMiddleware_RFCCBMember drives the RFC CB gate through the real
// middleware: a NON-ISOLATED user token (a tenant member — runs:*/channel:*, no
// substrate:tenant) is ADMITTED on the member-accessible tenant surfaces and
// REFUSED on the operator-control carve-outs; an ISOLATED token (substrate:user)
// is refused on every one of them — the isolation floor.
func TestAuthMiddleware_RFCCBMember(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	member := []string{auth.ScopeRunsCreate, auth.ScopeRunsRead, auth.ScopeChannelPublish, auth.ScopeChannelRead}
	seedToken(t, st, "lct_member", "acme", "alice", member, time.Time{})
	seedToken(t, st, "lct_isolated", "acme", "bob", []string{auth.ScopeUser}, time.Time{})

	admitted := []struct{ method, path string }{
		{"GET", "/v1/_library/agents"}, {"POST", "/v1/_agentdef"}, {"POST", "/v1/_hookdef"}, {"POST", "/v1/_document"},
		{"POST", "/v1/_path"}, {"GET", "/v1/_memory/scopes"}, {"POST", "/v1/_memory/search"},
		{"GET", "/v1/_schedules/list-all"}, {"POST", "/v1/_channels"}, {"GET", "/v1/_ontology"},
		{"POST", "/v1/_credentialdef"}, {"GET", "/v1/_usage"}, {"GET", "/v1/_routing"},
		{"GET", "/v1/_limits"}, {"GET", "/v1/_walk_groups"}, {"GET", "/v1/_volumes"}, {"POST", "/v1/_mcp"}, {"GET", "/v1/_resident"},
	}
	for _, c := range admitted {
		reached, code := runMW(t, s, c.method, c.path, "lct_member")
		if !reached || code == http.StatusForbidden {
			t.Errorf("member on %s %s: code=%d reached=%v, want admitted", c.method, c.path, code, reached)
		}
	}

	refused := []struct{ method, path string }{
		{"POST", "/v1/_users"}, {"PATCH", "/v1/_users/alice"}, {"POST", "/v1/_users/alice/tokens"},
		{"POST", "/v1/_erasure"}, {"PUT", "/v1/_limits"}, {"DELETE", "/v1/_limits"}, {"PUT", "/v1/_walk_groups"}, {"DELETE", "/v1/_walk_groups"},
		{"POST", "/v1/_operatortokendef"}, {"POST", "/v1/_pause"},
		{"GET", "/v1/_tenants"}, {"POST", "/v1/_crypto"}, {"GET", "/v1/_audit"},
	}
	for _, c := range refused {
		reached, code := runMW(t, s, c.method, c.path, "lct_member")
		if code != http.StatusForbidden || reached {
			t.Errorf("member on %s %s: code=%d reached=%v, want 403", c.method, c.path, code, reached)
		}
	}

	// The isolation floor: an isolated token is refused on every member surface —
	// EXCEPT the RFC CN user self-service routes, where an isolated substrate:user
	// user IS admitted so it can manage its OWN scope=user tokens: POST
	// /v1/_credentialdef (the handler confines it to scope=user) and POST /v1/_mcp
	// (the per-tool gate confines the session to the credentialdef meta-tool).
	rfcCNSelfService := func(method, path string) bool {
		return method == "POST" && (path == "/v1/_credentialdef" || path == "/v1/_mcp")
	}
	for _, c := range admitted {
		reached, code := runMW(t, s, c.method, c.path, "lct_isolated")
		if rfcCNSelfService(c.method, c.path) {
			if !reached || code == http.StatusForbidden {
				t.Errorf("isolated on %s %s: code=%d reached=%v, want ADMITTED (RFC CN self-service)", c.method, c.path, code, reached)
			}
			continue
		}
		if code != http.StatusForbidden || reached {
			t.Errorf("isolated on %s %s: code=%d reached=%v, want 403 (floor)", c.method, c.path, code, reached)
		}
	}
}

func TestAuthMiddleware_StampsPrincipalAndAllowsScopedRoute(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	seedToken(t, st, "lct_creator", "acme", "alice", []string{auth.ScopeRunsCreate}, time.Time{})

	var gotTenant, gotSubject string
	h := s.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := auth.PrincipalFromContext(r.Context()); ok {
			gotTenant, gotSubject = p.TenantID, p.Subject
		}
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest("POST", "/v1/runs", nil)
	req.Header.Set("Authorization", "Bearer lct_creator")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if gotTenant != "acme" || gotSubject != "alice" {
		t.Errorf("principal in ctx = (%q,%q), want (acme,alice)", gotTenant, gotSubject)
	}
}

func TestAuthMiddleware_401UnknownToken(t *testing.T) {
	s, _ := tokenAuthServer(t, "legacy")
	var reached bool
	h := s.authMiddleware(passthroughHandler(&reached))
	req := httptest.NewRequest("GET", "/v1/agents/x", nil)
	req.Header.Set("Authorization", "Bearer lct_unknown")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || reached {
		t.Errorf("status = %d reached = %v, want 401 + not reached", rec.Code, reached)
	}
}

func TestApplyPrincipal_OverridesWireAndFallsBack(t *testing.T) {
	s, _ := tokenAuthServer(t, "legacy")
	// With a principal, the wire tenant/user are ignored.
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "alice"})
	tenant, subject := s.applyPrincipal(ctx, "forged-tenant", "forged-bob")
	if tenant != "acme" || subject != "alice" {
		t.Errorf("override = (%q,%q), want (acme,alice) — wire claims must be ignored", tenant, subject)
	}
	// Without a principal (open / un-authed), the wire values pass through.
	tenant, subject = s.applyPrincipal(context.Background(), "wire-t", "wire-u")
	if tenant != "wire-t" || subject != "wire-u" {
		t.Errorf("no-principal = (%q,%q), want the wire values", tenant, subject)
	}
}

// F18: under the legacy LOOMCYCLE_AUTH_TOKEN (single-operator, no-boundary), the
// caller-asserted wire user_id must be HONORED, not clobbered to the placeholder
// "default" — otherwise every spawn_run / POST /v1/runs is scoped to "default"
// (broken per-user fairness, memory/channel scope, attribution). A REAL
// OperatorTokenDef principal keeps the strict override —
// TestApplyPrincipal_OverridesWireAndFallsBack pins that (its principal has
// Legacy=false), so the security boundary is unchanged.
func TestApplyPrincipal_LegacyHonorsWireUserID(t *testing.T) {
	s, _ := tokenAuthServer(t, "legacy")
	legacy := auth.Principal{TenantID: "default", Subject: "default", Scopes: []string{auth.ScopeAdmin}, Legacy: true}
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), legacy)

	// Caller asserts user_id → honored; tenant stays the legacy default even if
	// a wire tenant is supplied (tenant routing is a real isolation axis).
	if tenant, subject := s.applyPrincipal(ctx, "ignored-tenant", "exp1"); tenant != "default" || subject != "exp1" {
		t.Errorf("legacy+wire = (%q,%q), want (default,exp1)", tenant, subject)
	}

	// No wire user_id → falls back to the placeholder subject.
	if tenant, subject := s.applyPrincipal(ctx, "", ""); tenant != "default" || subject != "default" {
		t.Errorf("legacy+empty = (%q,%q), want (default,default)", tenant, subject)
	}
}

// TestResolvePrincipal_DeclaredPrincipal drives the full bearer resolver through
// RFC AO's added step: a config-declared principal resolves to its
// (tenant, subject, scopes); the minted substrate (step 1) and the legacy
// fallback (step 3) still resolve to their own principals — the declared step
// sits between them and only matches its own secret. Fail-before: remove the
// MatchDeclared block in resolvePrincipalUncached and the declared bearer falls
// through to legacy (≠ its value) → unresolved.
func TestResolvePrincipal_DeclaredPrincipal(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy-secret")
	s.cfg().ResolvedPrincipals = []auth.DeclaredPrincipal{
		{Secret: "lct_marketing", Principal: auth.Principal{TenantID: "acme", Subject: "marketing", Scopes: []string{auth.ScopeTenant}, TokenDefID: "cfg:marketing"}},
	}
	// A minted def whose token value differs from the declared one.
	seedToken(t, st, "lct_minted", "beta", "svc", []string{auth.ScopeRunsCreate}, time.Time{})

	// Declared bearer → its own principal (non-legacy).
	if p, ok := s.resolvePrincipal(context.Background(), "lct_marketing"); !ok || p.TenantID != "acme" || p.Subject != "marketing" || p.Legacy {
		t.Errorf("declared resolve = (%+v, %v), want acme/marketing non-legacy", p, ok)
	}
	// Minted def still resolves (precedence step 1, unaffected).
	if p, ok := s.resolvePrincipal(context.Background(), "lct_minted"); !ok || p.TenantID != "beta" || p.Subject != "svc" {
		t.Errorf("minted resolve = (%+v, %v), want beta/svc", p, ok)
	}
	// Legacy token still resolves (precedence step 3; declared is tried first
	// but only matches its own secret).
	if p, ok := s.resolvePrincipal(context.Background(), "legacy-secret"); !ok || !p.Legacy {
		t.Errorf("legacy resolve = (%+v, %v), want the legacy principal", p, ok)
	}
	// Unknown bearer → unresolved.
	if _, ok := s.resolvePrincipal(context.Background(), "lct_unknown"); ok {
		t.Error("unknown bearer must not resolve")
	}
}

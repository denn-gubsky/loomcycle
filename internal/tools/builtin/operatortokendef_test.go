package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

const testPepper = "test-pepper-xyz"

func operatorTokenDefFixture(t *testing.T) (*OperatorTokenDef, context.Context, teststore.Store, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	tool := &OperatorTokenDef{Store: s, Hasher: auth.NewTokenHasher(testPepper, "", ""), Audit: audit.NopSink{}}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_admin", UserID: "ops"})
	ctx = tools.WithOperatorTokenDefPolicy(ctx, tools.OperatorTokenDefPolicyValue{Admin: true})
	return tool, ctx, s, func() { _ = s.Close() }
}

func mustOp(t *testing.T, tool *OperatorTokenDef, ctx context.Context, in string) map[string]any {
	t.Helper()
	res, err := tool.Execute(ctx, json.RawMessage(in))
	if err != nil {
		t.Fatalf("Execute(%s): %v", in, err)
	}
	if res.IsError {
		t.Fatalf("Execute(%s) refused: %s", in, res.Text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("decode result %q: %v", res.Text, err)
	}
	return out
}

// Retiring the last admin-scoped token with no other admin credential would
// leave nobody able to manage tokens, and with no legacy secret either the
// server would fall into unauthenticated open mode: a silent fail-open.
func TestOperatorTokenDef_TheLastAdminTokenIsRetiredOnlyBesideAnotherAdmin(t *testing.T) {
	yes := func() bool { return true }
	for _, tc := range []struct {
		rule    string
		scope   string
		beside  func(t *testing.T, tool *OperatorTokenDef, ctx context.Context)
		refused bool
	}{
		{"alone", auth.ScopeAdmin, func(*testing.T, *OperatorTokenDef, context.Context) {}, true},
		{"beside another admin token", auth.ScopeAdmin, func(t *testing.T, tool *OperatorTokenDef, ctx context.Context) {
			mustOp(t, tool, ctx, `{"op":"create","name":"ops2","tenant_id":"acme","scopes":["substrate:admin"]}`)
		}, false},
		{"beside the legacy secret", auth.ScopeAdmin, func(_ *testing.T, tool *OperatorTokenDef, _ context.Context) { tool.LegacyTokenSet = yes }, false},
		// RFC ES F2: a config principal holding substrate:admin.
		{"beside an admin principal", auth.ScopeAdmin, func(_ *testing.T, tool *OperatorTokenDef, _ context.Context) { tool.AdminPrincipalDeclared = yes }, false},
		{"not an admin token", auth.ScopeRunsCreate, func(*testing.T, *OperatorTokenDef, context.Context) {}, false},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			tool, ctx, _, cleanup := operatorTokenDefFixture(t)
			defer cleanup()
			mustOp(t, tool, ctx, `{"op":"create","name":"ops","tenant_id":"acme","scopes":["`+tc.scope+`"]}`)
			tc.beside(t, tool, ctx)
			res := execRaw(t, tool, ctx, `{"op":"retire","name":"ops"}`)
			if tc.refused {
				wantRefused(t, res, "the retire", "last admin-scoped token")
			} else if res.IsError {
				t.Errorf("refused: %s", res.Text)
			}
		})
	}
}

// An admin-scoped row that cannot authenticate under the configured pepper
// (here a derived-pepper form while an explicit pepper is set) is not an admin
// token the operator still has: it must not let the last usable one be
// retired.
func TestOperatorTokenDef_RetireLastAdmin_UnusableAdminRowDoesNotCount(t *testing.T) {
	tool, ctx, s, cleanup := operatorTokenDefFixture(t) // explicit pepper, LegacyTokenSet=false
	defer cleanup()
	mustOp(t, tool, ctx, `{"op":"create","name":"ops","tenant_id":"acme","subject":"ops","scopes":["substrate:admin"]}`)
	if _, err := s.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
		DefID: "def_tagged", Name: "tagged", TenantID: "acme", Subject: "tagged",
		TokenHash:     auth.NewTokenHasher("", "some-derived-pepper", "").Hash("lct_x"),
		AllowedScopes: []string{auth.ScopeAdmin},
	}); err != nil {
		t.Fatal(err)
	}
	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"retire","name":"ops"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Text, "last admin-scoped token") {
		t.Fatalf("retiring the last usable admin token was allowed: is_error=%v text=%q", res.IsError, res.Text)
	}
}

func TestOperatorTokenDef_CreateMintsTokenOnceAndStoresPepperedHash(t *testing.T) {
	tool, ctx, s, cleanup := operatorTokenDefFixture(t)
	defer cleanup()

	out := mustOp(t, tool, ctx, `{"op":"create","name":"alice","tenant_id":"acme","subject":"alice","scopes":["runs:create","runs:read"]}`)
	plaintext, _ := out["token"].(string)
	if !strings.HasPrefix(plaintext, "lct_") {
		t.Fatalf("token %q lacks lct_ prefix", plaintext)
	}
	if sfx, _ := out["token_suffix"].(string); len(sfx) != 6 {
		t.Errorf("token_suffix = %q, want 6 chars", sfx)
	}
	defID, _ := out["def_id"].(string)
	if defID == "" {
		t.Fatal("no def_id in create response")
	}

	// The stored hash must equal SHA-256(pepper‖plaintext) — and the
	// plaintext is NOT stored.
	row, err := s.OperatorTokenDefGet(ctx, defID)
	if err != nil {
		t.Fatalf("store get: %v", err)
	}
	if row.TokenHash != auth.HashToken(testPepper, plaintext) {
		t.Errorf("stored hash does not match SHA-256(pepper‖token)")
	}
	if row.TokenHash == auth.HashToken("", plaintext) {
		t.Errorf("hash is NOT peppered (matches empty-pepper hash) — stolen-dump protection is absent")
	}
	if strings.Contains(row.TokenHash, plaintext) {
		t.Errorf("plaintext leaked into the stored hash")
	}

	// get must never re-expose the secret.
	got := mustOp(t, tool, ctx, `{"op":"get","def_id":"`+defID+`"}`)
	if _, ok := got["token"]; ok {
		t.Errorf("get response must not carry the token plaintext")
	}
	if _, ok := got["token_hash"]; ok {
		t.Errorf("get response must not carry the token hash")
	}
}

func TestOperatorTokenDef_RequiresAdmin(t *testing.T) {
	tool, _, _, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	// ctx WITHOUT the admin policy.
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_agent"})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"list","name":"x"}`))
	if !res.IsError || !strings.Contains(res.Text, "operator-admin") {
		t.Errorf("non-admin caller should be refused; got %s", res.Text)
	}
}

func TestOperatorTokenDef_CopyFromEnvImportsExistingSecret(t *testing.T) {
	tool, ctx, s, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	// Migration: bind the existing LOOMCYCLE_AUTH_TOKEN ("legacy-secret")
	// as an admin token instead of minting.
	out := mustOp(t, tool, ctx, `{"op":"create","name":"ops","tenant_id":"default","subject":"ops","import_token":"legacy-secret"}`)
	if out["imported"] != true {
		t.Errorf("response should mark imported=true; got %v", out["imported"])
	}
	if _, ok := out["token"]; ok {
		t.Error("import must NOT echo a plaintext token")
	}
	// The stored hash must be the hash of the imported secret, so the env
	// token now resolves to this principal.
	defID := out["def_id"].(string)
	row, err := s.OperatorTokenDefGet(ctx, defID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row.TokenHash != auth.HashToken(testPepper, "legacy-secret") {
		t.Error("imported token_hash must equal SHA-256(pepper‖legacy-secret)")
	}
}

// ⚠️ THIS TEST USED TO ASSERT THE DEFECT: that an omitted scope list mints
// [substrate:admin]. It does not any more, because that made the failure mode
// of every mistake MAXIMUM PRIVILEGE — and self-locking, since one admin def
// disables the legacy LOOMCYCLE_AUTH_TOKEN login.
//
// Hit live on 2026-09-21: a caller sent `allowed_scopes` (what the RESPONSE and
// the stored column call the list), json.Unmarshal dropped the unknown key, and
// three tenant tokens came back as admin — two of them locking their deployment
// out of its own API.
func TestOperatorTokenDef_OmittedScopesIsRefusedNotEscalated(t *testing.T) {
	tool, ctx, _, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"root","tenant_id":"default"}`))
	if !res.IsError {
		t.Fatalf("an omitted scope list minted a token instead of being refused: %s", res.Text)
	}
	// The error has to carry the fix, not just the fault: this is the message
	// an operator reads at the moment they cannot mint anything.
	for _, want := range []string{"scopes", auth.ScopeAdmin, "LOOMCYCLE_AUTH_TOKEN"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("refusal does not mention %q — an operator cannot act on it:\n%s", want, res.Text)
		}
	}
}

// THE REPORTED INCIDENT, in one call. `allowed_scopes` is not an unreasonable
// guess — it is what the response echoes and what the column is named — and it
// used to be dropped in silence and replaced with admin.
func TestOperatorTokenDef_TheWrongScopeKeyIsRefusedWithTheRightOne(t *testing.T) {
	tool, ctx, _, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	res, _ := tool.Execute(ctx, json.RawMessage(
		`{"op":"create","name":"bench","tenant_id":"acme","allowed_scopes":["substrate:tenant"]}`))
	if !res.IsError {
		t.Fatalf("a mis-named scope key still minted a token: %s", res.Text)
	}
	if !strings.Contains(res.Text, "allowed_scopes") || !strings.Contains(res.Text, `"scopes"`) {
		t.Errorf("the refusal names neither the wrong key nor the right one:\n%s", res.Text)
	}
	// And nothing was created — a refused mint must not leave a def behind.
	if _, err := tool.Store.OperatorTokenDefGetCurrentByName(ctx, "bench"); err == nil {
		t.Error("a refused mint created a def anyway")
	}
}

// The one carve-out: binding the legacy LOOMCYCLE_AUTH_TOKEN means "this IS the
// admin token", and the migration cannot ask the operator to say so twice.
func TestOperatorTokenDef_ImportKeepsTheAdminDefault(t *testing.T) {
	tool, ctx, _, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	out := mustOp(t, tool, ctx,
		`{"op":"create","name":"legacy","tenant_id":"default","import_token":"legacy-secret-value"}`)
	scopes, _ := out["allowed_scopes"].([]any)
	if len(scopes) != 1 || scopes[0] != auth.ScopeAdmin {
		t.Errorf("import_token scopes = %v, want [%s] — the migration path still needs the default",
			scopes, auth.ScopeAdmin)
	}
}

// auth:manage is a website's cross-tenant user management (RFC FA D16),
// metrics:read a scraper's, workers:attach a workspace worker's. Mixed into a
// wider token, the file each lives in would carry that token's reach.
func TestOperatorTokenDef_AMachinesScopeIsMintedAlone(t *testing.T) {
	tool, ctx, _, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	for i, scope := range []string{auth.ScopeAuthManage, auth.ScopeMetricsRead, auth.ScopeWorkersAttach} {
		call := func(name, scopes string) string {
			return fmt.Sprintf(`{"op":"create","name":"%s%d","tenant_id":"t","scopes":[%s]}`, name, i, scopes)
		}
		wantRefused(t, execRaw(t, tool, ctx, call("mixed", `"`+scope+`","runs:read"`)), scope+" beside runs:read", "only scope")
		if out := mustOp(t, tool, ctx, call("alone", `"`+scope+`"`)); out["token"] == nil || out["token"] == "" {
			t.Errorf("%s alone: no token minted: %v", scope, out)
		}
	}
}

// What an admin's create may not mint. Nothing is stored for any of them.
func TestOperatorTokenDef_CreateRefusals(t *testing.T) {
	tool, ctx, st, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	const run = `"tenant_id":"acme","scopes":["runs:create"]`
	for _, tc := range []struct{ rule, fields, mentions string }{
		{"unknown scope", `"tenant_id":"t","scopes":["runs:create","make-coffee"]`, "make-coffee"},
		// The last admin token running out locks the deployment out on a date.
		{"an admin token that expires", `"tenant_id":"acme","scopes":["substrate:admin"],"ttl_seconds":600`, "ttl_seconds"},
		{"no lifetime", run + `,"ttl_seconds":0`, "ttl_seconds"},
		{"negative lifetime", run + `,"ttl_seconds":-1`, "ttl_seconds"},
		{"no agents", run + `,"agents":[]`, "agents"},
		{"malformed agent name", run + `,"agents":["has space"]`, "agents"},
		{"an admin limited to agents", `"tenant_id":"acme","scopes":["substrate:admin"],"agents":["score"]`, "agents"},
		{"overrides neither none nor a list", run + `,"overrides":"all"`, "overrides"},
		{"empty overrides", run + `,"overrides":[]`, "overrides"},
		{"unknown override", run + `,"overrides":["temperature"]`, "overrides"},
		{"zero rate", run + `,"rate":{"per_minute":0}`, "rate"},
		{"misspelled retention", run + `,"retention":"nonee"`, "retention"},
		{"surfaces without agents", run + `,"surfaces":["speech"]`, "surfaces"},
		{"tenant_metrics on a tenant token", `"tenant_id":"ops","scopes":["substrate:tenant"],"tenant_metrics":true`, "tenant_metrics"},
		{"tenant_metrics on a run token", `"tenant_id":"ops","scopes":["runs:create","runs:read"],"tenant_metrics":true`, "tenant_metrics"},
		{"worker_shared on a tenant token", `"tenant_id":"ops","scopes":["substrate:tenant"],"worker_shared":true`, "worker_shared"},
		{"worker_shared on a scrape token", `"tenant_id":"ops","scopes":["metrics:read"],"worker_shared":true`, "worker_shared"},
		{"worker_shared on a run token", `"tenant_id":"ops","scopes":["runs:create","runs:read"],"worker_shared":true`, "worker_shared"},
		{"a shared worker that is an admin", `"tenant_id":"ops","scopes":["workers:attach","substrate:admin"],"worker_shared":true`, "only scope"},
		// A tenant named after a reserved volume segment, in any case, would
		// share the shared tenant's volume tree or the run-scoped one.
		{"tenant _shared", `"tenant_id":"_shared","scopes":["runs:create"]`, "reserved"},
		{"tenant _Shared", `"tenant_id":"_Shared","scopes":["runs:create"]`, "reserved"},
		{"tenant _EPHEMERAL", `"tenant_id":"_EPHEMERAL","scopes":["runs:create"]`, "reserved"},
		// "_" starts the runtime's own names: a token holding one would be
		// recorded as the runtime itself.
		{"subject _system", run + `,"subject":"_system"`, "reserved"},
		{"any subject starting with _", run + `,"subject":"_x"`, "reserved"},
		// RFC HL B6: a principal carrying the workspace application's id could
		// pose as the application.
		{"the workspace application's subject", run + `,"subject":"` + wsspec.PublisherApp + `"`, "reserved"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			wantRefused(t, execRaw(t, tool, ctx, `{"op":"create","name":"x",`+tc.fields+`}`), tc.fields, tc.mentions)
		})
	}
	if n := countTokenRows(t, st); n != 0 {
		t.Errorf("%d rows stored by refused creates", n)
	}
	for _, subject := range []string{"alice", "a_b"} {
		if got := storedRow(t, st, mustOp(t, tool, ctx, `{"op":"create","name":"ok-`+subject+`",`+run+`,"subject":"`+subject+`"}`)).Subject; got != subject {
			t.Errorf("ordinary subject %q stored as %q", subject, got)
		}
	}
}

// What limits a token is stored with it, shown to its minter, and carried by
// a rotation: the new secret does no more than the old one.
func TestOperatorTokenDef_RestrictionsAreStoredAndSurviveRotation(t *testing.T) {
	tool, ctx, st, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	const run = `"scopes":["runs:create"]`
	one := []string{"effort"}
	for i, tc := range []struct {
		fields string
		want   auth.Restrictions
	}{
		{run, auth.Restrictions{}},
		{run + `,"agents":["score","review"]`, auth.Restrictions{Agents: []string{"score", "review"}}},
		{run + `,"agents":["chat"],"surfaces":["transcription"]`, auth.Restrictions{Agents: []string{"chat"}, Surfaces: []string{auth.SurfaceTranscription}}},
		{run + `,"overrides":"none"`, auth.Restrictions{Overrides: &auth.OverridePolicy{}}},
		{run + `,"overrides":["effort"]`, auth.Restrictions{Overrides: &auth.OverridePolicy{Allow: one}}},
		{run + `,"rate":{"per_minute":6,"burst":20}`, auth.Restrictions{Rate: &auth.RateLimit{PerMinute: 6, Burst: 20}}},
		{run + `,"retention":"none"`, auth.Restrictions{Retention: retentionmode.None}},
		{run + `,"retention":"default"`, auth.Restrictions{}},
		{`"scopes":["metrics:read"],"tenant_metrics":true`, auth.Restrictions{TenantMetrics: true}},
		{`"scopes":["workers:attach"],"worker_shared":true`, auth.Restrictions{WorkerShared: true}},
	} {
		t.Run(tc.fields, func(t *testing.T) {
			name := fmt.Sprintf("t%d", i)
			var defID string
			for _, op := range []string{"create", "rotate"} {
				call := `{"op":"create","name":"` + name + `","tenant_id":"acme",` + tc.fields + `}`
				if op == "rotate" {
					call = `{"op":"rotate","def_id":"` + defID + `"}`
				}
				out := mustOp(t, tool, ctx, call)
				defID, _ = out["def_id"].(string)
				stored := storedRow(t, st, out).RestrictionsJSON
				got, err := auth.ParseRestrictions(stored)
				if err != nil {
					t.Fatalf("%s: stored %q: %v", call, stored, err)
				}
				// Compared as JSON: "overrides":"none" has an empty list and a nil one.
				g, _ := json.Marshal(got)
				w, _ := json.Marshal(tc.want)
				if string(g) != string(w) {
					t.Errorf("%s: stored %s, want %s", call, g, w)
				}
				none := reflect.DeepEqual(tc.want, auth.Restrictions{})
				if (stored == "") != none || (out["restrictions"] == nil) != none {
					t.Errorf("%s: stored %q, answered %v", call, stored, out["restrictions"])
				}
			}
		})
	}
}

// "Acme" and "acme" are two tenants to loomcycle but ONE volume directory on
// a case-insensitive filesystem. A mint that would create the second spelling
// is refused; the existing spelling keeps minting.
func TestOperatorTokenMint_RefusesCaseFoldCollisionWithExistingTenant(t *testing.T) {
	tool, ctx, _, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	tool.ConfigTenants = []string{"globex"}
	mustOp(t, tool, ctx, `{"op":"create","name":"first","tenant_id":"acme","scopes":["runs:create"]}`)
	// A retired token's tenant still owns its volumes on disk.
	mustOp(t, tool, ctx, `{"op":"create","name":"old","tenant_id":"initech","scopes":["runs:create"]}`)
	mustOp(t, tool, ctx, `{"op":"retire","name":"old"}`)

	for _, tc := range []struct{ tenant, other string }{
		{"Acme", "acme"},       // an existing token's tenant
		{"INITECH", "initech"}, // a retired token's tenant
		{"GloBex", "globex"},   // a config principal's tenant
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"n-`+tc.tenant+`","tenant_id":"`+tc.tenant+`","scopes":["runs:create"]}`))
		if !res.IsError || !strings.Contains(res.Text, "differs only by case") || !strings.Contains(res.Text, tc.other) {
			t.Errorf("mint for tenant %q = %s, want a case-collision refusal naming %q", tc.tenant, res.Text, tc.other)
		}
	}
	// The exact spelling is the same tenant and keeps working.
	mustOp(t, tool, ctx, `{"op":"create","name":"second","tenant_id":"acme","scopes":["runs:create"]}`)
	mustOp(t, tool, ctx, `{"op":"create","name":"third","tenant_id":"globex","scopes":["runs:create"]}`)
}

// The config side of the same rule, checked at boot against minted tokens: a
// principal added AFTER a token was minted for a case-twin tenant.
func TestCheckPrincipalTenantsAgainstTokens_RefusesCaseFoldCollision(t *testing.T) {
	tool, ctx, s, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	mustOp(t, tool, ctx, `{"op":"create","name":"first","tenant_id":"acme","scopes":["runs:create"]}`)

	err := CheckPrincipalTenantsAgainstTokens(ctx, s, []string{"", "Acme"})
	if err == nil || !strings.Contains(err.Error(), "differs only by case") {
		t.Errorf("err = %v, want a case-collision error", err)
	}
	if err := CheckPrincipalTenantsAgainstTokens(ctx, s, []string{"", "acme", "globex"}); err != nil {
		t.Errorf("identical spellings: err = %v, want nil", err)
	}
}

// A tenant whose only tokens are per-user ones, under a name another tenant
// minted later, is still a known tenant. The names listing merged rows by
// name and kept the newest row's tenant, so such a tenant was missing and its
// case-twin passed the check.
func TestCheckPrincipalTenantsAgainstTokens_SeesATenantBehindASharedUserTokenName(t *testing.T) {
	_, ctx, s, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	base := time.Now().Add(-time.Hour)
	for i, tenant := range []string{"acme", "zeta"} {
		if _, err := s.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
			DefID: fmt.Sprintf("ot-shared-%d", i), Name: "u-alice", TenantID: tenant, Subject: "alice",
			TokenHash: fmt.Sprintf("h-shared-%d", i), AllowedScopes: []string{"runs:read"},
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatalf("seed %s: %v", tenant, err)
		}
	}
	err := CheckPrincipalTenantsAgainstTokens(ctx, s, []string{"Acme"})
	if err == nil || !strings.Contains(err.Error(), "differs only by case") {
		t.Errorf("err = %v, want a case-collision error against acme", err)
	}
}

func TestOperatorTokenDef_RefusesDuplicateLiveName(t *testing.T) {
	tool, ctx, _, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	mustOp(t, tool, ctx, `{"op":"create","name":"dup","tenant_id":"t","scopes":["runs:create"]}`)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"dup","tenant_id":"t","scopes":["runs:create"]}`))
	if !res.IsError || !strings.Contains(res.Text, "rotate") {
		t.Errorf("second create on a live name should refuse and suggest rotate; got %s", res.Text)
	}
}

func TestOperatorTokenDef_RotateMintsNewTokenAndGracesPrior(t *testing.T) {
	tool, ctx, s, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	c1 := mustOp(t, tool, ctx, `{"op":"create","name":"svc","tenant_id":"acme","scopes":["runs:create"]}`)
	tok1 := c1["token"].(string)
	prior := c1["def_id"].(string)

	c2 := mustOp(t, tool, ctx, `{"op":"rotate","name":"svc"}`)
	tok2 := c2["token"].(string)
	if tok1 == tok2 {
		t.Fatal("rotate returned the same token")
	}
	if c2["rotated_from"] != prior {
		t.Errorf("rotated_from = %v, want %s", c2["rotated_from"], prior)
	}
	if _, ok := c2["prior_retires_at"].(string); !ok {
		t.Error("rotate response missing prior_retires_at (grace window)")
	}
	// The prior row now has a future retired_at; the new row is current.
	priorRow, _ := s.OperatorTokenDefGet(ctx, prior)
	if priorRow.RetiredAt.IsZero() {
		t.Error("prior token should have a retired_at set after rotate")
	}
	cur, err := s.OperatorTokenDefGetCurrentByName(ctx, "svc")
	if err != nil || cur.DefID == prior {
		t.Errorf("current-by-name should be the NEW token after rotate (err=%v)", err)
	}
	// Rotation preserves the principal + scopes.
	if cur.TenantID != "acme" || len(cur.AllowedScopes) != 1 || cur.AllowedScopes[0] != "runs:create" {
		t.Errorf("rotate did not preserve principal/scopes: %+v", cur)
	}
	// History lists both.
	list := mustOp(t, tool, ctx, `{"op":"list","name":"svc"}`)
	if toks, _ := list["tokens"].([]any); len(toks) != 2 {
		t.Errorf("list should show 2 tokens after one rotate; got %d", len(toks))
	}
}

func TestOperatorTokenDef_RetireImmediate(t *testing.T) {
	tool, ctx, s, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	// Non-admin scope so the no-fail-open guard (which protects the LAST
	// admin token under no legacy fallback) doesn't apply — this test is
	// about retire taking effect immediately, not the admin-count guard.
	c := mustOp(t, tool, ctx, `{"op":"create","name":"temp","tenant_id":"t","scopes":["runs:create"]}`)
	defID := c["def_id"].(string)
	mustOp(t, tool, ctx, `{"op":"retire","name":"temp"}`)
	if _, err := s.OperatorTokenDefGetCurrentByName(ctx, "temp"); err == nil {
		t.Error("retired name should have no current token")
	}
	row, _ := s.OperatorTokenDefGet(ctx, defID)
	if row.RetiredAt.IsZero() {
		t.Error("retire should set retired_at")
	}
}

// ttl_seconds on create gives the token a fixed end, shown on the row.
func TestOperatorTokenDef_CreateWithTTLStoresTheExpiry(t *testing.T) {
	tool, ctx, st, cleanup := operatorTokenDefFixture(t)
	defer cleanup()

	before := time.Now()
	out := mustOp(t, tool, ctx, `{"op":"create","name":"ci","tenant_id":"acme","scopes":["runs:create"],"ttl_seconds":600}`)
	if out["expires_at"] == nil || out["expired"] != false {
		t.Fatalf("create response = %v, want expires_at and expired=false", out)
	}
	row, err := st.OperatorTokenDefGet(ctx, out["def_id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if d := row.ExpiresAt.Sub(before); d < 599*time.Second || d > 601*time.Second {
		t.Errorf("stored expiry is %s after the create, want ten minutes", d)
	}
	plain := mustOp(t, tool, ctx, `{"op":"create","name":"forever","tenant_id":"acme","scopes":["runs:create"]}`)
	if _, has := plain["expires_at"]; has {
		t.Errorf("a create without ttl_seconds carries expires_at: %v", plain)
	}
}

// RFC EY §8: a rotation replaces the secret, not the authority mode — an
// inherit token rotated by def_id stays inherit, so it does not freeze the
// scopes its user held at mint.
func TestOperatorTokenDef_RotateKeepsTheAuthorityMode(t *testing.T) {
	tool, ctx, st, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
		DefID: "def_inh", Name: "u-alice", TenantID: "acme", Subject: "alice", TokenHash: "h-inh",
		AllowedScopes: []string{"substrate:user"}, Authority: auth.AuthorityInherit,
	}); err != nil {
		t.Fatal(err)
	}
	rotated := mustOp(t, tool, ctx, `{"op":"rotate","def_id":"def_inh"}`)
	if rotated["authority"] != auth.AuthorityInherit {
		t.Errorf("rotate response authority = %v, want inherit", rotated["authority"])
	}
	next, err := st.OperatorTokenDefGet(ctx, rotated["def_id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if next.Authority != auth.AuthorityInherit {
		t.Errorf("rotated token authority = %q, want inherit", next.Authority)
	}
}

// Rotating a token that has already run out would mint one dead on arrival.
func TestOperatorTokenDef_RotateOfAnExpiredTokenIsRefused(t *testing.T) {
	tool, ctx, st, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
		DefID: "def_dead", Name: "dead", TenantID: "acme", Subject: "s", TokenHash: "h-dead",
		AllowedScopes: []string{"runs:create"}, ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"rotate","def_id":"def_dead"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Text, "expired") {
		t.Errorf("rotate of an expired token: is_error=%v text=%q, want a refusal", res.IsError, res.Text)
	}
	// Its name is free again: an expired token is not the name's live one.
	mustOp(t, tool, ctx, `{"op":"create","name":"dead","tenant_id":"acme","scopes":["runs:create"]}`)
}

// RFC FA §7: a gate-issued token is one login's; rotating it would mint a
// token no gate vouched for, so it is refused and the row stays as it was.
func TestOperatorTokenDef_RotateOfAGateIssuedTokenIsRefused(t *testing.T) {
	tool, ctx, st, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
		DefID: "def_gate", Name: "u-gate-google", TenantID: "acme", Subject: "google:1", TokenHash: "h-gate",
		AllowedScopes: []string{"runs:create"}, ExpiresAt: time.Now().Add(time.Hour), IssuedByGate: "google",
	}); err != nil {
		t.Fatal(err)
	}
	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"rotate","def_id":"def_gate"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Text, "auth gate") {
		t.Fatalf("rotate of a gate-issued token: is_error=%v text=%q", res.IsError, res.Text)
	}
	if row, _ := st.OperatorTokenDefGet(ctx, "def_gate"); !row.RetiredAt.IsZero() {
		t.Fatal("the refused rotation retired the token")
	}
}

// Names behind the per-user prefix are written by tenant operators and repeat
// across tenants, so the operator tool neither creates there nor acts by name
// there: "the current token named u-alice" is whichever tenant minted last.
func TestOperatorTokenDef_StaysOutOfThePerUserTokenNamespace(t *testing.T) {
	tool, ctx, st, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	for _, tenant := range []string{"t1", "t2"} {
		if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
			DefID: "def_" + tenant, Name: "u-alice", TenantID: tenant, Subject: "alice",
			TokenHash: "h-" + tenant, AllowedScopes: []string{auth.ScopeUser},
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	for _, in := range []string{
		`{"op":"create","name":"u-new","tenant_id":"acme","scopes":["runs:create"]}`,
		`{"op":"rotate","name":"u-alice"}`,
		`{"op":"retire","name":"u-alice"}`,
	} {
		res, err := tool.Execute(ctx, json.RawMessage(in))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || !strings.Contains(res.Text, "per-user") {
			t.Errorf("%s: is_error=%v text=%q, want a refusal", in, res.IsError, res.Text)
		}
	}
	for _, id := range []string{"def_t1", "def_t2"} {
		if row, _ := st.OperatorTokenDefGet(ctx, id); !row.RetiredAt.IsZero() {
			t.Errorf("%s was retired by a by-name operation", id)
		}
	}
	// By def_id the operator still reaches exactly the token it names.
	mustOp(t, tool, ctx, `{"op":"retire","def_id":"def_t1"}`)
	if row, _ := st.OperatorTokenDefGet(ctx, "def_t2"); !row.RetiredAt.IsZero() {
		t.Error("retiring def_t1 by id touched def_t2")
	}
}

// RFC ES D2: with a derived pepper, both mint paths (create and rotate)
// store the tagged derived hash the auth lookup computes.
func TestOperatorTokenDef_MintsUnderTheDerivedPepper(t *testing.T) {
	tool, ctx, s, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	tool.Hasher = auth.NewTokenHasher("", "derived-pepper", "")

	out := mustOp(t, tool, ctx, `{"op":"create","name":"dp","tenant_id":"acme","subject":"dp","scopes":["runs:create"]}`)
	plaintext, _ := out["token"].(string)
	defID, _ := out["def_id"].(string)
	row, err := s.OperatorTokenDefGet(ctx, defID)
	if err != nil {
		t.Fatalf("store get: %v", err)
	}
	if row.TokenHash != tool.Hasher.Hash(plaintext) || tool.Hasher.Form(row.TokenHash) != auth.FormCurrent {
		t.Errorf("create: stored hash is not the derived-pepper hash")
	}

	out = mustOp(t, tool, ctx, `{"op":"rotate","name":"dp"}`)
	plaintext, _ = out["token"].(string)
	defID, _ = out["def_id"].(string)
	row, err = s.OperatorTokenDefGet(ctx, defID)
	if err != nil {
		t.Fatalf("store get rotated: %v", err)
	}
	if row.TokenHash != tool.Hasher.Hash(plaintext) {
		t.Errorf("rotate: stored hash is not the derived-pepper hash")
	}
}

// A rotation derives the new row from the old one by copy: every field the
// rotation does not change is carried, so a field added to the row later is
// carried too instead of silently dropped.
func TestOperatorTokenDef_RotateCarriesEveryUnchangedField(t *testing.T) {
	tool, ctx, st, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	created := mustOp(t, tool, ctx, `{"op":"create","name":"ci","tenant_id":"acme","scopes":["runs:create"],"ttl_seconds":600}`)
	orig, _ := st.OperatorTokenDefGet(ctx, created["def_id"].(string))
	time.Sleep(5 * time.Millisecond) // an expiry counted again from the rotation would differ
	rotated := mustOp(t, tool, ctx, `{"op":"rotate","name":"ci"}`)
	next, err := st.OperatorTokenDefGet(ctx, rotated["def_id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if next.Name != orig.Name || next.TenantID != orig.TenantID || next.Subject != orig.Subject ||
		strings.Join(next.AllowedScopes, ",") != strings.Join(orig.AllowedScopes, ",") ||
		next.RestrictionsJSON != orig.RestrictionsJSON || !next.ExpiresAt.Equal(orig.ExpiresAt) ||
		next.IssuedByGate != orig.IssuedByGate || next.RotatedFrom != orig.DefID || next.TokenHash == orig.TokenHash ||
		next.DefID == orig.DefID || !next.RetiredAt.IsZero() {
		t.Fatalf("rotated row %+v does not carry %+v", next, orig)
	}
}

// A create the server refuses for want of the store-backed audit stream
// (MintNeedsAuditStream, review 2026-11-29 A-4/B-4) stores nothing and
// writes no audit record; the refusal names the fix. A rotation of an
// existing name adds no principal and is not asked.
func TestOperatorTokenDef_CreateRefusedWhenItWouldNeedTheAuditStream(t *testing.T) {
	tool, ctx, s, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	mustOp(t, tool, ctx, `{"op":"create","name":"ops","tenant_id":"acme","subject":"ops","scopes":["substrate:admin"]}`)
	sink := &recordingSink{}
	tool.Audit = sink
	var asked []string
	tool.MintNeedsAuditStream = func(_ context.Context, tenant, name string) (func(), error) {
		asked = append(asked, tenant+"/"+name)
		return nil, fmt.Errorf("set LOOMCYCLE_SECRET_KEY and restart")
	}
	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"bob","tenant_id":"acme","subject":"bob","scopes":["runs:read"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Text, "LOOMCYCLE_SECRET_KEY") {
		t.Fatalf("create = %v %q, want a refusal naming LOOMCYCLE_SECRET_KEY", res.IsError, res.Text)
	}
	if len(asked) != 1 || asked[0] != "acme/bob" {
		t.Fatalf("asked %v, want [acme/bob]", asked)
	}
	names, err := s.OperatorTokenDefListNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if n.Name == "bob" {
			t.Fatal("a refused create stored a token")
		}
	}
	if len(sink.evs) != 0 {
		t.Fatalf("a refused create wrote audit records: %+v", sink.evs)
	}
	mustOp(t, tool, ctx, `{"op":"rotate","name":"ops"}`)
	if len(asked) != 1 {
		t.Fatalf("a rotation asked the audit-stream check: %v", asked)
	}
}

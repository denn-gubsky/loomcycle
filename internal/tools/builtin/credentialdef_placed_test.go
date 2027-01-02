package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC ID part B — a credential placed for a user by an operator.

type placedAudit struct {
	mu  sync.Mutex
	evs []audit.Event
}

func (r *placedAudit) Record(e audit.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evs = append(r.evs, e)
	return nil
}

func (r *placedAudit) last(t *testing.T) audit.Event {
	t.Helper()
	evs := r.actions()
	if len(evs) == 0 {
		t.Fatal("no audit record")
	}
	return evs[len(evs)-1]
}

func (r *placedAudit) actions() []audit.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]audit.Event(nil), r.evs...)
}

type placedFixture struct {
	tool  *CredentialDef
	st    teststore.Store
	audit *placedAudit
	// admin: no principal, the operator plane (open mode, the stdio MCP).
	admin context.Context
}

const placedCreate = `{"op":"create","scope":"user","scope_id":"ana","name":"forge","value":"tok-1","allowed_urls":["https://forge.example/acme"]}`

func newPlacedFixture(t *testing.T) placedFixture {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer, err := credential.NewSealer(testKEK(), "")
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	ctx := context.Background()
	for _, u := range []store.UserRow{
		{TenantID: "tnt", Subject: "ana", AccessMode: "tenant", Status: "active", CreatedAt: time.Now()},
		{TenantID: "tnt", Subject: "pending-user", AccessMode: "tenant", Status: "pending", CreatedAt: time.Now()},
		{TenantID: "tnt", Subject: "disabled-user", AccessMode: "tenant", Status: "disabled", CreatedAt: time.Now()},
		{TenantID: "tnt", Subject: "gone", AccessMode: "tenant", Status: "disabled", CreatedAt: time.Now(), ErasedAt: time.Now()},
		{TenantID: "other", Subject: "bob", AccessMode: "tenant", Status: "active", CreatedAt: time.Now()},
	} {
		if err := st.UserCreate(ctx, u); err != nil {
			t.Fatalf("UserCreate %s: %v", u.Subject, err)
		}
	}
	rec := &placedAudit{}
	agents := map[string]bool{"tnt/orchestrator": true, "other/reviewer": true}
	tool := &CredentialDef{Engine: credential.NewEngine(st, sealer), Users: st, Audit: rec, AuthConfigured: noAuthConfigured,
		Agents:    func(_ context.Context, tenantID, name string) bool { return agents[tenantID+"/"+name] },
		AgentDefs: &AgentDef{Store: st}}
	tool.Engine.SetHoldsAgent(tool.AgentDefs.HoldsAgent)
	// ana holds the orchestrator, so its run by her may write its credentials.
	holderFixtureFamilies()[0].seed(t, st, "tnt", "orchestrator", store.DefPromoter{
		Subject: &authz.SubjectRef{TenantID: "tnt", Subject: "ana", Class: "member"}, Class: store.DefPromoterMember})
	admin := tools.WithAgentName(authz.WithMode(ctx, authz.ModeCompat), "http-admin")
	admin = tools.WithRunIdentity(admin, tools.RunIdentityValue{AgentID: "a_http-admin", UserID: "http-admin", TenantID: "tnt"})
	return placedFixture{tool: tool, st: st, audit: rec, admin: admin}
}

// tenantOp is a substrate:tenant principal of tnt, off a run.
func (f placedFixture) tenantOp() context.Context {
	ctx := tools.WithRunIdentity(f.admin, tools.RunIdentityValue{AgentID: "a_http-admin", UserID: "top", TenantID: "tnt"})
	return auth.WithPrincipal(ctx, auth.Principal{TenantID: "tnt", Subject: "top", Scopes: []string{auth.ScopeTenant}})
}

// user is ana herself: her own run (in-run) or her own off-run call.
func (f placedFixture) user(inRun bool) context.Context {
	ctx := tools.WithRunIdentity(f.admin, tools.RunIdentityValue{AgentID: "a1", UserID: "ana", TenantID: "tnt"})
	ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: "tnt", Subject: "ana", Scopes: []string{"runs:create"}})
	if inRun {
		ctx = tools.WithRunID(ctx, "run-ana")
	}
	return ctx
}

func (f placedFixture) resolve(t *testing.T, tenant, user string) string {
	t.Helper()
	res, found, err := f.tool.Engine.ResolveFor(netguard.WithPinnable(context.Background()), tenant, "", user, "forge", "https://forge.example/acme/app.git")
	if err != nil || !found {
		return ""
	}
	return res.Value
}

func notFoundRefusal(t *testing.T, what string, res tools.Result) {
	t.Helper()
	if !res.IsError || !strings.Contains(res.Text, "no user") {
		t.Errorf("%s: %s, want the not-found refusal", what, res.Text)
	}
}

func TestCredentialPlace_TenantOperatorPlacesAndTheUserResolvesItInItsOwnRun(t *testing.T) {
	f := newPlacedFixture(t)
	out, res := credExec(t, f.tool, f.tenantOp(), placedCreate)
	if res.IsError {
		t.Fatalf("placement: %s", res.Text)
	}
	if out["placed_by"] != "top" || strings.Contains(res.Text, "tok-1") {
		t.Errorf("placement result = %s, want placed_by top and no value", res.Text)
	}
	if got := f.resolve(t, "tnt", "ana"); got != "tok-1" {
		t.Errorf("ana's run resolves %q, want the placed value", got)
	}
	// Her own list, in her own run, shows who placed it.
	_, res = credExec(t, f.tool, f.user(true), `{"op":"list","scope":"user"}`)
	if res.IsError || !strings.Contains(res.Text, `"placed_by":"top"`) {
		t.Errorf("ana's own list = %s, want placed_by top", res.Text)
	}
	// The placer lists its placements' metadata, never a value.
	_, res = credExec(t, f.tool, f.tenantOp(), `{"op":"list","scope":"user","scope_id":"ana"}`)
	if res.IsError || !strings.Contains(res.Text, `"forge"`) || strings.Contains(res.Text, "tok-1") {
		t.Errorf("placer's list = %s", res.Text)
	}
	// And pending and disabled users may be placed for.
	for _, u := range []string{"pending-user", "disabled-user"} {
		body := strings.Replace(placedCreate, `"ana"`, `"`+u+`"`, 1)
		if _, res := credExec(t, f.tool, f.tenantOp(), body); res.IsError {
			t.Errorf("placement for %s: %s", u, res.Text)
		}
	}
}

func TestCredentialPlace_RefusedInsideARun(t *testing.T) {
	f := newPlacedFixture(t)
	for name, ctx := range map[string]context.Context{
		"an operator's ctx in a run": tools.WithRunID(f.tenantOp(), "run-1"),
		"an admin's ctx in a run":    tools.WithRunID(f.admin, "run-1"),
	} {
		_, res := credExec(t, f.tool, ctx, placedCreate)
		if !res.IsError || res.Error == nil || res.Error.Category != tools.CategoryPermission {
			t.Errorf("%s: %s, want a permission refusal", name, res.Text)
		}
	}
	if got := f.resolve(t, "tnt", "ana"); got != "" {
		t.Errorf("a refused in-run placement stored %q", got)
	}
}

func TestCredentialPlace_AMemberGetsTheSameNotFoundAsAnUnknownSubject(t *testing.T) {
	f := newPlacedFixture(t)
	member := auth.WithPrincipal(f.user(false), auth.Principal{TenantID: "tnt", Subject: "mia", Scopes: []string{"runs:create"}})
	isolated := auth.WithPrincipal(f.user(false), auth.Principal{TenantID: "tnt", Subject: "ivy", Scopes: []string{auth.ScopeUser}})
	_, unknown := credExec(t, f.tool, f.tenantOp(), strings.Replace(placedCreate, `"ana"`, `"nobody"`, 1))
	notFoundRefusal(t, "an unknown subject", unknown)
	for name, ctx := range map[string]context.Context{"member": member, "isolated user": isolated} {
		for _, body := range []string{placedCreate, `{"op":"delete","scope":"user","scope_id":"ana","name":"forge"}`, `{"op":"list","scope":"user","scope_id":"ana"}`} {
			_, res := credExec(t, f.tool, ctx, body)
			notFoundRefusal(t, name+" "+body, res)
			if res.Error == nil || unknown.Error == nil || res.Error.Category != unknown.Error.Category {
				t.Errorf("%s: category differs from an unknown subject's", name)
			}
		}
	}
	if got := f.resolve(t, "tnt", "ana"); got != "" {
		t.Errorf("a member's refused placement stored %q", got)
	}
}

func TestCredentialPlace_CrossTenantIsNotFoundForATenantOperatorAndAllowedForAnAdmin(t *testing.T) {
	f := newPlacedFixture(t)
	// bob is in tenant other: a tnt operator may not name him, either way.
	_, res := credExec(t, f.tool, f.tenantOp(), strings.Replace(placedCreate, `"ana"`, `"bob"`, 1))
	notFoundRefusal(t, "tenant operator naming another tenant's subject", res)
	_, res = credExec(t, f.tool, f.tenantOp(), strings.Replace(placedCreate, `"scope_id":"ana"`, `"scope_id":"bob","tenant":"other"`, 1))
	notFoundRefusal(t, "tenant operator naming another tenant", res)
	if got := f.resolve(t, "other", "bob"); got != "" {
		t.Fatalf("a refused cross-tenant placement stored %q", got)
	}
	// An admin may name any tenant.
	if _, res = credExec(t, f.tool, f.admin, strings.Replace(placedCreate, `"scope_id":"ana"`, `"scope_id":"bob","tenant":"other"`, 1)); res.IsError {
		t.Fatalf("admin placement in another tenant: %s", res.Text)
	}
	if got := f.resolve(t, "other", "bob"); got != "tok-1" {
		t.Errorf("bob resolves %q, want the admin's placement", got)
	}
}

func TestCredentialPlace_ErasedSubjectIsNotFound(t *testing.T) {
	f := newPlacedFixture(t)
	_, unknown := credExec(t, f.tool, f.tenantOp(), strings.Replace(placedCreate, `"ana"`, `"nobody"`, 1))
	_, erased := credExec(t, f.tool, f.tenantOp(), strings.Replace(placedCreate, `"ana"`, `"gone"`, 1))
	notFoundRefusal(t, "an erased subject", erased)
	if erased.Text != strings.Replace(unknown.Text, "nobody", "gone", 1) {
		t.Errorf("erased = %q, unknown = %q: want the same answer", erased.Text, unknown.Text)
	}
}

func TestCredentialPlace_NeedsAllowedURLsAndScopeUser(t *testing.T) {
	f := newPlacedFixture(t)
	for name, body := range map[string]string{
		"no allowed_urls": `{"op":"create","scope":"user","scope_id":"ana","name":"forge","value":"tok-1"}`,
		"scope tenant":    `{"op":"create","scope":"tenant","scope_id":"ana","name":"forge","value":"tok-1","allowed_urls":["https://forge.example/acme"]}`,
		"scope omitted":   `{"op":"create","scope_id":"ana","name":"forge","value":"tok-1","allowed_urls":["https://forge.example/acme"]}`,
		"a crypto key":    `{"op":"create","usage":"crypto","key_type":"hmac-sha256","scope":"user","scope_id":"ana","name":"forge","value":"x","allowed_urls":["https://forge.example/acme"]}`,
		"op rotate":       `{"op":"rotate","scope":"user","scope_id":"ana","name":"forge"}`,
	} {
		_, res := credExec(t, f.tool, f.tenantOp(), body)
		if !res.IsError || res.Error == nil || res.Error.Category != tools.CategoryValidation {
			t.Errorf("%s: %s, want a validation refusal", name, res.Text)
		}
	}
	if got := f.resolve(t, "tnt", "ana"); got != "" {
		t.Errorf("a refused placement stored %q", got)
	}
}

func TestCredentialPlace_NoSilentOverwrite(t *testing.T) {
	f := newPlacedFixture(t)
	// ana wrote "forge" herself: a placement over it is a conflict.
	if _, res := credExec(t, f.tool, f.user(false), `{"op":"create","scope":"user","name":"forge","value":"own","allowed_urls":["https://forge.example/acme"]}`); res.IsError {
		t.Fatalf("ana's own create: %s", res.Text)
	}
	_, res := credExec(t, f.tool, f.tenantOp(), placedCreate)
	if !res.IsError || !strings.Contains(res.Text, "conflict") {
		t.Errorf("placement over ana's own = %s, want conflict", res.Text)
	}
	_, res = credExec(t, f.tool, f.tenantOp(), `{"op":"delete","scope":"user","scope_id":"ana","name":"forge"}`)
	if !res.IsError || !strings.Contains(res.Text, "conflict") {
		t.Errorf("placer deleting ana's own = %s, want conflict", res.Text)
	}
	if got := f.resolve(t, "tnt", "ana"); got != "own" {
		t.Errorf("ana resolves %q after refused writes, want her own", got)
	}
}

func TestCredentialPlace_PlacerRotatesAndTheUsersOwnCreateReplacesIt(t *testing.T) {
	f := newPlacedFixture(t)
	if _, res := credExec(t, f.tool, f.tenantOp(), placedCreate); res.IsError {
		t.Fatalf("placement: %s", res.Text)
	}
	if _, res := credExec(t, f.tool, f.tenantOp(), strings.Replace(placedCreate, "tok-1", "tok-2", 1)); res.IsError {
		t.Fatalf("the placer's rotation: %s", res.Text)
	}
	if got := f.resolve(t, "tnt", "ana"); got != "tok-2" {
		t.Errorf("after rotation ana resolves %q, want tok-2", got)
	}
	// Ana's own create replaces it and clears placed_by, audited.
	out, res := credExec(t, f.tool, f.user(true), `{"op":"create","scope":"user","name":"forge","value":"own"}`)
	if res.IsError || out["placed_by"] != nil {
		t.Fatalf("ana's own create: %s", res.Text)
	}
	if got := f.resolve(t, "tnt", "ana"); got != "own" {
		t.Errorf("after her own create ana resolves %q, want own", got)
	}
	last := f.audit.last(t)
	if last.Action != "credential_place_deleted" || last.CredentialReason != "replaced_by_owner" || last.ActorSubject != "ana" || last.CredentialPlacedBy != "top" {
		t.Errorf("audit after the replacement = %+v", last)
	}
}

func TestCredentialPlace_TheUserMayDeleteAPlacedCredential(t *testing.T) {
	f := newPlacedFixture(t)
	if _, res := credExec(t, f.tool, f.tenantOp(), placedCreate); res.IsError {
		t.Fatalf("placement: %s", res.Text)
	}
	out, res := credExec(t, f.tool, f.user(true), `{"op":"delete","scope":"user","name":"forge"}`)
	if res.IsError || out["deleted"] != true {
		t.Fatalf("ana's delete: %s", res.Text)
	}
	if got := f.resolve(t, "tnt", "ana"); got != "" {
		t.Errorf("after her delete ana resolves %q", got)
	}
	last := f.audit.last(t)
	if last.Action != "credential_place_deleted" || last.CredentialReason != "deleted_by_owner" || last.ActorSubject != "ana" {
		t.Errorf("audit after the user's delete = %+v", last)
	}
}

func TestCredentialPlace_AuditsPlacementRotationAndDeletionNeverTheValue(t *testing.T) {
	f := newPlacedFixture(t)
	for _, body := range []string{
		placedCreate,
		strings.Replace(placedCreate, "tok-1", "tok-2", 1),
		`{"op":"delete","scope":"user","scope_id":"ana","name":"forge"}`,
	} {
		if _, res := credExec(t, f.tool, f.tenantOp(), body); res.IsError {
			t.Fatalf("%s: %s", body, res.Text)
		}
	}
	evs := f.audit.actions()
	want := []struct{ action, reason string }{
		{"credential_placed", "placed"},
		{"credential_placed", "rotated"},
		{"credential_place_deleted", "deleted_by_placer"},
	}
	if len(evs) != len(want) {
		t.Fatalf("audit = %+v, want %d records", evs, len(want))
	}
	for i, w := range want {
		e := evs[i]
		if e.Action != w.action || e.CredentialReason != w.reason || e.TargetTenant != "tnt" || e.TargetSubject != "ana" ||
			e.TargetName != "forge" || e.ActorSubject != "top" || e.CredentialPlacedBy != "top" {
			t.Errorf("audit[%d] = %+v, want %s/%s by top for ana", i, e, w.action, w.reason)
		}
		raw, _ := json.Marshal(e)
		if strings.Contains(string(raw), "tok-") {
			t.Errorf("audit[%d] carries the value: %s", i, raw)
		}
	}
}

// The `place` verb: a deny on it refuses the placement even for an
// operator; manage alone never grants it.
func TestCredentialDefACL_PlaceDenyRefusesPlacementOfThatName(t *testing.T) {
	f := newPlacedFixture(t)
	deny := aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"place"}, Resources: []string{"credential:user:forge"}})
	ctx := auth.WithPrincipal(f.tenantOp(), auth.Principal{TenantID: "tnt", Subject: "top", Scopes: []string{auth.ScopeTenant}, Effective: deny})
	_, res := credExec(t, f.tool, ctx, placedCreate)
	refusedByACL(t, "place forge under a place deny", res)
	if _, res = credExec(t, f.tool, ctx, strings.Replace(placedCreate, `"forge"`, `"other"`, 1)); res.IsError {
		t.Errorf("place other (not denied): %s", res.Text)
	}
	if got := f.resolve(t, "tnt", "ana"); got != "" {
		t.Errorf("a denied placement stored %q", got)
	}
}

const agentPlace = `{"op":"create","scope":"agent","scope_id":"orchestrator","name":"forge","value":"tok-a","allowed_urls":["https://forge.example/acme"]}`

// Amendment 1 (RFC ID 5b): an operator places a credential in a named
// agent's scope, and a run with no user scope — a webhook's or a schedule's —
// resolves it through the agent's scope, which is keyed by the agent's name
// (resolveScope, Engine.ResolveFor).
func TestCredentialPlace_AgentScopeResolvesForARunWithNoUserScope(t *testing.T) {
	f := newPlacedFixture(t)
	out, res := credExec(t, f.tool, f.tenantOp(), agentPlace)
	if res.IsError || out["placed_by"] != "top" {
		t.Fatalf("agent placement: %s", res.Text)
	}
	run := tools.WithAgentName(context.Background(), "orchestrator")
	run = tools.WithRunIdentity(run, tools.RunIdentityValue{AgentID: "a1", UserID: "ana", TenantID: "tnt", CredentialsNoUserScope: true})
	run = tools.WithRunID(run, "run-webhook")
	resolve := gitCredentialResolver(f.tool.Engine, nil, nil)
	user, pass, err := resolve(run, "$cred:forge", "https://forge.example/acme/app.git")
	if err != nil || pass != "tok-a" || user == "" {
		t.Fatalf("a no-user-scope run of orchestrator resolved (%q, %q, %v), want the placed token", user, pass, err)
	}
	// Another agent's run does not.
	other := tools.WithAgentName(run, "someone-else")
	if _, pass, err := resolve(other, "$cred:forge", "https://forge.example/acme/app.git"); err == nil || pass != "" {
		t.Errorf("another agent resolved %q", pass)
	}
	if e := f.audit.last(t); e.Action != "credential_placed" || e.CredentialScope != "agent" || e.CredentialAgent != "orchestrator" || e.TargetSubject != "" {
		t.Errorf("agent placement audit = %+v", e)
	}
}

func TestCredentialPlace_AgentScopeRefusals(t *testing.T) {
	f := newPlacedFixture(t)
	member := auth.WithPrincipal(f.user(false), auth.Principal{TenantID: "tnt", Subject: "mia", Scopes: []string{"runs:create"}})
	_, unknown := credExec(t, f.tool, f.tenantOp(), strings.Replace(agentPlace, `"orchestrator"`, `"nobody"`, 1))
	if !unknown.IsError || !strings.Contains(unknown.Text, "no agent") {
		t.Fatalf("unknown agent: %s", unknown.Text)
	}
	for name, tc := range map[string]struct {
		ctx  context.Context
		body string
	}{
		"in a run":                    {tools.WithRunID(f.tenantOp(), "run-1"), agentPlace},
		"a member":                    {member, agentPlace},
		"another tenant's agent":      {f.tenantOp(), strings.Replace(agentPlace, `"orchestrator"`, `"reviewer"`, 1)},
		"naming another tenant":       {f.tenantOp(), strings.Replace(agentPlace, `"scope_id":"orchestrator"`, `"scope_id":"reviewer","tenant":"other"`, 1)},
		"the plane's synthetic agent": {f.admin, strings.Replace(agentPlace, `"orchestrator"`, `"http-admin"`, 1)},
		"no allowed_urls":             {f.tenantOp(), strings.Replace(agentPlace, `,"allowed_urls":["https://forge.example/acme"]`, ``, 1)},
	} {
		_, res := credExec(t, f.tool, tc.ctx, tc.body)
		if !res.IsError {
			t.Errorf("%s: placed, want refused", name)
		}
	}
	// The agent's own run wrote "forge": a placement over it is a conflict.
	own := tools.WithAgentName(f.user(true), "orchestrator")
	if _, res := credExec(t, f.tool, own, `{"op":"create","scope":"agent","name":"forge","value":"own"}`); res.IsError {
		t.Fatalf("the agent's own create: %s", res.Text)
	}
	if _, res := credExec(t, f.tool, f.tenantOp(), agentPlace); !res.IsError || !strings.Contains(res.Text, "conflict") {
		t.Errorf("placement over the agent's own = %s, want conflict", res.Text)
	}
	// An admin may place for another tenant's agent.
	body := strings.Replace(agentPlace, `"scope_id":"orchestrator"`, `"scope_id":"reviewer","tenant":"other"`, 1)
	if _, res := credExec(t, f.tool, f.admin, body); res.IsError {
		t.Errorf("admin placement for another tenant's agent: %s", res.Text)
	}
}

// The place verb on credential:agent:<name>, as on credential:user:<name>.
func TestCredentialDefACL_PlaceDenyRefusesAgentPlacement(t *testing.T) {
	f := newPlacedFixture(t)
	deny := aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"place"}, Resources: []string{"credential:agent:forge"}})
	ctx := auth.WithPrincipal(f.tenantOp(), auth.Principal{TenantID: "tnt", Subject: "top", Scopes: []string{auth.ScopeTenant}, Effective: deny})
	_, res := credExec(t, f.tool, ctx, agentPlace)
	refusedByACL(t, "place agent forge under a place deny", res)
}

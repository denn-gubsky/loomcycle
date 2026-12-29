package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authgate/oidc/oidctest"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/limits"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func TestNormalEmail(t *testing.T) {
	for in, want := range map[string]string{
		" Ann@Example.COM ": "ann@example.com",
		"a.b+tag@gmail.com": "a.b+tag@gmail.com",
		// The Kelvin sign folds to "k" in Unicode; it is another address.
		"\u212Aim@example.com": "\u212Aim@example.com",
		"":                     "", "ann": "", "@example.com": "", "ann@": "", "a@b@c": "", "a b@c.d": "", "a@b\n.c": "",
		strings.Repeat("a", 320) + "@b.c": "",
	} {
		if got, ok := normalEmail(in); got != want || ok != (want != "") {
			t.Errorf("normalEmail(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

// ---- the routes ----

const invitationsPath = "/v1/_users/invitations"

// inviteFixture is newGateFixture with the identity gate "google", which
// takes invitations into acme, and "plain", which takes none.
func inviteFixture(t *testing.T) *gateFixture {
	t.Helper()
	return withInvitingGates(newGateFixture(t))
}

func withInvitingGates(f *gateFixture) *gateFixture {
	cfg := f.srv.cfg()
	on := identityGateCfg("google", config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionKnown, Invitations: true})
	on.OIDC = &config.AuthOIDCGate{Preset: config.OIDCPresetGoogle, Issuer: config.GoogleIssuer}
	off := identityGateCfg("plain", config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionKnown})
	cfg.ResolvedAuth.Gates = append(cfg.ResolvedAuth.Gates, on, off)
	return f
}

func (f *gateFixture) invite(t *testing.T, bearer, query, body string, want int) map[string]any {
	t.Helper()
	code, out := f.call(t, bearer, "POST", invitationsPath+query, body)
	if code != want {
		t.Fatalf("invite %s = %d %v, want %d", body, code, out, want)
	}
	return out
}

func (f *gateFixture) invitationIDs(t *testing.T, bearer, query string) []string {
	t.Helper()
	code, out := f.call(t, bearer, "GET", invitationsPath+query, "")
	rows, ok := out["invitations"].([]any)
	if code != 200 || !ok {
		t.Fatalf("list = %d %v", code, out)
	}
	ids := []string{}
	for _, r := range rows {
		ids = append(ids, r.(map[string]any)["id"].(string))
	}
	return ids
}

func TestGateInvitations_CreateListEnd(t *testing.T) {
	f := inviteFixture(t)
	f.addUser(t, "acme", "ann", "isolated")
	out := f.invite(t, bAcmeOp, "", `{"gate":"google","email":" Ann@Example.com","subject":"ann","note":"order 7"}`, 201)
	id, _ := out["id"].(string)
	if id == "" || out["email"] != "ann@example.com" || out["subject"] != "ann" || out["tenant_id"] != "acme" || out["live"] != true ||
		out["note"] != "order 7" || out["created_by"] != "acme-op" {
		t.Fatalf("created = %v", out)
	}
	if row, err := f.st.GateInvitationGet(context.Background(), "acme", id); err != nil || row.Issuer != config.GoogleIssuer {
		t.Errorf("stored = %+v, %v; want the gate's issuer", row, err)
	}
	created, _ := time.Parse(time.RFC3339Nano, out["created_at"].(string))
	expires, _ := time.Parse(time.RFC3339Nano, out["expires_at"].(string))
	if expires.Sub(created) != 7*24*time.Hour {
		t.Errorf("default lifetime = %v, want 7 days", expires.Sub(created))
	}
	evs := f.auditOf(auditInviteCreated)
	if len(evs) == 0 || evs[0].TargetSubject != "ann" || evs[0].AuthGate != "google" || evs[0].ActorSubject != "acme-op" ||
		evs[0].AuthEmailSHA256 != "71d4f55f72fa128dfb468a1a3901507c804b74316488744d769d7f4b16696476" {
		t.Fatalf("audit = %+v", evs)
	}
	if raw, _ := json.Marshal(evs); strings.Contains(string(raw), "example.com") {
		t.Errorf("the audit record holds the address: %s", raw)
	}
	if code, ins := f.call(t, bAcmeOp, "GET", "/v1/_users/ann", ""); code != 200 || ins["invitations"] != float64(1) {
		t.Errorf("user view = %d %v, want invitations 1", code, ins["invitations"])
	}
	if got := f.invitationIDs(t, bAcmeOp, ""); len(got) != 1 || got[0] != id {
		t.Fatalf("list = %v", got)
	}

	// Another tenant's operator sees and ends nothing of it.
	if got := f.invitationIDs(t, bOtherOp, "?all=1"); len(got) != 0 {
		t.Errorf("another tenant lists %v", got)
	}
	if code, _ := f.call(t, bOtherOp, "DELETE", invitationsPath+"/"+id, ""); code != 404 {
		t.Errorf("another tenant's end = %d, want 404", code)
	}

	for range 2 {
		if code, out := f.call(t, bAcmeOp, "DELETE", invitationsPath+"/"+id, ""); code != 204 {
			t.Fatalf("end = %d %v, want 204, also when repeated", code, out)
		}
	}
	if got := f.invitationIDs(t, bAcmeOp, ""); len(got) != 0 {
		t.Errorf("list after the end = %v", got)
	}
	if got := f.invitationIDs(t, bAcmeOp, "?all=1"); len(got) != 1 {
		t.Errorf("list all = %v", got)
	}
	if code, ins := f.call(t, bAcmeOp, "GET", "/v1/_users/ann", ""); code != 200 || ins["invitations"] != nil {
		t.Errorf("user view after the end = %d %v, want no invitations field", code, ins["invitations"])
	}
	if f.count(auditInviteEnded) == 0 {
		t.Error("the end was not recorded")
	}
}

func TestGateInvitations_CreateMakesTheUser(t *testing.T) {
	f := inviteFixture(t)
	if _, err := f.st.GroupCreate(context.Background(), store.GroupRow{TenantID: "acme", Name: "customers"}); err != nil {
		t.Fatal(err)
	}
	out := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"a@b.example","create":{"groups":["customers"]}}`, 201)
	sub, _ := out["subject"].(string)
	if !strings.HasPrefix(sub, "inv-") {
		t.Fatalf("generated subject = %q", sub)
	}
	u, err := f.st.UserGet(context.Background(), "acme", sub)
	if err != nil || u.AccessMode != "isolated" || u.Status != "active" || u.CreatedBy != "acme-op" {
		t.Fatalf("user = %+v, %v", u, err)
	}
	if got := f.groupsOf(t, sub); len(got) != 1 || got[0] != "customers" {
		t.Errorf("groups = %v", got)
	}
	if f.count("user_created") == 0 {
		t.Error("the user's creation was not recorded")
	}
	f.invite(t, bAcmeOp, "", `{"gate":"google","email":"c@b.example","create":{"subject":"cust-1","access_mode":"tenant"}}`, 201)
	if u, err := f.st.UserGet(context.Background(), "acme", "cust-1"); err != nil || u.AccessMode != "tenant" {
		t.Errorf("named user = %+v, %v", u, err)
	}
	if out := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"d@b.example","create":{"subject":"cust-1"}}`, 409); out["code"] != "user_exists" {
		t.Errorf("taken subject = %v", out)
	}
}

func TestGateInvitations_CreateRefusals(t *testing.T) {
	f := inviteFixture(t)
	ctx := context.Background()
	for _, u := range []string{"ann", "linked", "off", "gone", "guest:pool:bob", "google:123"} {
		f.addUser(t, "acme", u, "isolated")
	}
	f.addLogin(t, "acme", "linked", "google", "g-9")
	off := "disabled"
	if err := f.st.UserUpdate(ctx, "acme", "off", store.UserPatch{Status: &off}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.UserErase(ctx, "acme", "gone", time.Now()); err != nil {
		t.Fatal(err)
	}
	f.invite(t, bAcmeOp, "", `{"gate":"google","email":"taken@b.example","subject":"ann"}`, 201)
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	for name, c := range map[string]struct {
		body string
		code int
		err  string
	}{
		"unknown gate":        {`{"gate":"nope","email":"a@b.c","subject":"ann"}`, 404, "unknown_gate"},
		"gate without it":     {`{"gate":"plain","email":"a@b.c","subject":"ann"}`, 400, "gate_takes_no_invitations"},
		"password gate":       {`{"gate":"local","email":"a@b.c","subject":"ann"}`, 400, "gate_takes_no_invitations"},
		"not an address":      {`{"gate":"google","email":"ann","subject":"ann"}`, 400, "invalid_email"},
		"no user":             {`{"gate":"google","email":"a@b.c"}`, 400, "invalid_body"},
		"both users":          {`{"gate":"google","email":"a@b.c","subject":"ann","create":{}}`, 400, "invalid_body"},
		"unknown field":       {`{"gate":"google","email":"a@b.c","subject":"ann","tenant":"x"}`, 400, "invalid_body"},
		"note of two lines":   {`{"gate":"google","email":"a@b.c","subject":"ann","note":"a\nb"}`, 400, "invalid_note"},
		"past expiry":         {`{"gate":"google","email":"a@b.c","subject":"ann","expires_at":"` + at(-time.Hour) + `"}`, 400, "invalid_expires_at"},
		"31 days":             {`{"gate":"google","email":"a@b.c","subject":"ann","expires_at":"` + at(31*24*time.Hour) + `"}`, 400, "invalid_expires_at"},
		"missing user":        {`{"gate":"google","email":"a@b.c","subject":"nobody"}`, 404, "user_not_found"},
		"disabled user":       {`{"gate":"google","email":"a@b.c","subject":"off"}`, 409, "user_disabled"},
		"erased user":         {`{"gate":"google","email":"a@b.c","subject":"gone"}`, 409, "user_erased"},
		"linked user":         {`{"gate":"google","email":"a@b.c","subject":"linked"}`, 409, "identity_exists"},
		"guest":               {`{"gate":"google","email":"a@b.c","subject":"guest:pool:bob"}`, 400, "reserved_subject"},
		"gate's own name":     {`{"gate":"google","email":"a@b.c","subject":"google:123"}`, 400, "reserved_subject"},
		"new, bad name":       {`{"gate":"google","email":"a@b.c","create":{"subject":"a/b"}}`, 400, "invalid_subject"},
		"new, runtime's name": {`{"gate":"google","email":"a@b.c","create":{"subject":"_admin"}}`, 400, "reserved_subject"},
		"new, bad mode":       {`{"gate":"google","email":"a@b.c","create":{"access_mode":"root"}}`, 400, "invalid_access_mode"},
		"new, unknown group":  {`{"gate":"google","email":"a@b.c","create":{"groups":["nope"]}}`, 400, "unknown_group"},
		"invited address":     {`{"gate":"google","email":"TAKEN@b.example","create":{"subject":"n-1"}}`, 409, "invite_exists"},
	} {
		if out := f.invite(t, bAcmeOp, "", c.body, c.code); out["code"] != c.err {
			t.Errorf("%s: %v, want %s", name, out, c.err)
		}
	}
	for _, sub := range []string{"n-1", "a/b"} {
		if _, err := f.st.UserGet(ctx, "acme", sub); !isNotFound(err) {
			t.Errorf("a refused invitation made its user %s: %v", sub, err)
		}
	}
	// The gate lands nobody in other, so its operator learns nothing about
	// who is invited there.
	f.addUser(t, "other", "eve", "isolated")
	if out := f.invite(t, bOtherOp, "", `{"gate":"google","email":"taken@b.example","subject":"eve"}`, 400); out["code"] != "gate_takes_no_invitations" {
		t.Errorf("another tenant's operator = %v", out)
	}
	// An admin names the tenant.
	f.invite(t, bAdmin, "?tenant=acme", `{"gate":"google","email":"z@b.example","subject":"ann"}`, 201)
}

func TestGateInvitations_ATenantOperatorNamesNoOtherTenant(t *testing.T) {
	f := inviteFixture(t)
	ctx := context.Background()
	f.addUser(t, "acme", "ann", "isolated")
	id := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"a@b.c","subject":"ann"}`, 201)["id"].(string)
	const q = "?tenant=acme"
	for _, c := range []struct{ method, path, body string }{
		{"POST", invitationsPath + q, `{"gate":"google","email":"evil@b.c","subject":"ann"}`},
		{"POST", invitationsPath + q, `{"gate":"google","email":"evil@b.c","create":{"subject":"n-1"}}`},
		{"GET", invitationsPath + q, ""},
		{"DELETE", invitationsPath + "/" + id + q, ""},
	} {
		code, out := f.call(t, bOtherOp, c.method, c.path, c.body)
		if code != 403 || out["code"] != "tenant_mismatch" || out["invitations"] != nil {
			t.Errorf("%s %s = %d %v, want 403 tenant_mismatch", c.method, c.body, code, out)
		}
	}
	for _, tenant := range []string{"acme", "other"} {
		rows, err := f.st.GateInvitationList(ctx, tenant, true)
		if want := map[string]int{"acme": 1}[tenant]; err != nil || len(rows) != want {
			t.Errorf("%s holds %+v, %v; want %d", tenant, rows, err, want)
		}
	}
	if row, err := f.st.GateInvitationGet(ctx, "acme", id); err != nil || !row.Open() {
		t.Errorf("acme's invitation = %+v, %v; want it open", row, err)
	}
	if _, err := f.st.UserGet(ctx, "acme", "n-1"); !isNotFound(err) {
		t.Errorf("a refused call made a user: %v", err)
	}
}

// create.groups is held to what adding the member on the group route asks:
// the right to manage groups, and no locked list on the group.
func TestGateInvitations_CreateGroupsAskTheGroupQuestions(t *testing.T) {
	refused := func(f *gateFixture, group string) {
		t.Helper()
		out := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"g@b.c","create":{"subject":"n-1","groups":["`+group+`"]}}`, 403)
		if out["code"] != "acl_denied" {
			t.Errorf("into %s = %v, want acl_denied", group, out)
		}
		if _, err := f.st.UserGet(context.Background(), "acme", "n-1"); !isNotFound(err) {
			t.Errorf("into %s: the refused call made its user: %v", group, err)
		}
		if got := f.invitationIDs(t, bAcmeOp, "?all=1"); len(got) != 0 {
			t.Errorf("into %s: the refused call left %v", group, got)
		}
	}
	// A list exempts readers and is locked: the operator joins nobody to it.
	f := withInvitingGates(lockedExemptionGateFixture(t, true))
	refused(f, "readers")
	f.invite(t, bAcmeOp, "", `{"gate":"google","email":"g@b.c","create":{"groups":["plain"]}}`, 201)

	f = withInvitingGates(lockedExemptionGateFixture(t, false))
	putACL(t, f.st, "no-groups", `[{"effect":"deny","actions":["manage"],"resources":["principal:group:*"]}]`)
	bind(t, f.st, "no-groups", "user", "acme-op")
	f.srv.aclResolver.Invalidate("acme")
	refused(f, "plain")
	f.invite(t, bAcmeOp, "", `{"gate":"google","email":"g@b.c","create":{}}`, 201)
}

func TestGateInvitations_EndingAUsedOneIsAConflict(t *testing.T) {
	f := inviteFixture(t)
	ctx := context.Background()
	f.addUser(t, "acme", "ann", "isolated")
	id := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"a@b.c","subject":"ann"}`, 201)["id"].(string)
	if _, ok, err := f.st.GateInvitationRedeem(ctx, id, store.UserIdentityRow{TenantID: "acme", Subject: "ann", Gate: "google",
		Issuer: config.GoogleIssuer, ExternalSubject: "g-1", CreatedAt: time.Now()}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if code, out := f.call(t, bAcmeOp, "DELETE", invitationsPath+"/"+id, ""); code != 409 || out["code"] != "invite_used" {
		t.Errorf("ending a used invitation = %d %v, want 409 invite_used", code, out)
	}
	if evs := f.auditOf(auditInviteEnded); len(evs) != 0 {
		t.Errorf("recorded an end that did not happen: %+v", evs)
	}
	if row, err := f.st.GateInvitationGet(ctx, "acme", id); err != nil || row.UsedAt.IsZero() || !row.EndedAt.IsZero() {
		t.Errorf("row = %+v, %v; want used and not ended", row, err)
	}
}

func TestGateInvitations_ExplicitExpiryIsStoredAsGiven(t *testing.T) {
	f := inviteFixture(t)
	f.addUser(t, "acme", "ann", "isolated")
	want := time.Now().Add(72 * time.Hour).UTC().Truncate(time.Second)
	out := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"a@b.c","subject":"ann","expires_at":"`+want.Format(time.RFC3339)+`"}`, 201)
	if out["expires_at"] != want.Format(time.RFC3339) {
		t.Errorf("answered %v, want %v", out["expires_at"], want)
	}
	row, err := f.st.GateInvitationGet(context.Background(), "acme", out["id"].(string))
	if err != nil || !row.ExpiresAt.Equal(want) {
		t.Errorf("stored %v, %v; want %v", row.ExpiresAt, err, want)
	}
}

// The deployment's new-user budget holds an invited user from the start: in
// the store, and in this replica's own limits without waiting for a reload.
func TestGateInvitations_TheMadeUserGetsTheFloorBudget(t *testing.T) {
	f := inviteFixture(t)
	f.srv.limits = limits.New(f.st) // as http.New builds it; the bare test server has none
	hard := int64(100)
	floor := f.srv.cfg().ResolvedAuth.NewUserFloor()
	floor.Budget = &config.AuthBudgetConfig{HardLimit: &hard}
	f.srv.cfg().ResolvedAuth.Lifecycle = floor
	sub := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"a@b.c","create":{}}`, 201)["subject"].(string)
	row, err := f.st.TokenLimitGet(context.Background(), "acme", "user", sub)
	if err != nil || row.HardLimit == nil || *row.HardLimit != hard {
		t.Errorf("stored limit = %+v, %v; want hard %d", row, err, hard)
	}
	f.srv.limits.Add("acme", sub, hard)
	if f.srv.limits.Check("acme", sub).Allowed {
		t.Error("the server does not enforce the new user's budget")
	}
}

func TestGateInvitations_AuthManageIsHeldToTheFloor(t *testing.T) {
	f := inviteFixture(t)
	f.addUser(t, "acme", "owner", "tenant")
	f.addUser(t, "acme", "ann", "isolated")
	const q = "?tenant=acme"
	if out := f.invite(t, bSite, "", `{"gate":"google","email":"a@b.c","subject":"ann"}`, 400); out["code"] != "tenant_required" {
		t.Errorf("no tenant = %v", out)
	}
	if out := f.invite(t, bSite, q, `{"gate":"google","email":"a@b.c","subject":"owner"}`, 403); out["code"] != "target_beyond_floor" {
		t.Errorf("an owner = %v", out)
	}
	for _, create := range []string{`{"access_mode":"tenant"}`, `{"groups":["everyone"]}`} {
		if out := f.invite(t, bSite, q, `{"gate":"google","email":"a@b.c","create":`+create+`}`, 403); out["code"] != "beyond_floor" {
			t.Errorf("create %s = %v", create, out)
		}
	}
	id := f.invite(t, bSite, q, `{"gate":"google","email":"a@b.c","subject":"ann"}`, 201)["id"].(string)
	if row, err := f.st.GateInvitationGet(context.Background(), "acme", id); err != nil || !row.IssuedByManager {
		t.Errorf("row = %+v, %v; want issued by a manager", row, err)
	}
	if got := f.invitationIDs(t, bSite, q); len(got) != 1 {
		t.Errorf("list = %v", got)
	}
	// It may not end an owner's invitation.
	oid := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"o@b.c","subject":"owner"}`, 201)["id"].(string)
	if code, _ := f.call(t, bSite, "DELETE", invitationsPath+"/"+oid+q, ""); code != 403 {
		t.Errorf("ending an owner's invitation = %d, want 403", code)
	}
	// Nor see it, ended or not: the list holds what it could itself end.
	refused := f.count("auth_manage_refused")
	for _, all := range []string{"", "&all=1"} {
		if got := f.invitationIDs(t, bSite, q+all); len(got) != 1 || got[0] != id {
			t.Errorf("list%s = %v, want %s alone", all, got, id)
		}
	}
	if n := f.count("auth_manage_refused"); n != refused {
		t.Errorf("listing wrote %d refusals", n-refused)
	}
	if got := f.invitationIDs(t, bAcmeOp, ""); len(got) != 2 {
		t.Errorf("the tenant's operator lists %v, want both", got)
	}
	if code, _ := f.call(t, bSite, "DELETE", invitationsPath+"/"+id+q, ""); code != 204 {
		t.Errorf("ending its own = %d, want 204", code)
	}
}

// The credential's own rules narrow its list as they do its deletes.
func TestGateInvitations_ManagerListAsksAboutEachUser(t *testing.T) {
	f := inviteFixture(t)
	f.srv.SetACLResolver(aclres.New(f.st, authz.ModeCompat, 0))
	ctx := context.Background()
	const q = "?tenant=acme"
	for _, u := range []string{"ann", "victim"} {
		f.addUser(t, "acme", u, "isolated")
		f.invite(t, bAcmeOp, "", `{"gate":"google","email":"`+u+`@b.example","subject":"`+u+`"}`, 201)
	}
	if got := f.invitationIDs(t, bSite, q); len(got) != 2 {
		t.Fatalf("list before the rule = %v, want both", got)
	}
	// Bound in the credential's own tenant, for every user of that name.
	if _, err := f.st.AclDefPut(ctx, store.AclDefRow{TenantID: "site", Name: "hands-off",
		Rules: json.RawMessage(`[{"effect":"deny","actions":["manage"],"resources":["principal:user:victim"]}]`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AclBindingPut(ctx, store.AclBindingRow{TenantID: "site", ACLName: "hands-off", SubjectKind: "user", SubjectID: "site"}); err != nil {
		t.Fatal(err)
	}
	f.srv.aclResolver.Invalidate("site")
	got := f.invitationIDs(t, bSite, q)
	if len(got) != 1 {
		t.Fatalf("list = %v, want ann's alone", got)
	}
	if code, _ := f.call(t, bSite, "DELETE", invitationsPath+"/"+got[0]+q, ""); code != 204 {
		t.Errorf("ending the one listed = %d, want 204", code)
	}
}

// A rule about one user holds on the invitation routes too, whose paths do
// not name the user.
func TestGateInvitations_AskAboutTheInvitedUser(t *testing.T) {
	f := inviteFixture(t)
	f.srv.SetACLResolver(aclres.New(f.st, authz.ModeCompat, 0))
	f.addUser(t, "acme", "victim", "isolated")
	f.addUser(t, "acme", "ann", "isolated")
	id := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"v@b.example","subject":"victim"}`, 201)["id"].(string)
	putACL(t, f.st, "hands-off", `[{"effect":"deny","actions":["manage"],"resources":["principal:user:victim","principal:user:vip"]}]`)
	bind(t, f.st, "hands-off", "user", "acme-op")
	f.srv.aclResolver.Invalidate("acme")

	f.invite(t, bAcmeOp, "", `{"gate":"google","email":"w@b.example","subject":"victim"}`, 403)
	f.invite(t, bAcmeOp, "", `{"gate":"google","email":"w@b.example","create":{"subject":"vip"}}`, 403)
	if _, err := f.st.UserGet(context.Background(), "acme", "vip"); !isNotFound(err) {
		t.Errorf("a refused invitation made its user: %v", err)
	}
	if code, _ := f.call(t, bAcmeOp, "DELETE", invitationsPath+"/"+id, ""); code != 403 {
		t.Errorf("ending the invitation of a user kept out of reach = %d, want 403", code)
	}
	if got := f.invitationIDs(t, bAcmeOp, ""); len(got) != 1 || got[0] != id {
		t.Errorf("open = %v, want %s alone", got, id)
	}
	f.invite(t, bAcmeOp, "", `{"gate":"google","email":"a@b.example","subject":"ann"}`, 201)
}

// On a gate whose new users wait for approval a website's invitation makes a
// waiting user, as its password-gate invites do; an operator's is the approval.
func TestGateInvitations_WebsiteDoesNotSkipTheApprovalQueue(t *testing.T) {
	f := inviteFixture(t)
	gates := f.srv.cfg().ResolvedAuth.Gates
	for i := range gates {
		if gates[i].Name == "google" {
			gates[i].Identity.NewUser.Status = store.UserStatusPending
		}
	}
	for bearer, want := range map[string]string{bSite: store.UserStatusPending, bAcmeOp: "active", bAdmin: "active"} {
		out := f.invite(t, bearer, "?tenant=acme", `{"gate":"google","email":"`+want+bearer+`@b.example","create":{}}`, 201)
		u, err := f.st.UserGet(context.Background(), "acme", out["subject"].(string))
		if err != nil || u.Status != want {
			t.Errorf("%s made %+v, %v; want %s", bearer, u, err, want)
		}
	}
}

func TestGateInvitations_CreateRefusesAnAddressOutsideTheListedDomains(t *testing.T) {
	f := inviteFixture(t)
	f.addUser(t, "acme", "ann", "isolated")
	g := identityGateCfg("kc", config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionKnown, Invitations: true, InvitationDomains: []string{"corp.example"}})
	g.OIDC = &config.AuthOIDCGate{Preset: config.OIDCPresetKeycloak, Issuer: testIssuer}
	cfg := f.srv.cfg()
	cfg.ResolvedAuth.Gates = append(cfg.ResolvedAuth.Gates, g)
	if out := f.invite(t, bAcmeOp, "", `{"gate":"kc","email":"ann@sub.corp.example","subject":"ann"}`, 400); out["code"] != "email_domain_not_allowed" {
		t.Errorf("outside the list = %v", out)
	}
	f.invite(t, bAcmeOp, "", `{"gate":"kc","email":"ann@Corp.example","subject":"ann"}`, 201)
}

func TestGateInvitations_CreateIsThrottledPerOperator(t *testing.T) {
	f := inviteFixture(t)
	f.addUser(t, "acme", "ann", "isolated")
	for i := range invitationLimit {
		f.invite(t, bAcmeOp, "", fmt.Sprintf(`{"gate":"google","email":"a%d@b.example","subject":"ann"}`, i), 201)
	}
	if out := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"more@b.example","subject":"ann"}`, 429); out["code"] != "too_many_invitations" {
		t.Errorf("past the limit = %v", out)
	}
	f.invite(t, bAdmin, "?tenant=acme", `{"gate":"google","email":"more@b.example","subject":"ann"}`, 201)
}

// failingAudit refuses every record.
type failingAudit struct{}

func (failingAudit) Record(audit.Event) error { return errors.New("disk full") }

func TestGateInvitations_NothingChangesUnrecorded(t *testing.T) {
	f := inviteFixture(t)
	f.addUser(t, "acme", "ann", "isolated")
	id := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"a@b.c","subject":"ann"}`, 201)["id"].(string)
	f.srv.SetTokenAudit(failingAudit{})
	f.invite(t, bAcmeOp, "", `{"gate":"google","email":"b@b.c","create":{"subject":"n-1"}}`, 503)
	if code, _ := f.call(t, bAcmeOp, "DELETE", invitationsPath+"/"+id, ""); code != 503 {
		t.Errorf("unrecorded end = %d, want 503", code)
	}
	if got := f.invitationIDs(t, bAcmeOp, ""); len(got) != 1 || got[0] != id {
		t.Errorf("invitations = %v, want only %s, still open", got, id)
	}
	if _, err := f.st.UserGet(context.Background(), "acme", "n-1"); !isNotFound(err) {
		t.Errorf("an unrecorded create made its user: %v", err)
	}
}

func TestGateInvitations_ExpiredOnesAreEndedByTheSweepAndByANewOne(t *testing.T) {
	f := inviteFixture(t)
	ctx := context.Background()
	f.addUser(t, "acme", "ann", "isolated")
	old := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond)
	for i, email := range []string{"a@b.c", "b@b.c"} {
		if err := f.st.GateInvitationCreate(ctx, store.GateInvitationNew{Invitation: store.GateInvitationRow{ID: fmt.Sprint("giv-", i), TenantID: "acme",
			Gate: "google", Issuer: config.GoogleIssuer, EmailNorm: email, Subject: "ann", CreatedAt: old, ExpiresAt: old.Add(time.Hour)}}); err != nil {
			t.Fatal(err)
		}
	}
	id := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"a@b.c","subject":"ann"}`, 201)["id"].(string)
	if f.count(auditInviteExpired) != 1 {
		t.Fatalf("expired records after a new invitation = %d, want 1", f.count(auditInviteExpired))
	}
	f.srv.AuthLifecycleSweep(ctx, time.Now())
	evs := f.auditOf(auditInviteExpired)
	if len(evs) != 2 || evs[1].ActorSubject != lifecycleActor || evs[1].AuthRecordID != "giv-1" {
		t.Fatalf("expired records after the sweep = %+v", evs)
	}
	if got := f.invitationIDs(t, bAcmeOp, ""); len(got) != 1 || got[0] != id {
		t.Errorf("open = %v, want the live one only", got)
	}
}

// A used or ended invitation, and its address, goes 30 days after that.
func TestGateInvitations_TheSweepDeletesSpentOnesAfterThirtyDays(t *testing.T) {
	f := inviteFixture(t)
	ctx := context.Background()
	f.addUser(t, "acme", "ann", "isolated")
	id := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"a@b.c","subject":"ann"}`, 201)["id"].(string)
	ended := time.Now().UTC()
	if ok, err := f.st.GateInvitationEnd(ctx, "acme", id, ended); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.srv.AuthLifecycleSweep(ctx, ended.Add(30*24*time.Hour-time.Minute))
	if got := f.invitationIDs(t, bAcmeOp, "?all=1"); len(got) != 1 {
		t.Fatalf("before 30 days = %v, want it kept", got)
	}
	f.srv.AuthLifecycleSweep(ctx, ended.Add(30*24*time.Hour+time.Minute))
	if got := f.invitationIDs(t, bAcmeOp, "?all=1"); len(got) != 0 {
		t.Errorf("after 30 days = %v, want it gone", got)
	}
}

// ---- the sign-in ----

type invitedFixture struct {
	*oidcFixture
	t *testing.T
}

// newInvitedFixture is the OIDC fixture with preset google and invitations
// on, the user acme/cust, and (email != "") a live invitation for it.
func newInvitedFixture(t *testing.T, provision, email string) invitedFixture {
	t.Helper()
	m := config.AuthIdentityMap{Tenant: "acme", Provision: provision, Invitations: true}
	f := invitedFixture{t: t, oidcFixture: newOIDCFixture(t, m, func(o *config.AuthOIDCGate) {
		o.Preset, o.Issuer, o.AnyAccount = config.OIDCPresetGoogle, config.GoogleIssuer, true
	})}
	f.p.Set(func(p *oidctest.Provider) { p.Issuer = config.GoogleIssuer })
	f.user("cust")
	if email != "" {
		f.invite("giv-1", "cust", email, time.Hour)
	}
	return f
}

func (f invitedFixture) user(subject string) {
	f.t.Helper()
	if err := f.st.UserCreate(context.Background(), store.UserRow{TenantID: "acme", Subject: subject, AccessMode: "isolated", Status: "active"}); err != nil {
		f.t.Fatal(err)
	}
}

func (f invitedFixture) invite(id, subject, email string, ttl time.Duration) {
	f.t.Helper()
	now := time.Now().UTC()
	if err := f.st.GateInvitationCreate(context.Background(), store.GateInvitationNew{Invitation: store.GateInvitationRow{ID: id, TenantID: "acme",
		Gate: "idp", Issuer: f.p.Issuer, EmailNorm: email, Subject: subject, CreatedAt: now.Add(-48 * time.Hour), ExpiresAt: now.Add(ttl)}}); err != nil {
		f.t.Fatal(err)
	}
}

// managerInvite is an invitation an auth:manage credential makes now.
func (f invitedFixture) managerInvite(id, subject, email string) {
	f.t.Helper()
	f.inviteNow(id, subject, email, true)
}

// operatorInvite is an invitation an operator makes now.
func (f invitedFixture) operatorInvite(id, subject, email string) {
	f.t.Helper()
	f.inviteNow(id, subject, email, false)
}

func (f invitedFixture) inviteNow(id, subject, email string, byManager bool) {
	f.t.Helper()
	now := time.Now().UTC()
	if err := f.st.GateInvitationCreate(context.Background(), store.GateInvitationNew{Invitation: store.GateInvitationRow{ID: id, TenantID: "acme",
		Gate: "idp", Issuer: f.p.Issuer, EmailNorm: email, Subject: subject, IssuedByManager: byManager, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}}); err != nil {
		f.t.Fatal(err)
	}
}

// aboveFloor puts the user in a group no new user is given.
func (f invitedFixture) aboveFloor(subject string) {
	f.t.Helper()
	ctx := context.Background()
	if _, err := f.st.GroupCreate(ctx, store.GroupRow{TenantID: "acme", Name: "ops"}); err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: "acme", GroupName: "ops", MemberKind: store.GroupMemberUser, MemberID: subject}); err != nil {
		f.t.Fatal(err)
	}
}

func (f invitedFixture) as(sub, email string, more map[string]any) *httptest.ResponseRecorder {
	f.t.Helper()
	f.p.Claims = map[string]any{"sub": sub, "email": email, "email_verified": true}
	for k, v := range more {
		f.p.Claims[k] = v
	}
	rec, _, _ := f.login(f.t, "")
	return rec
}

// linkedTo is the subject the provider account is linked to, "" for none.
func (f invitedFixture) linkedTo(sub string) string {
	f.t.Helper()
	row, err := f.st.UserIdentityGet(context.Background(), "idp", f.p.Issuer, sub)
	if err != nil && !isNotFound(err) {
		f.t.Fatal(err)
	}
	return row.Subject
}

func (f invitedFixture) reasons() []string {
	var out []string
	for _, e := range f.sink.events {
		if e.Action == "auth_login_failed" {
			out = append(out, e.AuthReason)
		}
	}
	return out
}

func (f invitedFixture) signedIn(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusSeeOther && !strings.HasPrefix(rec.Header().Get("Location"), "/ui/login")
}

func TestInvitedSignIn_BindsTheAccountOnceAndForgetsTheAddress(t *testing.T) {
	f := newInvitedFixture(t, config.ProvisionKnown, "ann@gmail.com")
	f.invite("giv-2", "cust", "ann@other.example", time.Hour)
	if rec := f.as("g-1", "Ann@Gmail.com", nil); !f.signedIn(rec) {
		t.Fatalf("invited sign-in = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if got := f.linkedTo("g-1"); got != "cust" {
		t.Fatalf("linked to %q, want cust", got)
	}
	row, err := f.st.GateInvitationGet(context.Background(), "acme", "giv-1")
	if err != nil || row.UsedAt.IsZero() || row.UsedSubject != "g-1" {
		t.Fatalf("invitation = %+v, %v; want used by g-1", row, err)
	}
	if rest, _ := f.st.GateInvitationGet(context.Background(), "acme", "giv-2"); rest.EndedAt.IsZero() {
		t.Error("the user's other invitation at the gate is still open")
	}
	var redeemed, ended *audit.Event
	for i, e := range f.sink.events {
		switch e.Action {
		case auditInviteRedeemed:
			redeemed = &f.sink.events[i]
		case auditInviteEnded:
			ended = &f.sink.events[i]
		}
	}
	if redeemed == nil || redeemed.TargetSubject != "cust" || redeemed.AuthRecordID != "giv-1" || len(redeemed.AuthEmailSHA256) != 64 {
		t.Errorf("redeemed record = %+v", redeemed)
	}
	if ended == nil || ended.AuthRecordID != "giv-2" {
		t.Errorf("ended record = %+v", ended)
	}

	// The address now belongs to somebody else: another account with it is
	// nobody's invitation.
	if rec := f.as("g-2", "ann@gmail.com", nil); f.signedIn(rec) || f.linkedTo("g-2") != "" {
		t.Fatalf("a second account with the address came in (linked to %q)", f.linkedTo("g-2"))
	}
	// The person's own account stays the user under any address.
	if rec := f.as("g-1", "renamed@elsewhere.example", nil); !f.signedIn(rec) {
		t.Fatalf("the bound account under another address = %q", rec.Header().Get("Location"))
	}
	if ids, _ := f.st.UserIdentityListSubject(context.Background(), "acme", "cust"); len(ids) != 1 {
		t.Errorf("identities = %+v, want one", ids)
	}
}

// An account that was unlinked from the user stays out, and an operator's
// invitation is a way back in for it.
func TestInvitedSignIn_LetsAnUnlinkedAccountBackIn(t *testing.T) {
	f := newInvitedFixture(t, config.ProvisionKnown, "ann@gmail.com")
	if rec := f.as("g-1", "ann@gmail.com", nil); !f.signedIn(rec) {
		t.Fatalf("invited sign-in = %q", rec.Header().Get("Location"))
	}
	if done, err := f.s.endGateIdentityAccess(context.Background(), "acme", "cust", "idp", unlinkedByOperator); err != nil || !done.removed {
		t.Fatalf("unlink = %+v, %v", done, err)
	}
	if code := loginErrorCode(t, f.as("g-1", "ann@gmail.com", nil)); code != "account_unlinked" {
		t.Fatalf("the unlinked account = %q, want account_unlinked", code)
	}
	f.operatorInvite("giv-2", "cust", "ann@gmail.com")
	if rec := f.as("g-1", "ann@gmail.com", nil); !f.signedIn(rec) || f.linkedTo("g-1") != "cust" {
		t.Fatalf("invited again = %q, linked to %q; want cust", rec.Header().Get("Location"), f.linkedTo("g-1"))
	}
}

// Every way an invitation does not match gets the answer a stranger gets, and
// the reason goes to the audit stream alone.
func TestInvitedSignIn_WhatDoesNotMatchIsAStranger(t *testing.T) {
	stranger := newInvitedFixture(t, config.ProvisionKnown, "").as("g-1", "ann@gmail.com", nil)
	for name, c := range map[string]struct {
		invited string // the invitation's address; "" for none made here
		setup   func(invitedFixture)
		email   string
		claims  map[string]any
		reason  string
	}{
		"expired": {setup: func(f invitedFixture) { f.invite("giv-1", "cust", "ann@gmail.com", -time.Hour) }, email: "ann@gmail.com"},
		"ended": {invited: "ann@gmail.com", email: "ann@gmail.com", setup: func(f invitedFixture) {
			if _, err := f.st.GateInvitationEnd(context.Background(), "acme", "giv-1", time.Now()); err != nil {
				f.t.Fatal(err)
			}
		}},
		"another tenant's": {email: "ann@gmail.com", reason: "invite_wrong_tenant", setup: func(f invitedFixture) {
			now := time.Now()
			u := store.UserRow{TenantID: "other", Subject: "eve", AccessMode: "isolated", Status: "active", CreatedAt: now}
			if err := f.st.GateInvitationCreate(context.Background(), store.GateInvitationNew{User: &u, Invitation: store.GateInvitationRow{ID: "giv-1",
				TenantID: "other", Gate: "idp", Issuer: f.p.Issuer, EmailNorm: "ann@gmail.com", Subject: "eve", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}}); err != nil {
				f.t.Fatal(err)
			}
		}},
		"another address":     {invited: "ann@gmail.com", email: "a.nn@gmail.com"},
		"not authoritative":   {invited: "ann@corp.example", email: "ann@corp.example", reason: "invite_address_not_authoritative"},
		"another domain's hd": {invited: "ann@corp.example", email: "ann@corp.example", claims: map[string]any{"hd": "evil.example"}, reason: "invite_address_not_authoritative"},
		"disabled user": {invited: "ann@gmail.com", email: "ann@gmail.com", reason: "invite_user_unavailable", setup: func(f invitedFixture) {
			off := "disabled"
			if err := f.st.UserUpdate(context.Background(), "acme", "cust", store.UserPatch{Status: &off}); err != nil {
				f.t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newInvitedFixture(t, config.ProvisionKnown, c.invited)
			if c.setup != nil {
				c.setup(f)
			}
			rec := f.as("g-1", c.email, c.claims)
			if rec.Code != stranger.Code || rec.Header().Get("Location") != stranger.Header().Get("Location") || rec.Body.String() != stranger.Body.String() {
				t.Errorf("answer = %d %q %q, a stranger's is %d %q", rec.Code, rec.Header().Get("Location"), rec.Body.String(),
					stranger.Code, stranger.Header().Get("Location"))
			}
			if got := f.linkedTo("g-1"); got != "" {
				t.Errorf("linked to %q", got)
			}
			got := strings.Join(f.reasons(), "|")
			want := errUnknownUser.Error()
			if c.reason != "" {
				want = c.reason + "|" + want
			}
			if got != want {
				t.Errorf("recorded reasons = %q, want %q", got, want)
			}
		})
	}
}

// A provider other than Google is believed for the listed domains alone, and
// for a subdomain of none of them.
func TestInvitedSignIn_OtherProvidersOnlyInTheirListedDomains(t *testing.T) {
	for email, want := range map[string]bool{
		"ann@corp.example": true, "Ann@CORP.example": true,
		"ann@gmail.com": false, "ann@sub.corp.example": false, "ann@evilcorp.example": false,
	} {
		m := config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionKnown, Invitations: true, InvitationDomains: []string{"corp.example"}}
		f := invitedFixture{t: t, oidcFixture: newOIDCFixture(t, m, nil)}
		f.user("cust")
		norm, _ := normalEmail(email)
		f.invite("giv-1", "cust", norm, time.Hour)
		// An hd claim from a provider that is not Google means nothing.
		rec := f.as("g-1", email, map[string]any{"hd": emailDomain(norm)})
		if f.signedIn(rec) != want || (f.linkedTo("g-1") == "cust") != want {
			t.Errorf("%s: signed in %v, linked to %q; want %v", email, f.signedIn(rec), f.linkedTo("g-1"), want)
		}
		if got := f.reasons(); !want && (len(got) == 0 || got[0] != "invite_address_not_authoritative") {
			t.Errorf("%s: reasons = %v", email, got)
		}
	}
}

// Config refuses Google under another preset; the sign-in does not rest on it.
func TestAuthoritativeAddress_GoogleIssuerUnderAnyPreset(t *testing.T) {
	for _, iss := range []string{config.GoogleIssuer, "accounts.google.com"} {
		for _, preset := range []string{config.OIDCPresetGoogle, config.OIDCPresetGeneric, config.OIDCPresetKeycloak} {
			g := identityGateCfg("g", config.AuthIdentityMap{Tenant: "acme", InvitationDomains: []string{"corp.example", "gmail.com"}})
			g.OIDC = &config.AuthOIDCGate{Preset: preset}
			for _, c := range []struct {
				email, hd string
				want      bool
			}{{"ann@corp.example", "", false}, {"ann@corp.example", "evil.example", false}, {"ann@corp.example", "corp.example", true}, {"ann@gmail.com", "", true}} {
				a := assertion("s", map[string]any{"hd": c.hd})
				a.Issuer = iss
				if got := authoritativeAddress(g, a, c.email); got != c.want {
					t.Errorf("%s, preset %s, %s with hd %q = %v, want %v", iss, preset, c.email, c.hd, got, c.want)
				}
			}
		}
	}
}

// The generic preset takes an address whose verification is false, missing or
// not a boolean
// (google's own refuses it earlier); the invitation does not.
func TestInvitedSignIn_UnverifiedAddressDoesNotMatch(t *testing.T) {
	m := config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionKnown, Invitations: true, InvitationDomains: []string{"corp.example"}}
	f := invitedFixture{t: t, oidcFixture: newOIDCFixture(t, m, nil)}
	f.user("cust")
	f.invite("giv-1", "cust", "ann@corp.example", time.Hour)
	for _, v := range []any{false, nil, "true", 1} {
		if rec := f.as("g-1", "ann@corp.example", map[string]any{"email_verified": v}); f.signedIn(rec) || f.linkedTo("g-1") != "" {
			t.Fatalf("email_verified %v (%T) redeemed the invitation", v, v)
		}
	}
	if rec := f.as("g-1", "ann@corp.example", nil); !f.signedIn(rec) || f.linkedTo("g-1") != "cust" {
		t.Fatalf("a verified address on another preset = %q", rec.Header().Get("Location"))
	}
}

func TestInvitedSignIn_WorkspaceDomainIsAuthoritative(t *testing.T) {
	f := newInvitedFixture(t, config.ProvisionKnown, "ann@corp.example")
	if rec := f.as("g-1", "ann@corp.example", map[string]any{"hd": "Corp.example"}); !f.signedIn(rec) || f.linkedTo("g-1") != "cust" {
		t.Fatalf("hd equal to the domain = %q", rec.Header().Get("Location"))
	}
}

// The gate's name alone does not carry an invitation over to another provider:
// one made before the gate was pointed elsewhere is refused.
func TestInvitedSignIn_OnlyTheProviderTheInvitationWasMadeUnder(t *testing.T) {
	m := config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionKnown, Invitations: true, InvitationDomains: []string{"corp.example"}}
	f := invitedFixture{t: t, oidcFixture: newOIDCFixture(t, m, nil)}
	f.user("cust")
	now := time.Now().UTC()
	if err := f.st.GateInvitationCreate(context.Background(), store.GateInvitationNew{Invitation: store.GateInvitationRow{ID: "giv-1", TenantID: "acme",
		Gate: "idp", Issuer: "https://before.example", EmailNorm: "ann@corp.example", Subject: "cust", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if rec := f.as("g-1", "ann@corp.example", nil); f.signedIn(rec) || f.linkedTo("g-1") != "" {
		t.Fatalf("another provider's account used the invitation (linked to %q)", f.linkedTo("g-1"))
	}
	if got := f.reasons(); len(got) == 0 || got[0] != "invite_wrong_issuer" {
		t.Errorf("reasons = %v", got)
	}
	if row, _ := f.st.GateInvitationGet(context.Background(), "acme", "giv-1"); !row.Open() {
		t.Errorf("the refused invitation changed: %+v", row)
	}
}

// Google puts its issuer in tokens in two spellings; both are one provider.
func TestInvitedSignIn_EitherSpellingOfGooglesIssuer(t *testing.T) {
	f := newInvitedFixture(t, config.ProvisionKnown, "ann@gmail.com")
	f.p.Mutate = func(c map[string]any) { c["iss"] = "accounts.google.com" }
	if rec := f.as("g-1", "ann@gmail.com", nil); !f.signedIn(rec) {
		t.Fatalf("the short spelling = %q, reasons %v", rec.Header().Get("Location"), f.reasons())
	}
}

func TestInvitedSignIn_AutoGateStillMakesUninvitedUsers(t *testing.T) {
	f := newInvitedFixture(t, config.ProvisionAuto, "ann@gmail.com")
	if rec := f.as("g-1", "ann@gmail.com", nil); !f.signedIn(rec) || f.linkedTo("g-1") != "cust" {
		t.Fatalf("invited = %q, linked to %q", rec.Header().Get("Location"), f.linkedTo("g-1"))
	}
	if rec := f.as("g-2", "bob@gmail.com", nil); !f.signedIn(rec) || f.linkedTo("g-2") != "idp:g-2" {
		t.Fatalf("uninvited = %q, linked to %q", rec.Header().Get("Location"), f.linkedTo("g-2"))
	}
}

// An invitation never moves an account that is linked already.
func TestInvitedSignIn_LinkedAccountKeepsItsUser(t *testing.T) {
	f := newInvitedFixture(t, config.ProvisionKnown, "ann@gmail.com")
	f.user("bob")
	if err := f.st.UserIdentityCreate(context.Background(), store.UserIdentityRow{TenantID: "acme", Subject: "bob", Gate: "idp",
		Issuer: f.p.Issuer, ExternalSubject: "g-1", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if rec := f.as("g-1", "ann@gmail.com", nil); !f.signedIn(rec) || f.linkedTo("g-1") != "bob" {
		t.Fatalf("linked account = %q, linked to %q", rec.Header().Get("Location"), f.linkedTo("g-1"))
	}
	if row, _ := f.st.GateInvitationGet(context.Background(), "acme", "giv-1"); !row.Open() {
		t.Error("the invitation was used up by an account that did not need it")
	}
}

// With the option off nothing changes, live invitation or not: the same
// answers, the same records, and the row untouched. Turning it off on a
// running gate is the same thing.
func TestInvitedSignIn_OptionOffIsToday(t *testing.T) {
	for _, provision := range []string{config.ProvisionKnown, config.ProvisionAuto} {
		run := func(invited string) (string, []audit.Event, invitedFixture) {
			f := newInvitedFixture(t, provision, invited)
			gates := f.s.cfg().ResolvedAuth.Gates
			gates[len(gates)-1].Identity.Invitations = false
			rec := f.as("g-1", "ann@gmail.com", nil)
			evs := append([]audit.Event(nil), f.sink.events...)
			for i := range evs {
				evs[i].TS = time.Time{}
			}
			return fmt.Sprint(rec.Code, rec.Header().Get("Location"), rec.Body.String()), evs, f
		}
		wantAnswer, wantEvents, _ := run("")
		answer, events, f := run("ann@gmail.com")
		if answer != wantAnswer {
			t.Errorf("%s: answer %q, want %q", provision, answer, wantAnswer)
		}
		got, _ := json.Marshal(events)
		want, _ := json.Marshal(wantEvents)
		if string(got) != string(want) {
			t.Errorf("%s: records\n%s\nwant\n%s", provision, got, want)
		}
		if f.linkedTo("g-1") == "cust" {
			t.Errorf("%s: the invitation was used", provision)
		}
		if row, _ := f.st.GateInvitationGet(context.Background(), "acme", "giv-1"); !row.Open() {
			t.Errorf("%s: the row changed: %+v", provision, row)
		}
	}
}

// Two accounts proving one address at once: one becomes the user, the other
// gets the gate's ordinary answer.
func TestInvitedSignIn_ConcurrentAccountsHaveOneWinner(t *testing.T) {
	f := newInvitedFixture(t, config.ProvisionKnown, "ann@gmail.com")
	g, ok := f.s.configuredGate("idp")
	if !ok {
		t.Fatal("no gate")
	}
	f.s.SetTokenAudit(&captureSink{})
	const n = 6
	errs := make([]error, n)
	outs := make([]identityLogin, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := assertion(fmt.Sprint("g-", i), map[string]any{"email_verified": true})
			a.Issuer, a.Email, a.EmailVerified = f.p.Issuer, "ann@gmail.com", true
			outs[i], errs[i] = f.s.provisionOrRefuse(context.Background(), g, a, "")
		}()
	}
	wg.Wait()
	won := 0
	for i := range n {
		switch {
		case errs[i] == nil && outs[i].Subject == "cust":
			won++
		case !errors.Is(errs[i], errIdentityRefused):
			t.Errorf("sign-in %d = %+v, %v; want the ordinary refusal", i, outs[i], errs[i])
		}
	}
	if won != 1 {
		t.Fatalf("%d sign-ins became the invited user, want 1", won)
	}
}

// A website's invitation does not outlive its user's rise above the floor,
// even one the store did not end (a group's new binding).
func TestInvitedSignIn_ManagerInvitationIsHeldToTheFloorAgain(t *testing.T) {
	f := newInvitedFixture(t, config.ProvisionKnown, "")
	f.aboveFloor("cust")
	f.managerInvite("giv-1", "cust", "ann@gmail.com")
	if rec := f.as("g-1", "ann@gmail.com", nil); f.signedIn(rec) || f.linkedTo("g-1") != "" {
		t.Fatal("a website's invitation signed a person in as a user above the floor")
	}
	if got := f.reasons(); len(got) == 0 || got[0] != "invite_user_above_floor" {
		t.Errorf("reasons = %v", got)
	}
}

// The floor refuses neither a website's invitation for a user still at it nor
// an operator's for a user above it.
func TestInvitedSignIn_TheFloorLetsTheseThrough(t *testing.T) {
	f := newInvitedFixture(t, config.ProvisionKnown, "")
	f.managerInvite("giv-1", "cust", "ann@gmail.com")
	if rec := f.as("g-1", "ann@gmail.com", nil); !f.signedIn(rec) || f.linkedTo("g-1") != "cust" {
		t.Errorf("a website's invitation for a floor user: linked to %q, reasons %v", f.linkedTo("g-1"), f.reasons())
	}
	f = newInvitedFixture(t, config.ProvisionKnown, "ann@gmail.com")
	f.aboveFloor("cust")
	if rec := f.as("g-1", "ann@gmail.com", nil); !f.signedIn(rec) || f.linkedTo("g-1") != "cust" {
		t.Errorf("an operator's invitation for a user above it: linked to %q, reasons %v", f.linkedTo("g-1"), f.reasons())
	}
}

// The sign-in proves who the person is; it does not approve them.
func TestInvitedSignIn_PendingUserStaysPending(t *testing.T) {
	f := newInvitedFixture(t, config.ProvisionKnown, "ann@gmail.com")
	pending := store.UserStatusPending
	if err := f.st.UserUpdate(context.Background(), "acme", "cust", store.UserPatch{Status: &pending}); err != nil {
		t.Fatal(err)
	}
	f.as("g-1", "ann@gmail.com", nil)
	if got := f.linkedTo("g-1"); got != "cust" {
		t.Fatalf("linked to %q, want cust", got)
	}
	if u, err := f.st.UserGet(context.Background(), "acme", "cust"); err != nil || u.Status != pending {
		t.Errorf("user = %+v, %v; want still pending", u, err)
	}
	g, _ := f.s.configuredGate("idp")
	a := assertion("g-1", nil)
	a.Issuer = f.p.Issuer
	if out, err := f.s.provisionOrRefuse(context.Background(), g, a, ""); err != nil || !out.Pending {
		t.Errorf("the next sign-in = %+v, %v; want pending", out, err)
	}
}

// From the operator's call to the person's session, on the google preset.
func TestInvitedSignIn_FromTheRouteToTheSession(t *testing.T) {
	f := newInvitedFixture(t, config.ProvisionKnown, "")
	ts := httptest.NewServer(f.s.Mux())
	t.Cleanup(ts.Close)
	code, raw := bearerCall(t, ts, "legacy", "POST", invitationsPath+"?tenant=acme", `{"gate":"idp","email":"Ann@Corp.example","create":{}}`)
	var made struct{ ID, Subject string }
	if err := json.Unmarshal([]byte(raw), &made); code != 201 || err != nil || made.Subject == "" {
		t.Fatalf("invite = %d %s", code, raw)
	}
	rec := f.as("g-1", "ann@corp.example", map[string]any{"hd": "corp.example"})
	if !f.signedIn(rec) || cookieNamed(rec, sessionCookiePlain) == nil {
		t.Fatalf("sign-in = %d %q, reasons %v", rec.Code, rec.Header().Get("Location"), f.reasons())
	}
	if got := f.linkedTo("g-1"); got != made.Subject {
		t.Errorf("linked to %q, want %q", got, made.Subject)
	}
	if row, err := f.st.GateInvitationGet(context.Background(), "acme", made.ID); err != nil || row.UsedSubject != "g-1" {
		t.Errorf("invitation = %+v, %v; want used by g-1", row, err)
	}
}

// overtakenStore runs overtake once, just before the named step of a
// redemption: another sign-in that gets there first.
type overtakenStore struct {
	store.Store
	step     string
	overtake func()
}

func (o *overtakenStore) at(step string) {
	if step == o.step && o.overtake != nil {
		run := o.overtake
		o.overtake = nil
		run()
	}
}

func (o *overtakenStore) GateInvitationOpen(ctx context.Context, gate, email string) (store.GateInvitationRow, error) {
	o.at("open")
	return o.Store.GateInvitationOpen(ctx, gate, email)
}

func (o *overtakenStore) GateInvitationRedeem(ctx context.Context, id string, ident store.UserIdentityRow) ([]store.GateInvitationRow, bool, error) {
	o.at("redeem")
	return o.Store.GateInvitationRedeem(ctx, id, ident)
}

// One account signing in twice at once on a gate that makes users: the slower
// sign-in finds the invitation taken by its own twin, and must become the same
// user rather than a new one.
func TestInvitedSignIn_TheSameAccountTwiceAtOnceIsOneUser(t *testing.T) {
	for _, step := range []string{"open", "redeem"} {
		f := newInvitedFixture(t, config.ProvisionAuto, "ann@gmail.com")
		g, _ := f.s.configuredGate("idp")
		signIn := func() (identityLogin, error) {
			a := assertion("g-1", map[string]any{"email_verified": true})
			a.Issuer, a.Email = f.p.Issuer, "ann@gmail.com"
			return f.s.provisionOrRefuse(context.Background(), g, a, "")
		}
		var first identityLogin
		var firstErr error
		f.s.store = &overtakenStore{Store: f.st, step: step, overtake: func() { first, firstErr = signIn() }}
		second, err := signIn()
		if firstErr != nil || err != nil || first.Subject != "cust" || second.Subject != "cust" {
			t.Errorf("overtaken at %s: %+v, %v and %+v, %v; want both cust", step, first, firstErr, second, err)
		}
		if _, err := f.st.UserGet(context.Background(), "acme", "idp:g-1"); !isNotFound(err) {
			t.Errorf("overtaken at %s: a user of the account's own was made: %v", step, err)
		}
	}
}

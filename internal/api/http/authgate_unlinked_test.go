package http

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// completeLinkFrom finishes a link of the provider account sub at the idp gate,
// asked for by a session of the subject whose credential is credKind, and
// returns where the browser is sent.
func (f *oidcFixture) completeLinkFrom(t *testing.T, subject, credKind, sub string) string {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	hash := "sess-" + subject + credKind + now.Format(time.RFC3339Nano)
	if err := f.st.UISessionCreate(ctx, store.UISessionRow{SessionHash: hash, TenantID: "acme", Subject: subject, Gate: "other",
		CredKind: credKind, CredRef: subject, CredMAC: "m", CreatedAt: now, LastSeenAt: now, AuthTime: now,
		IdleExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := f.s.identityGate("idp")
	rec := httptest.NewRecorder()
	f.s.completeLink(rec, httptest.NewRequest(http.MethodGet, "/v1/_auth/callback/idp", nil), cfg,
		store.AuthLoginStateRow{Reauth: true, LinkTenant: "acme", LinkSubject: subject, LinkSessionHash: hash}, assertion(sub, nil))
	return rec.Header().Get("Location")
}

func (f *oidcFixture) unlinkIDP(t *testing.T, subject string, by unlinkMemory) {
	t.Helper()
	if done, err := f.s.endGateIdentityAccess(context.Background(), "acme", subject, "idp", by); err != nil || !done.removed {
		t.Fatalf("unlink = %+v %v", done, err)
	}
}

// An account an operator unlinked is an operator's to bring back: neither the
// user's own other sign-ins nor another user of the tenant can link it. One
// the user unlinked is theirs to link again, and nobody else's.
func TestLink_WhoMayBringAnUnlinkedAccountBack(t *testing.T) {
	f := newOIDCFixture(t, config.AuthIdentityMap{Tenant: "acme"}, nil)
	ctx := context.Background()
	for _, sub := range []string{"alice", "bob"} {
		if err := f.st.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: sub, AccessMode: "tenant", Status: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	const linked, refused = "/ui/account?linked=idp", "/ui/account?link_error=account_unlinked"
	want := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %q, want %q", what, got, want)
		}
	}
	want("the first link", f.completeLinkFrom(t, "alice", credKindPassword, "u-9"), linked)
	f.unlinkIDP(t, "alice", unlinkedByUser)
	want("another user's link of an account alice unlinked", f.completeLinkFrom(t, "bob", credKindPassword, "u-9"), refused)
	want("alice's own link again", f.completeLinkFrom(t, "alice", credKindPassword, "u-9"), linked)
	if ev := lastEvent(t, f.sink, "auth_identity_linked"); ev.AuthGate != "idp" || !strings.Contains(ev.AuthReason, `unlinked from "alice" by the user`) ||
		ev.ActorSubject != "alice" || strings.Contains(ev.AuthReason, "u-9") {
		t.Errorf("audit of the link that ended an unlink = %+v", ev)
	}

	f.unlinkIDP(t, "alice", unlinkedByOperator)
	for _, kind := range []string{credKindPassword, credKindPasskey, credKindIdentity} {
		for _, sub := range []string{"alice", "bob"} {
			want(sub+"'s link from a "+kind+" session after an operator's unlink", f.completeLinkFrom(t, sub, kind, "u-9"), refused)
		}
	}
	if _, err := f.st.UserIdentityGet(ctx, "idp", testIssuer, "u-9"); !isNotFound(err) {
		t.Errorf("the account an operator unlinked is linked again: %v", err)
	}
	if ev := lastEvent(t, f.sink, "auth_link_refused"); ev.AuthGate != "idp" || !strings.Contains(ev.AuthReason, "unlinked") {
		t.Errorf("audit of the refusal = %+v", ev)
	}
}

// The refused sign-in's record names the gate and the user the account was
// unlinked from; the operator's link says that it ended an unlink.
func TestUnlink_TheRecordsNameTheUserAndTheGate(t *testing.T) {
	f := newAppFixture(t, "tenant")
	if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusNoContent {
		t.Fatalf("unlink = %d %s", rec.Code, rec.Body.String())
	}
	if err := f.signInError("100"); !errors.Is(err, errAccountUnlinked) {
		t.Fatalf("sign-in = %v", err)
	}
	if ev := lastEvent(t, f.sink, "auth_login_failed"); ev.AuthGate != "google" || ev.TargetTenant != "acme" || ev.TargetSubject != "google:100" {
		t.Errorf("the refused sign-in's record = %+v", ev)
	}
	if rec := f.relinkAs(opsOf("acme"), `{"gate":"google"}`); rec.Code != http.StatusOK {
		t.Fatalf("link again = %d %s", rec.Code, rec.Body.String())
	}
	if ev := lastEvent(t, f.sink, "auth_identity_linked"); ev.AuthGate != "google" || !strings.Contains(ev.AuthReason, `unlinked from "google:100" by an operator`) {
		t.Errorf("the link's record = %+v", ev)
	}
}

// A request that names the account settles which of several to link; a name the
// user never held is refused like any other account.
func TestRelink_TheRequestMayNameTheAccount(t *testing.T) {
	f := newAppFixture(t, "tenant")
	for _, ext := range []string{"100", "666"} {
		if ext != "100" {
			if err := f.st.UserIdentityLink(context.Background(), store.UserIdentityRow{TenantID: "acme", Subject: "google:100", Gate: "google",
				Issuer: testIssuer, ExternalSubject: ext, CreatedAt: time.Now()}, true); err != nil {
				t.Fatal(err)
			}
		}
		if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusNoContent {
			t.Fatalf("unlink %s = %d %s", ext, rec.Code, rec.Body.String())
		}
	}
	if rec := f.relinkAs(opsOf("acme"), `{"gate":"google","external_subject":"777"}`); rec.Code != http.StatusForbidden {
		t.Errorf("an account never unlinked from the user = %d %s, want 403", rec.Code, rec.Body.String())
	}
	if rec := f.relinkAs(opsOf("acme"), `{"gate":"google","external_subject":"100"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"external_subject":"100"`) {
		t.Fatalf("link the named account = %d %s", rec.Code, rec.Body.String())
	}
	if err := f.signInError("100"); err != nil {
		t.Errorf("sign-in with the named account = %v", err)
	}
	if err := f.signInError("666"); !errors.Is(err, errAccountUnlinked) {
		t.Errorf("sign-in with the other one = %v, want still unlinked", err)
	}
}

// unlinkBeforeCreate unlinks the account between a sign-in's decision to link
// it and the insert.
type unlinkBeforeCreate struct {
	store.Store
	t *testing.T
}

func (u *unlinkBeforeCreate) UserIdentityCreate(ctx context.Context, row store.UserIdentityRow) error {
	if err := u.Store.UserIdentityCreate(ctx, row); err != nil {
		u.t.Fatal(err)
	}
	if _, ok, err := u.Store.UserIdentityUnlink(ctx, row.TenantID, row.Subject, row.Gate, true, time.Now().UTC()); err != nil || !ok {
		u.t.Fatalf("unlink = %v, %v", ok, err)
	}
	return u.Store.UserIdentityCreate(ctx, row)
}

func TestUnlink_ASignInThatDecidedBeforeItDoesNotUndoIt(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.s.store = &unlinkBeforeCreate{Store: f.st, t: t}
	if err := f.signInError("102"); !errors.Is(err, errAccountUnlinked) {
		t.Fatalf("sign-in raced by an unlink = %v, want it refused as unlinked", err)
	}
	if _, err := f.st.UserIdentityGet(context.Background(), "google", testIssuer, "102"); !isNotFound(err) {
		t.Errorf("the account is linked after the unlink: %v", err)
	}
}

// The memory is one gate's: a second gate for the same provider that the
// person linked stays a way in, and one that follows the first gate's users
// (same_subject_as) no longer finds this user.
func TestUnlink_ASecondGateOfTheSameProvider(t *testing.T) {
	ctx := context.Background()
	for name, linkedBefore := range map[string]bool{"linked before the unlink": true, "never used": false} {
		t.Run(name, func(t *testing.T) {
			f := newAppFixture(t, "tenant")
			second := identityGateCfg("google-eu", config.AuthIdentityMap{Tenant: "acme", SameSubjectAs: "google"})
			f.s.cfg().ResolvedAuth.Gates = append(f.s.cfg().ResolvedAuth.Gates, second)
			if linkedBefore {
				if out, err := f.s.provisionOrRefuse(ctx, second, assertion("100", nil), ""); err != nil || out.Subject != "google:100" {
					t.Fatalf("the second gate's first sign-in = %+v, %v", out, err)
				}
			}
			if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusNoContent {
				t.Fatalf("unlink = %d %s", rec.Code, rec.Body.String())
			}
			out, err := f.s.provisionOrRefuse(ctx, second, assertion("100", nil), "")
			if linkedBefore && (err != nil || out.Subject != "google:100") {
				t.Errorf("the second gate's own link = %+v, %v; want it to stand", out, err)
			}
			if !linkedBefore && !errors.Is(err, errIdentityRefused) {
				t.Errorf("the second gate signed the unlinked account in as %+v (%v), want refused", out, err)
			}
			if err := f.signInError("100"); !errors.Is(err, errAccountUnlinked) {
				t.Errorf("the first gate = %v, want still unlinked", err)
			}
		})
	}
}

// Deleting the user forgets the unlink with them. Under provision: auto the
// account then signs in as a new user, with nothing of the old one's.
func TestUnlink_IsForgottenWithTheUserAndTheAccountReturnsAsANewOne(t *testing.T) {
	f := newAppFixture(t, "tenant")
	ctx := context.Background()
	if _, err := f.st.GroupCreate(ctx, store.GroupRow{TenantID: "acme", Name: "admins"}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: "acme", GroupName: "admins", MemberKind: store.GroupMemberUser, MemberID: "google:100"}); err != nil {
		t.Fatal(err)
	}
	if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusNoContent {
		t.Fatalf("unlink = %d %s", rec.Code, rec.Body.String())
	}
	r := httptest.NewRequest(http.MethodDelete, "/v1/_users/google:100", nil)
	r.SetPathValue("subject", "google:100")
	rec := httptest.NewRecorder()
	f.s.handleDeleteUser(rec, r.WithContext(auth.WithPrincipal(ctx, opsOf("acme"))))
	if rec.Code >= 300 {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	g, _ := f.s.identityGate("google")
	out, err := f.s.provisionOrRefuse(ctx, g, assertion("100", nil), "")
	if err != nil || !out.Created {
		t.Fatalf("sign-in after the user was deleted = %+v, %v; want a new user", out, err)
	}
	if groups, err := f.st.GroupsOfSubject(ctx, "acme", out.Subject); err != nil || len(groups) != 0 {
		t.Errorf("the new user's groups = %v, %v; want none of the old one's", groups, err)
	}
}

// An erased user's name is never given again, so the account the gate names it
// for makes no user either.
func TestUnlink_AnErasedUsersAccountStaysOut(t *testing.T) {
	f := newAppFixture(t, "tenant")
	if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusNoContent {
		t.Fatalf("unlink = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := f.st.UserErase(context.Background(), "acme", "google:100", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := f.signInError("100"); !errors.Is(err, errUserDisabled) {
		t.Errorf("sign-in after the erasure = %v, want refused", err)
	}
}

// What an invitation has to be to let an unlinked account back in through a
// sign-in: made after the unlink, and an operator's when an operator unlinked.
func TestInvitedSignIn_WhichInvitationLiftsAnUnlink(t *testing.T) {
	for name, c := range map[string]struct {
		by     unlinkMemory
		invite func(f invitedFixture)
		as     string // the user it lets in, "" for refused
	}{
		"older, for another user at the address": {unlinkedByOperator, func(f invitedFixture) {
			f.user("mate")
			f.invite("giv-2", "mate", "ann@gmail.com", time.Hour) // made 48 hours ago
		}, ""},
		"later, a manager's":                          {unlinkedByOperator, func(f invitedFixture) { f.managerInvite("giv-2", "cust", "ann@gmail.com") }, ""},
		"later, an operator's":                        {unlinkedByOperator, func(f invitedFixture) { f.operatorInvite("giv-2", "cust", "ann@gmail.com") }, "cust"},
		"later, a manager's, after a person's unlink": {unlinkedByUser, func(f invitedFixture) { f.managerInvite("giv-2", "cust", "ann@gmail.com") }, "cust"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newInvitedFixture(t, config.ProvisionKnown, "ann@gmail.com")
			if rec := f.as("g-1", "ann@gmail.com", nil); !f.signedIn(rec) {
				t.Fatalf("invited sign-in = %q", rec.Header().Get("Location"))
			}
			if done, err := f.s.endGateIdentityAccess(context.Background(), "acme", "cust", "idp", c.by); err != nil || !done.removed {
				t.Fatalf("unlink = %+v, %v", done, err)
			}
			c.invite(f)
			rec := f.as("g-1", "ann@gmail.com", nil)
			if got := f.linkedTo("g-1"); got != c.as || f.signedIn(rec) != (c.as != "") {
				t.Fatalf("sign-in = %q, linked to %q; want %q", rec.Header().Get("Location"), got, c.as)
			}
			if c.as == "" {
				if code := loginErrorCode(t, rec); code != "account_unlinked" {
					t.Errorf("the page says %q, want account_unlinked", code)
				}
				return
			}
			if ev := lastEvent(t, f.sink, auditInviteRedeemed); ev.AuthGate != "idp" || !strings.Contains(ev.AuthReason, `unlinked from "cust"`) {
				t.Errorf("the redemption's record = %+v", ev)
			}
		})
	}
}

// A person invited to the gate may link their account from the account page
// instead. The invitation then stays open, until the unlink: a held one is not a
// way round it.
func TestUnlink_EndsTheUsersOpenInvitationsAtTheGate(t *testing.T) {
	f := newInvitedFixture(t, config.ProvisionKnown, "ann@gmail.com")
	ctx := context.Background()
	if err := f.st.UserIdentityLink(ctx, store.UserIdentityRow{TenantID: "acme", Subject: "cust", Gate: "idp", Issuer: f.p.Issuer,
		ExternalSubject: "g-1", CreatedAt: time.Now().UTC()}, false); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodDelete, "/v1/_users/cust/identities/idp", nil)
	r.SetPathValue("subject", "cust")
	r.SetPathValue("gate", "idp")
	rec := httptest.NewRecorder()
	f.s.handleUnlinkUserIdentity(rec, r.WithContext(auth.WithPrincipal(ctx, opsOf("acme"))))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("unlink = %d %s", rec.Code, rec.Body.String())
	}
	if inv, err := f.st.GateInvitationGet(ctx, "acme", "giv-1"); err != nil || inv.Open() {
		t.Errorf("the invitation after the unlink = %+v, %v; want ended", inv, err)
	}
	if ev := lastEvent(t, f.sink, auditInviteEnded); ev.AuthRecordID != "giv-1" || ev.ActorSubject != "ops" || ev.TargetSubject != "cust" {
		t.Errorf("the ended invitation's record = %+v", ev)
	}
	if code := loginErrorCode(t, f.as("g-1", "ann@gmail.com", nil)); code != "account_unlinked" {
		t.Errorf("the next sign-in = %q, want account_unlinked", code)
	}
}

// A gate that leaves the config takes along the app sign-ins approved from a
// pasted token of its own, with their access tokens.
func TestReloadConfig_ARemovedGateEndsPastedTokenSignIns(t *testing.T) {
	f := newAppFixture(t, "tenant")
	ctx := context.Background()
	tok, _, err := f.s.issueGateToken(ctx, "acme", "google:100", "google", time.Hour, auth.Restrictions{})
	if err != nil {
		t.Fatal(err)
	}
	pasted := &appFixture{s: f.s, st: f.st, sink: f.sink, cookie: mustSession(t, f.s, tok)}
	access, refresh := pasted.signIn(t)
	if code, _ := f.bearerMe(t, access); code != http.StatusOK {
		t.Fatalf("the app token before = %d", code)
	}
	prev, next := f.s.cfg(), *f.s.cfg()
	next.ResolvedAuth.Gates = nil
	for _, g := range prev.ResolvedAuth.Gates {
		if g.Name != "google" {
			next.ResolvedAuth.Gates = append(next.ResolvedAuth.Gates, g)
		}
	}
	if failed := f.s.endRemovedGatesAppSignIns(ctx, prev, &next); failed != 0 {
		t.Fatalf("%d gates failed", failed)
	}
	f.wantSignInOver(t, access, refresh)
}

// A user whose account was unlinked at a SCIM gate: the provider's update is
// refused for good, not as a fault to repeat, and what it narrows is applied.
func TestSCIM_AnUpdateOfAnUnlinkedUserIsRefusedAndStillNarrows(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, authoritative: true})
	ctx := context.Background()
	id, subject := f.scimUser(t, bSCIMAcme, "bob@acme.test")
	mode := func(m string) string {
		return scimPatchBody(t, map[string]any{"op": "replace", "path": scimSchemaExt + ":accessMode", "value": m})
	}
	if code, body := f.call(t, bSCIMAcme, "PATCH", "/scim/v2/Users/"+id, mode("tenant")); code != http.StatusOK {
		t.Fatalf("raise = %d %v", code, body)
	}
	if done, err := f.srv.endGateIdentityAccess(ctx, "acme", subject, "okta", unlinkedByOperator); err != nil || !done.removed {
		t.Fatalf("unlink = %+v, %v", done, err)
	}
	for _, c := range []struct{ asked, want string }{{"isolated", "isolated"}, {"tenant", "isolated"}} {
		code, body := f.call(t, bSCIMAcme, "PATCH", "/scim/v2/Users/"+id, mode(c.asked))
		if detail, _ := body["detail"].(string); code != http.StatusForbidden || !strings.Contains(detail, "unlinked") {
			t.Errorf("accessMode %s = %d %v, want 403 and why", c.asked, code, body)
		}
		if u, err := f.st.UserGet(ctx, "acme", subject); err != nil || u.AccessMode != c.want {
			t.Errorf("after accessMode %s the user is %q (%v), want %s", c.asked, u.AccessMode, err, c.want)
		}
	}
	if ids, err := f.st.UserIdentityListSubject(ctx, "acme", subject); err != nil || len(ids) != 0 {
		t.Errorf("the updates linked the account again: %+v, %v", ids, err)
	}
	off := scimPatchBody(t, map[string]any{"op": "replace", "path": "active", "value": false})
	if code, body := f.call(t, bSCIMAcme, "PATCH", "/scim/v2/Users/"+id, off); code != http.StatusOK {
		t.Errorf("deactivating the unlinked user = %d %v, want 200", code, body)
	}
}

// A SCIM group push reaches a user whose account was unlinked from the gate
// only where it takes a membership away. The other members sync as they always
// do, the provider is not told to repeat the push, and once an operator links
// the account again the next update of the user adds what was held back.
func TestSCIM_AGroupPushTakesFromAnUnlinkedUserAndNeverGives(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	ctx := context.Background()
	bobID, bob := f.scimUser(t, bSCIMAcme, "bob@acme.test")
	aliceID, alice := f.scimUser(t, bSCIMAcme, "alice@acme.test")
	push := func(method, path, name string, want int, ids ...string) string {
		t.Helper()
		members := []map[string]string{}
		for _, id := range ids {
			members = append(members, map[string]string{"value": id})
		}
		code, body := f.call(t, bSCIMAcme, method, "/scim/v2/Groups"+path, jsonBody(t, map[string]any{"displayName": name, "members": members}))
		if code != want {
			t.Fatalf("%s group %s = %d %v, want %d", method, name, code, body, want)
		}
		id, _ := body["id"].(string)
		return id
	}
	in := func(subject, group string) bool {
		t.Helper()
		groups, err := f.st.GroupsOfSubject(ctx, "acme", subject)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(groups, group)
	}
	old := push("POST", "", "Old", http.StatusCreated, bobID)
	sales := push("POST", "", "Sales", http.StatusCreated)
	if !in(bob, "old") {
		t.Fatal("a linked member was not added")
	}
	if done, err := f.srv.endGateIdentityAccess(ctx, "acme", bob, "okta", unlinkedByOperator); err != nil || !done.removed {
		t.Fatalf("unlink = %+v, %v", done, err)
	}

	push("PUT", "/"+sales, "Sales", http.StatusOK, bobID, aliceID)
	if in(bob, "sales") {
		t.Error("a group push added a membership to the unlinked user")
	}
	if !in(alice, "sales") {
		t.Error("the linked member of the same push was not added")
	}
	push("POST", "", "Fresh", http.StatusCreated, bobID)
	if _, err := f.st.GroupGet(ctx, "acme", "fresh"); !isNotFound(err) || in(bob, "fresh") {
		t.Errorf("a group was made for the unlinked user alone: %v", err)
	}
	if refused := f.auditOf("auth_gate_sync_refused"); len(refused) == 0 || refused[0].TargetSubject != bob || !strings.Contains(refused[0].AuthReason, "unlinked") {
		t.Errorf("the memberships held back are not on the record: %+v", refused)
	}
	push("PUT", "/"+old, "Old", http.StatusOK, aliceID)
	if in(bob, "old") {
		t.Error("a group push did not take the unlinked user's membership away")
	}

	if err := f.st.UserIdentityLink(ctx, store.UserIdentityRow{TenantID: "acme", Subject: bob, Gate: "okta", ExternalSubject: bobID,
		CreatedAt: time.Now().UTC()}, true); err != nil {
		t.Fatal(err)
	}
	mode := scimPatchBody(t, map[string]any{"op": "replace", "path": scimSchemaExt + ":accessMode", "value": "isolated"})
	if code, body := f.call(t, bSCIMAcme, "PATCH", "/scim/v2/Users/"+bobID, mode); code != http.StatusOK || !in(bob, "sales") {
		t.Errorf("after an operator linked the account again: %d %v, in sales = %v", code, body, in(bob, "sales"))
	}
}

// An update of an unlinked user also takes away a membership the gate gave and
// its SCIM groups no longer assert (one a failed push left behind), and leaves a
// local group alone.
func TestSCIM_AnUpdateOfAnUnlinkedUserTakesStaleMembershipsAway(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	ctx := context.Background()
	id, subject := f.scimUser(t, bSCIMAcme, "bob@acme.test")
	for _, g := range []struct{ name, external, by string }{
		{"stale", "okta:stale", "gate:okta"}, {"local", "", "acme-op"},
	} {
		if _, err := f.st.GroupCreate(ctx, store.GroupRow{TenantID: "acme", Name: g.name, ExternalID: g.external}); err != nil {
			t.Fatal(err)
		}
		if err := f.st.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: "acme", GroupName: g.name, MemberKind: store.GroupMemberUser,
			MemberID: subject, AddedBy: g.by}); err != nil {
			t.Fatal(err)
		}
	}
	if done, err := f.srv.endGateIdentityAccess(ctx, "acme", subject, "okta", unlinkedByOperator); err != nil || !done.removed {
		t.Fatalf("unlink = %+v, %v", done, err)
	}
	name := scimPatchBody(t, map[string]any{"op": "replace", "path": "displayName", "value": "Bob"})
	if code, body := f.call(t, bSCIMAcme, "PATCH", "/scim/v2/Users/"+id, name); code != http.StatusForbidden {
		t.Errorf("update = %d %v, want 403", code, body)
	}
	if groups, err := f.st.GroupsOfSubject(ctx, "acme", subject); err != nil || !slices.Equal(groups, []string{"everyone", "local"}) {
		t.Errorf("after the update the user is in %v, %v; want the stale membership gone and nothing else", groups, err)
	}
}

const (
	unlinkedDenyRules  = `[{"effect":"deny","actions":["invoke"],"resources":["tool:Bash"]}]`
	unlinkedAllowRules = `[{"effect":"allow","actions":["invoke"],"resources":["tool:Read"]}]`
)

// bindGroup stores a list of its own for group, bound to it. The group need not
// exist yet.
func (f *gateFixture) bindGroup(t *testing.T, group, rules string) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.st.AclDefPut(ctx, store.AclDefRow{TenantID: "acme", Name: group + "-list", Rules: []byte(rules)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AclBindingPut(ctx, store.AclBindingRow{TenantID: "acme", ACLName: group + "-list", SubjectKind: "group", SubjectID: group}); err != nil {
		t.Fatal(err)
	}
}

// Whoever unlinked the account, a push takes the user out of a group whatever
// its lists hold, as it does any user, except where a locked deny list keeps
// the membership (unattendedLocks). An operator's unlink also holds every join,
// one of a group that only denies included, since a group's name may open more
// than its lists say. A user's own unlink holds none: nobody sheds what the
// provider restricts later by unlinking their account.
func TestSCIM_OnlyAnOperatorsUnlinkHoldsTheJoinsOfAGroupPush(t *testing.T) {
	pushed := []string{"new-deny", "new-mixed", "new-allow", "nested-deny", "patched-deny", "patched-allow"}
	for by, memory := range map[string]unlinkMemory{"the user": unlinkedByUser, "an operator": unlinkedByOperator} {
		t.Run("unlinked by "+by, func(t *testing.T) {
			f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
			f.srv.SetACLResolver(aclres.New(f.st, authz.ModeCompat, 0))
			ctx := context.Background()
			bobID, bob := f.scimUser(t, bSCIMAcme, "bob@acme.test")
			for group, rules := range map[string]string{
				"had-deny": unlinkedDenyRules, "had-mixed": mixedRules, "had-allow": unlinkedAllowRules,
				"new-deny": unlinkedDenyRules, "new-mixed": mixedRules, "new-allow": unlinkedAllowRules,
				"patched-deny": unlinkedDenyRules, "patched-allow": unlinkedAllowRules,
				"outer-allow": unlinkedAllowRules, "nested-deny": unlinkedDenyRules,
				"had-locked": `[{"effect":"deny","actions":["retire"],"resources":["def:acl/had-locked-list"]}]`,
			} {
				f.bindGroup(t, group, rules)
			}
			member := []map[string]string{{"value": bobID}}
			push := func(method, path string, want int, body map[string]any) string {
				t.Helper()
				code, out := f.call(t, bSCIMAcme, method, "/scim/v2/Groups"+path, jsonBody(t, body))
				if code != want {
					t.Fatalf("%s %v = %d %v, want %d", method, body, code, out, want)
				}
				id, _ := out["id"].(string)
				return id
			}
			ids := map[string]string{}
			had := []string{"had-deny", "had-mixed", "had-allow", "had-nothing", "had-locked"}
			for _, g := range had {
				ids[g] = push("POST", "", http.StatusCreated, map[string]any{"displayName": g, "members": member})
			}
			// A group that only denies, inside one that allows.
			for name, external := range map[string]string{"outer-allow": "", "nested-deny": "okta:nested-deny"} {
				if _, err := f.st.GroupCreate(ctx, store.GroupRow{TenantID: "acme", Name: name, ExternalID: external}); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.st.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: "acme", GroupName: "outer-allow",
				MemberKind: store.GroupMemberGroup, MemberID: "nested-deny"}); err != nil {
				t.Fatal(err)
			}
			for _, g := range []string{"patched-deny", "patched-allow"} {
				ids[g] = push("POST", "", http.StatusCreated, map[string]any{"displayName": g})
			}
			if done, err := f.srv.endGateIdentityAccess(ctx, "acme", bob, "okta", memory); err != nil || !done.removed {
				t.Fatalf("unlink = %+v, %v", done, err)
			}

			for _, g := range []string{"new-deny", "new-mixed", "new-allow", "nested-deny"} {
				push("POST", "", http.StatusCreated, map[string]any{"displayName": g, "members": member})
			}
			for _, g := range []string{"patched-deny", "patched-allow"} {
				push("PATCH", "/"+ids[g], http.StatusOK, map[string]any{"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
					"Operations": []map[string]any{{"op": "add", "path": "members", "value": member}}})
			}
			for _, g := range had {
				push("PUT", "/"+ids[g], http.StatusOK, map[string]any{"displayName": g, "members": []any{}})
			}
			joins := memory == unlinkedByUser
			want := []string{"everyone", "had-locked"}
			if joins {
				want = append(want, pushed...)
			}
			slices.Sort(want)
			if groups, err := f.st.GroupsOfSubject(ctx, "acme", bob); err != nil || !slices.Equal(groups, want) {
				t.Errorf("the unlinked user is in %v, %v; want %v", groups, err, want)
			}
			for _, g := range pushed {
				recorded := f.auditHas(func(e audit.Event) bool {
					return e.Action == "auth_gate_sync_refused" && e.TargetSubject == bob && strings.Contains(e.AuthReason, g)
				})
				if recorded == joins {
					t.Errorf("a join held back at %s is on the record: %v, want %v", g, recorded, !joins)
				}
			}
		})
	}
}

// Whether one member's account is unlinked cannot be read: that member only
// loses what an unlinked one would, every other member syncs (the stored SCIM
// membership leaves a repeated push nothing to do), and the push says so.
func TestSCIM_AMemberWhoseAccountCannotBeReadHoldsNobodyElseUp(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	ctx := context.Background()
	ids, subs := []string{}, []string{}
	for _, n := range []string{"a", "b", "c"} {
		id, sub := f.scimUser(t, bSCIMAcme, n+"@acme.test")
		ids, subs = append(ids, id), append(subs, sub)
	}
	// Members sync in the order of their subjects: the first one fails.
	slices.Sort(ids)
	slices.Sort(subs)
	put := func(path, method, name string, want int, members ...string) string {
		t.Helper()
		ms := []map[string]string{}
		for _, id := range members {
			ms = append(ms, map[string]string{"value": id})
		}
		code, body := f.call(t, bSCIMAcme, method, "/scim/v2/Groups"+path, jsonBody(t, map[string]any{"displayName": name, "members": ms}))
		if code != want {
			t.Fatalf("%s %s = %d %v, want %d", method, name, code, body, want)
		}
		id, _ := body["id"].(string)
		return id
	}
	old := put("", "POST", "old", http.StatusCreated, ids...)
	fresh := put("", "POST", "fresh", http.StatusCreated)
	h := hook(f)
	h.failIdentityOf = ids[0]
	put("/"+old, "PUT", "old", http.StatusInternalServerError)
	put("/"+fresh, "PUT", "fresh", http.StatusInternalServerError, ids...)
	for i, sub := range subs {
		want := []string{"everyone", "fresh"}
		if i == 0 {
			want = []string{"everyone"}
		}
		if groups, err := f.st.GroupsOfSubject(ctx, "acme", sub); err != nil || !slices.Equal(groups, want) {
			t.Errorf("member %d is in %v, %v; want %v", i, groups, err, want)
		}
	}
}

// active: true never re-enables a user whose account was unlinked, though SCIM
// itself disabled them, and is refused before anything is written.
func TestSCIM_NeverReEnablesAnUnlinkedUser(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, authoritative: true})
	ctx := context.Background()
	id, subject := f.scimUser(t, bSCIMAcme, "bob@acme.test")
	active := func(v bool) string {
		return scimPatchBody(t, map[string]any{"op": "replace", "path": "active", "value": v})
	}
	if code, body := f.call(t, bSCIMAcme, "PATCH", "/scim/v2/Users/"+id, active(false)); code != http.StatusOK {
		t.Fatalf("deactivate = %d %v", code, body)
	}
	if done, err := f.srv.endGateIdentityAccess(ctx, "acme", subject, "okta", unlinkedByOperator); err != nil || !done.removed {
		t.Fatalf("unlink = %+v, %v", done, err)
	}
	name := scimPatchBody(t, map[string]any{"op": "replace", "path": "displayName", "value": "Bob"})
	if code, body := f.call(t, bSCIMAcme, "PATCH", "/scim/v2/Users/"+id, name); code != http.StatusOK {
		t.Errorf("an update that does not ask to re-enable = %d %v, want 200", code, body)
	}
	put := `{"userName":"robert@acme.test","active":true}`
	for _, c := range []struct{ method, body string }{{"PATCH", active(true)}, {"PUT", put}} {
		code, body := f.call(t, bSCIMAcme, c.method, "/scim/v2/Users/"+id, c.body)
		if detail, _ := body["detail"].(string); code != http.StatusForbidden || !strings.Contains(detail, "unlinked") {
			t.Errorf("%s active:true = %d %v, want 403 and why", c.method, code, body)
		}
		if got := f.status(t, "acme", subject); got != "disabled" {
			t.Errorf("after %s active:true the user is %s, want disabled", c.method, got)
		}
	}
	if evs := f.auditOf("auth_user_reactivated"); len(evs) != 0 {
		t.Errorf("a re-enable was recorded: %+v", evs)
	}
	if row, err := f.st.SCIMUserGet(ctx, "okta", "acme", id); err != nil || row.UserName != "bob@acme.test" {
		t.Errorf("a refused re-enable wrote the resource: %+v, %v", row, err)
	}
	if rm, err := f.st.AuthRemovalGet(ctx, "acme", subject); err != nil || rm.Gate != "okta" {
		t.Errorf("a refused re-enable touched the removal: %+v, %v", rm, err)
	}
}

// A member cannot unlink the account their SCIM provider manages, which would
// end the provider's updates of them: an operator does it. The user's list says
// so, their other accounts are theirs to unlink as before, and nothing of the
// refused one ends.
func TestUnlink_AMemberCannotUnlinkTheirSCIMAccount(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	ctx := context.Background()
	b, sub := f.passwordUser(t, "bob@acme.test")
	f.addLogin(t, "acme", sub, "okta", "scim-1")
	f.addLogin(t, "acme", sub, "github", "gh-1")
	path := "/v1/_users/" + url.PathEscape(sub) + "/identities"
	gates := func() []string {
		t.Helper()
		ids, err := f.st.UserIdentityListSubject(ctx, "acme", sub)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, id := range ids {
			out = append(out, id.Gate)
		}
		slices.Sort(out)
		return out
	}

	code, list := b.do("GET", path, "")
	marked := map[string]bool{}
	ids, _ := list["identities"].([]any)
	for _, v := range ids {
		id := v.(map[string]any)
		only, _ := id["operator_only_unlink"].(bool)
		marked[id["gate"].(string)] = only
	}
	if want := map[string]bool{"local": false, "okta": true, "github": false}; code != http.StatusOK || !maps.Equal(marked, want) {
		t.Errorf("list = %d, accounts only an operator unlinks = %v, want %v", code, marked, want)
	}

	code, body := b.do("DELETE", path+"/okta", "")
	if msg, _ := body["error"].(string); code != http.StatusForbidden || body["code"] != "scim_account" || !strings.Contains(msg, "operator") {
		t.Errorf("a member's unlink of their SCIM account = %d %v, want 403 scim_account and who may do it", code, body)
	}
	if got := gates(); !slices.Equal(got, []string{"github", "local", "okta"}) {
		t.Errorf("after the refusal the user holds %v", got)
	}
	if _, gone, err := f.st.UserIdentityUnlinked(ctx, "acme", "okta", "", "scim-1"); err != nil || gone {
		t.Errorf("the refused unlink is recorded: %v, %v", gone, err)
	}
	if code, body := b.do("DELETE", path+"/github", ""); code != http.StatusNoContent {
		t.Errorf("a member's unlink of another account = %d %v, want 204", code, body)
	}
	if code, body := f.call(t, bAcmeOp, "DELETE", path+"/okta", ""); code != http.StatusNoContent {
		t.Errorf("an operator's unlink of the SCIM account = %d %v, want 204", code, body)
	}
	if row, gone, err := f.st.UserIdentityUnlinked(ctx, "acme", "okta", "", "scim-1"); err != nil || !gone || !row.ByOperator {
		t.Errorf("the operator's unlink is remembered as %+v, %v, %v", row, gone, err)
	}
}

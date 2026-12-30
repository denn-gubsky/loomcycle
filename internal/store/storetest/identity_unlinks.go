package storetest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

func unlinkedAccount(t *testing.T, s store.Store, tenant, gate, issuer, external string) bool {
	t.Helper()
	_, out, err := s.UserIdentityUnlinked(context.Background(), tenant, gate, issuer, external)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// An unlink takes one gate's identity and remembers that account, by its
// tenant, gate, issuer and id, until somebody links it again.
func testUserIdentityUnlinkIsRememberedUntilLinkedAgain(t *testing.T, s store.Store) {
	ctx := context.Background()
	const iss = "https://idp.example.test"
	idp := store.UserIdentityRow{TenantID: "acme", Subject: "alice", Gate: "oidc", Issuer: iss, ExternalSubject: "sub-1",
		Email: "a@example.test", EmailVerified: true, CreatedAt: pwgT0}
	for _, r := range []store.UserIdentityRow{idp, pwgIdentity("acme", "alice", "alice")} {
		if err := s.UserIdentityCreate(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if gone, err := s.UserIdentityUnlinkListSubject(ctx, "acme", "alice"); err != nil || gone == nil || len(gone) != 0 {
		t.Fatalf("before an unlink = %v, %v; want an empty slice", gone, err)
	}
	at := pwgT0.Add(time.Hour)
	for _, miss := range [][3]string{{"other", "alice", "oidc"}, {"acme", "bob", "oidc"}, {"acme", "alice", "nope"}} {
		if _, ok, err := s.UserIdentityUnlink(ctx, miss[0], miss[1], miss[2], false, at); err != nil || ok {
			t.Fatalf("unlink %v = %v, %v; want nothing to unlink", miss, ok, err)
		}
	}
	if _, ok, err := s.UserIdentityUnlink(ctx, "acme", "alice", "oidc", false, at); err != nil || !ok {
		t.Fatalf("unlink = %v, %v", ok, err)
	}
	if _, err := s.UserIdentityGet(ctx, "oidc", iss, "sub-1"); !pwgNotFound(err) {
		t.Fatalf("the identity after the unlink: %v", err)
	}
	if _, err := s.UserIdentityGet(ctx, pwgGate, "", "alice"); err != nil {
		t.Fatalf("the other gate's identity went too: %v", err)
	}
	if !unlinkedAccount(t, s, "acme", "oidc", iss, "sub-1") {
		t.Fatal("the unlink was not remembered")
	}
	for name, k := range map[string][4]string{"tenant": {"other", "oidc", iss, "sub-1"}, "gate": {"acme", "okta", iss, "sub-1"},
		"issuer": {"acme", "oidc", "", "sub-1"}, "account": {"acme", "oidc", iss, "sub-2"}} {
		if unlinkedAccount(t, s, k[0], k[1], k[2], k[3]) {
			t.Errorf("another %s reads as unlinked", name)
		}
	}
	want := []store.UserIdentityUnlinkRow{{TenantID: "acme", Gate: "oidc", Issuer: iss, ExternalSubject: "sub-1", Subject: "alice", UnlinkedAt: at}}
	gone, err := s.UserIdentityUnlinkListSubject(ctx, "acme", "alice")
	if err != nil || len(gone) != 1 || !gone[0].UnlinkedAt.Equal(at) {
		t.Fatalf("list = %+v, %v; want %+v", gone, err, want)
	}
	gone[0].UnlinkedAt = at
	if !reflect.DeepEqual(gone, want) {
		t.Fatalf("list = %+v, want %+v", gone, want)
	}

	// A link the store refuses forgets nothing.
	other := idp
	other.Subject, other.ExternalSubject = "bob", "sub-bob"
	if err := s.UserIdentityCreate(ctx, other); err != nil {
		t.Fatal(err)
	}
	other.ExternalSubject = "sub-1"
	if err := s.UserIdentityLink(ctx, other, true); pwgConflictKind(err) != "user_identity" {
		t.Fatalf("linking a second account of the gate = %v, want a conflict", err)
	}
	if !unlinkedAccount(t, s, "acme", "oidc", iss, "sub-1") {
		t.Fatal("a refused link forgot the unlink")
	}
	if err := s.UserIdentityLink(ctx, idp, false); err != nil {
		t.Fatal(err)
	}
	if got, err := s.UserIdentityGet(ctx, "oidc", iss, "sub-1"); err != nil || got.Subject != "alice" || got.Email != idp.Email ||
		!got.EmailVerified || !got.CreatedAt.Equal(pwgT0) {
		t.Fatalf("linked again = %+v, %v", got, err)
	}
	if unlinkedAccount(t, s, "acme", "oidc", iss, "sub-1") {
		t.Fatal("linked again, and still remembered as unlinked")
	}

	// Linked by somebody else since and unlinked from them: the row is theirs.
	if _, _, err := s.UserIdentityUnlink(ctx, "acme", "alice", "oidc", false, at); err != nil {
		t.Fatal(err)
	}
	idp.Subject = "carol"
	if err := s.UserIdentityLink(ctx, idp, true); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.UserIdentityUnlink(ctx, "acme", "carol", "oidc", true, at.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("unlink of a remembered account = %v, %v", ok, err)
	}
	if gone, err := s.UserIdentityUnlinkListSubject(ctx, "acme", "alice"); err != nil || len(gone) != 0 {
		t.Errorf("alice's = %+v, %v; want none", gone, err)
	}
	if gone, err := s.UserIdentityUnlinkListSubject(ctx, "acme", "carol"); err != nil || len(gone) != 1 || !gone[0].UnlinkedAt.Equal(at.Add(time.Minute)) || !gone[0].ByOperator {
		t.Errorf("carol's = %+v, %v; want the later unlink", gone, err)
	}
}

// Deleting an identity, an external gate's own unlink, remembers nothing.
func testUserIdentityDeleteIsNotRemembered(t *testing.T, s store.Store) {
	ctx := context.Background()
	if err := s.UserIdentityCreate(ctx, pwgIdentity("acme", "alice", "alice")); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UserIdentityDelete(ctx, "acme", "alice", pwgGate); err != nil || !ok {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	if unlinkedAccount(t, s, "acme", pwgGate, "", "alice") {
		t.Error("a deleted identity reads as unlinked")
	}
}

// An invitation made after the unlink lets the account back in.
func testGateInvitationRedeemForgetsTheUnlink(t *testing.T, s store.Store) {
	ctx := context.Background()
	invitedUser(t, s, "acme", "alice")
	id := googleSignIn("acme", "alice", "g-1", pwgT0)
	if err := s.UserIdentityCreate(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.UserIdentityUnlink(ctx, "acme", "alice", invGate, false, pwgT0); err != nil || !ok {
		t.Fatalf("unlink = %v, %v", ok, err)
	}
	inv := gateInvitation("giv-1", "acme", "alice", "a@example.com")
	inv.CreatedAt = pwgT0.Add(time.Second)
	inviteTo(t, s, inv)
	id.CreatedAt = pwgT0.Add(time.Minute)
	if _, ok, err := s.GateInvitationRedeem(ctx, "giv-1", id); err != nil || !ok {
		t.Fatalf("redeem = %v, %v", ok, err)
	}
	if unlinkedAccount(t, s, "acme", invGate, id.Issuer, "g-1") {
		t.Error("still remembered as unlinked after the invitation linked it")
	}
}

// Who may link an unlinked account: an operator any, the user it was unlinked
// from the ones they unlinked themselves, and another user none.
func testUserIdentityLinkOfAnUnlinkedAccountNeedsWhoUnlinkedIt(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i, c := range []struct {
		name                                string
		unlinkedByOperator, linksAsOperator bool
		linker                              string
		want                                error
	}{
		{"own unlink, own link", false, false, "alice", nil},
		{"own unlink, another user's link", false, false, "bob", store.ErrIdentityUnlinked},
		{"operator's unlink, own link", true, false, "alice", store.ErrIdentityUnlinked},
		{"operator's unlink, another user's link", true, false, "bob", store.ErrIdentityUnlinked},
		{"operator's unlink, operator's link", true, true, "alice", nil},
		{"own unlink, operator's link to another user", false, true, "bob", nil},
	} {
		tenant := fmt.Sprintf("t-%d", i)
		id := googleSignIn(tenant, "alice", fmt.Sprintf("g-%d", i), pwgT0)
		if err := s.UserIdentityCreate(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.UserIdentityUnlink(ctx, tenant, "alice", invGate, c.unlinkedByOperator, pwgT0); err != nil || !ok {
			t.Fatalf("unlink = %v, %v", ok, err)
		}
		id.Subject = c.linker
		if err := s.UserIdentityLink(ctx, id, c.linksAsOperator); !errors.Is(err, c.want) {
			t.Errorf("%s = %v, want %v", c.name, err, c.want)
		}
		refused := c.want != nil
		if _, err := s.UserIdentityGet(ctx, invGate, id.Issuer, id.ExternalSubject); pwgNotFound(err) != refused {
			t.Errorf("%s: the identity after it: %v", c.name, err)
		}
		if unlinkedAccount(t, s, tenant, invGate, id.Issuer, id.ExternalSubject) != refused {
			t.Errorf("%s: remembered as unlinked = %v, want %v", c.name, !refused, refused)
		}
	}
}

// Linking an unlinked account again: a link by claim stays one, and the user's
// own keeps what it said.
func testUserIdentityLinkKeepsWhatTheLinkSaid(t *testing.T, s store.Store) {
	ctx := context.Background()
	const claim, person, operator = store.IdentityLandedByClaim, store.IdentityLandedByPerson, store.IdentityLandedByOperator
	for i, c := range []struct {
		was, now   string
		asOperator bool
		want       string
	}{
		{claim, operator, true, claim},
		{claim, person, false, claim},
		{"", person, false, ""},
		{"", operator, true, operator},
		{store.IdentityLandedByInvitation, claim, false, claim},
	} {
		id := googleSignIn("acme", fmt.Sprintf("u-%d", i), fmt.Sprintf("g-%d", i), pwgT0)
		id.LandedBy = c.was
		if err := s.UserIdentityCreate(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.UserIdentityUnlink(ctx, "acme", id.Subject, invGate, c.asOperator, pwgT0); err != nil || !ok {
			t.Fatalf("unlink = %v, %v", ok, err)
		}
		if gone, _, err := s.UserIdentityUnlinked(ctx, "acme", invGate, id.Issuer, id.ExternalSubject); err != nil || gone.LandedBy != c.was {
			t.Errorf("unlinked = %+v, %v; want landed by %q", gone, err, c.was)
		}
		id.LandedBy = c.now
		if err := s.UserIdentityLink(ctx, id, c.asOperator); err != nil {
			t.Fatal(err)
		}
		if got, err := s.UserIdentityGet(ctx, invGate, id.Issuer, id.ExternalSubject); err != nil || got.LandedBy != c.want {
			t.Errorf("%q linked again by %q = %+v, %v; want %q", c.was, c.now, got, err, c.want)
		}
	}
	// A sign-in replaces it only when it says something.
	for _, c := range [][2]string{{"", operator}, {claim, claim}, {"", claim}} {
		if err := s.UserIdentityRecordLogin(ctx, invGate, "https://idp", "g-3", "", false, c[0], pwgT0); err != nil {
			t.Fatal(err)
		}
		if got, err := s.UserIdentityGet(ctx, invGate, "https://idp", "g-3"); err != nil || got.LandedBy != c[1] {
			t.Errorf("after a sign-in saying %q = %+v, %v; want %q", c[0], got, err, c[1])
		}
	}
}

// What an invitation has to be to let an unlinked account back in: made after
// the unlink, and by an operator when an operator unlinked it. A refused one
// changes nothing.
func testGateInvitationRedeemNeedsAWordAboutTheUnlink(t *testing.T, s store.Store) {
	ctx := context.Background()
	at := pwgT0.Add(time.Hour)
	for i, c := range []struct {
		name                        string
		unlinkedByOperator, manager bool
		made                        time.Time
		invited                     string
		want                        bool
	}{
		{"older, same user", true, false, pwgT0, "alice", false},
		{"older, another user", true, false, pwgT0, "bob", false},
		{"older, own unlink", false, false, pwgT0, "alice", false},
		{"made at the same moment", true, false, at, "alice", false},
		{"later, an operator's", true, false, at.Add(time.Second), "alice", true},
		{"later, a manager's, operator's unlink", true, true, at.Add(time.Second), "alice", false},
		{"later, a manager's, own unlink", false, true, at.Add(time.Second), "alice", true},
	} {
		tenant, ext, inv := fmt.Sprintf("t-%d", i), fmt.Sprintf("g-%d", i), fmt.Sprintf("giv-%d", i)
		invitedUser(t, s, tenant, "alice")
		invitedUser(t, s, tenant, "bob")
		if err := s.UserIdentityCreate(ctx, googleSignIn(tenant, "alice", ext, pwgT0)); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.UserIdentityUnlink(ctx, tenant, "alice", invGate, c.unlinkedByOperator, at); err != nil || !ok {
			t.Fatalf("unlink = %v, %v", ok, err)
		}
		row := gateInvitation(inv, tenant, c.invited, ext+"@example.com")
		row.CreatedAt, row.IssuedByManager = c.made, c.manager
		inviteTo(t, s, row)
		if _, ok, err := s.GateInvitationRedeem(ctx, inv, googleSignIn(tenant, c.invited, ext, at.Add(time.Minute))); err != nil || ok != c.want {
			t.Errorf("%s: redeemed = %v, %v; want %v", c.name, ok, err, c.want)
		}
		if open := invitationOf(t, s, tenant, inv).Open(); open == c.want {
			t.Errorf("%s: the invitation is open = %v", c.name, open)
		}
		if _, err := s.UserIdentityGet(ctx, invGate, "https://idp", ext); pwgNotFound(err) == c.want {
			t.Errorf("%s: the identity after it: %v", c.name, err)
		}
		if unlinkedAccount(t, s, tenant, invGate, "https://idp", ext) == c.want {
			t.Errorf("%s: remembered as unlinked = %v", c.name, c.want)
		}
	}
}

// An unlink ends the user's open invitations at that gate, and only those.
func testUserIdentityUnlinkEndsTheUsersOpenInvitationsAtTheGate(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, sub := range []string{"alice", "bob"} {
		invitedUser(t, s, "acme", sub)
	}
	invitedUser(t, s, "other", "alice")
	inviteTo(t, s, gateInvitation("giv-mine", "acme", "alice", "a@example.com"))
	inviteTo(t, s, gateInvitation("giv-bob", "acme", "bob", "b@example.com"))
	inviteTo(t, s, gateInvitation("giv-namesake", "other", "alice", "n@example.com"))
	elsewhere := gateInvitation("giv-elsewhere", "acme", "alice", "a@example.com")
	elsewhere.Gate = "entra"
	inviteTo(t, s, elsewhere)
	at := pwgT0.Add(time.Hour)
	if _, ok, err := s.UserIdentityUnlink(ctx, "acme", "alice", invGate, true, at); err != nil || ok {
		t.Fatalf("unlink with nothing linked = %v, %v", ok, err)
	}
	if !invitationOf(t, s, "acme", "giv-mine").Open() {
		t.Fatal("an unlink that found no account ended the invitation")
	}
	if err := s.UserIdentityCreate(ctx, googleSignIn("acme", "alice", "g-1", pwgT0)); err != nil {
		t.Fatal(err)
	}
	ended, ok, err := s.UserIdentityUnlink(ctx, "acme", "alice", invGate, true, at)
	if err != nil || !ok || len(ended) != 1 || ended[0].ID != "giv-mine" {
		t.Errorf("unlink = %+v, %v, %v; want giv-mine ended", ended, ok, err)
	}
	if got := invitationOf(t, s, "acme", "giv-mine"); got.Open() || !got.EndedAt.Equal(at) {
		t.Errorf("the invitation after the unlink = %+v", got)
	}
	for _, o := range [][2]string{{"acme", "giv-bob"}, {"acme", "giv-elsewhere"}, {"other", "giv-namesake"}} {
		if !invitationOf(t, s, o[0], o[1]).Open() {
			t.Errorf("%s was ended too", o[1])
		}
	}
}

// The insert itself refuses an account unlinked since the gate looked: a
// sign-in that decided to link before an unlink does not undo it.
func testUserIdentityCreateRefusesAnUnlinkedAccount(t *testing.T, s store.Store) {
	ctx := context.Background()
	id := googleSignIn("acme", "alice", "g-1", pwgT0)
	if err := s.UserIdentityCreate(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.UserIdentityUnlink(ctx, "acme", "alice", invGate, false, pwgT0); err != nil || !ok {
		t.Fatalf("unlink = %v, %v", ok, err)
	}
	if err := s.UserIdentityCreate(ctx, id); !errors.Is(err, store.ErrIdentityUnlinked) {
		t.Fatalf("create after the unlink = %v, want ErrIdentityUnlinked", err)
	}
	if _, err := s.UserIdentityGet(ctx, invGate, id.Issuer, "g-1"); !pwgNotFound(err) {
		t.Fatalf("the refused insert left an identity: %v", err)
	}
	if !unlinkedAccount(t, s, "acme", invGate, id.Issuer, "g-1") {
		t.Error("the refused insert forgot the unlink")
	}
	// Another tenant's unlink says nothing here.
	id.TenantID = "other"
	if err := s.UserIdentityCreate(ctx, id); err != nil {
		t.Errorf("create in another tenant = %v", err)
	}
}

// Removing a gate ends the app sign-ins approved from a pasted token of its
// own too, in every tenant, and the access tokens of all it ended.
func testOAuthFamilyRevokeGateEndsPastedSignInsAndTokens(t *testing.T, s store.Store) {
	ctx := context.Background()
	for id, g := range map[string][2]string{"f-own": {"google", ""}, "f-pasted": {"token", "google"}, "f-entra": {"token", "entra"}, "f-token": {"token", ""}} {
		f := oauthFamily(id, "board")
		f.TenantID, f.Gate, f.IssuingGate = "t-"+id, g[0], g[1]
		if err := s.OAuthFamilyCreate(ctx, f); err != nil {
			t.Fatal(err)
		}
		if _, err := s.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "def-" + id, Name: "n-" + id, TenantID: f.TenantID,
			Subject: f.Subject, TokenHash: "h-" + id, CreatedAt: pwgT0,
			ExpiresAt: pwgT0.Add(time.Hour), IssuedByGate: g[0], OAuthClient: "board", OAuthFamily: id}); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := s.OAuthFamilyRevokeGate(ctx, "google", "gate_removed", pwgT0.Add(time.Minute))
	sort.Strings(ids)
	if err != nil || !reflect.DeepEqual(ids, []string{"f-own", "f-pasted"}) {
		t.Errorf("revoked %v, %v; want [f-own f-pasted]", ids, err)
	}
	for id, want := range map[string]bool{"f-own": false, "f-pasted": false, "f-entra": true, "f-token": true} {
		d, err := s.OperatorTokenDefGet(ctx, "def-"+id)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.RetiredAt.IsZero(); got != want {
			t.Errorf("%s: its access token is live = %v, want %v", id, got, want)
		}
	}
}

// A snapshot's unlinked account is written only where nothing here says
// otherwise: not over a row of this deployment's own, not for an account that
// is linked here, and not for a user erased here.
func testSnapshotRestoreIdentityUnlinkYieldsToWhatIsHere(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := func(external, subject string) store.UserIdentityUnlinkRow {
		return store.UserIdentityUnlinkRow{TenantID: "acme", Gate: pwgGate, ExternalSubject: external, Subject: subject, UnlinkedAt: pwgT0}
	}
	if err := s.UserIdentityCreate(ctx, pwgIdentity("acme", "bob", "bob")); err != nil {
		t.Fatal(err)
	}
	if err := s.UserIdentityCreate(ctx, pwgIdentity("acme", "carol", "carol")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UserIdentityUnlink(ctx, "acme", "carol", pwgGate, false, pwgT0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.UserCreate(ctx, *pwgUser("acme", "dave")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UserErase(ctx, "acme", "dave", pwgT0); err != nil {
		t.Fatal(err)
	}
	for _, r := range []store.UserIdentityUnlinkRow{row("alice", "alice"), row("alice", "alice"), row("bob", "bob"),
		row("carol", "somebody"), row("dave", "dave")} {
		if err := s.SnapshotRestoreIdentityUnlink(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.UserIdentityUnlinkListAll(ctx)
	if err != nil || len(got) != 2 || got[0].ExternalSubject != "alice" || !got[0].UnlinkedAt.Equal(pwgT0) ||
		got[1].Subject != "carol" || !got[1].UnlinkedAt.Equal(pwgT0.Add(time.Hour)) {
		t.Fatalf("after the restore = %+v, %v; want alice's written and carol's own row kept", got, err)
	}
}

// The issuing gate of an app sign-in round-trips through the code and the
// family, and ending one gate's sign-ins finds the family by it.
func testOAuthIssuingGateRoundTripsAndEndsWithTheGate(t *testing.T, s store.Store) {
	ctx := context.Background()
	code := oauthCode("oc-1", pwgT0.Add(time.Minute))
	code.Gate, code.IssuingGate = "token", "google"
	if err := s.OAuthCodeCreate(ctx, code); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := s.OAuthCodeConsume(ctx, "oc-1", "fam-1", pwgT0); err != nil || !ok || got.IssuingGate != "google" || got.Gate != "token" {
		t.Fatalf("code = %+v, %v, %v", got, ok, err)
	}
	mk := func(id, tenant, subject, gate, issuing string) {
		f := oauthFamily(id, "board")
		f.TenantID, f.Subject, f.Gate, f.IssuingGate = tenant, subject, gate, issuing
		if err := s.OAuthFamilyCreate(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	mk("f-pasted", "acme", "alice", "token", "google")
	mk("f-pasted-entra", "acme", "alice", "token", "entra")
	mk("f-pasted-old", "acme", "alice", "token", "")
	mk("f-bob", "acme", "bob", "token", "google")
	mk("f-other", "other", "alice", "token", "google")
	if f, err := s.OAuthFamilyGet(ctx, "f-pasted"); err != nil || f.IssuingGate != "google" {
		t.Fatalf("family = %+v, %v", f, err)
	}
	ids, err := s.OAuthFamilyRevokeSubjectGate(ctx, "acme", "alice", "google", "gate_unlinked", pwgT0.Add(time.Minute))
	if err != nil || !reflect.DeepEqual(ids, []string{"f-pasted"}) {
		t.Fatalf("revoked %v, %v; want [f-pasted]", ids, err)
	}
}

// How an identity was linked is kept by both ways a gate links one, and an
// account's unlinks are found in every tenant.
func testUserIdentityLandedByAndUnlinksOfAnAccount(t *testing.T, s store.Store) {
	ctx := context.Background()
	const iss = "https://idp.example.test"
	row := store.UserIdentityRow{TenantID: "acme", Subject: "alice", Gate: "oidc", Issuer: iss, ExternalSubject: "sub-1",
		CreatedAt: pwgT0, LandedBy: store.IdentityLandedByClaim}
	if err := s.UserIdentityCreate(ctx, row); err != nil {
		t.Fatal(err)
	}
	if got, err := s.UserIdentityGet(ctx, "oidc", iss, "sub-1"); err != nil || got.LandedBy != store.IdentityLandedByClaim {
		t.Fatalf("get = %+v, %v", got, err)
	}
	for _, list := range []func() ([]store.UserIdentityRow, error){
		func() ([]store.UserIdentityRow, error) { return s.UserIdentityListSubject(ctx, "acme", "alice") },
		func() ([]store.UserIdentityRow, error) { return s.UserIdentityListGate(ctx, "oidc") },
	} {
		if got, err := list(); err != nil || len(got) != 1 || got[0].LandedBy != store.IdentityLandedByClaim {
			t.Fatalf("list = %+v, %v", got, err)
		}
	}
	if gone, err := s.UserIdentityUnlinkListAccount(ctx, "oidc", iss, "sub-1"); err != nil || gone == nil || len(gone) != 0 {
		t.Fatalf("before an unlink = %v, %v; want an empty slice", gone, err)
	}
	if _, ok, err := s.UserIdentityUnlink(ctx, "acme", "alice", "oidc", true, pwgT0.Add(time.Hour)); err != nil || !ok {
		t.Fatalf("unlink = %v, %v", ok, err)
	}
	row.TenantID, row.Subject, row.LandedBy = "beta", "bob", store.IdentityLandedByPerson
	if err := s.UserIdentityLink(ctx, row, false); err != nil {
		t.Fatal(err)
	}
	if got, err := s.UserIdentityGet(ctx, "oidc", iss, "sub-1"); err != nil || got.LandedBy != store.IdentityLandedByPerson {
		t.Fatalf("linked = %+v, %v", got, err)
	}
	if _, ok, err := s.UserIdentityUnlink(ctx, "beta", "bob", "oidc", false, pwgT0.Add(2*time.Hour)); err != nil || !ok {
		t.Fatalf("unlink = %v, %v", ok, err)
	}
	gone, err := s.UserIdentityUnlinkListAccount(ctx, "oidc", iss, "sub-1")
	if err != nil || len(gone) != 2 || gone[0].TenantID != "beta" || gone[1].TenantID != "acme" {
		t.Fatalf("unlinks = %+v, %v; want beta's, then acme's", gone, err)
	}
	for name, k := range map[string][3]string{"gate": {"okta", iss, "sub-1"}, "issuer": {"oidc", "", "sub-1"}, "account": {"oidc", iss, "sub-2"}} {
		if gone, err := s.UserIdentityUnlinkListAccount(ctx, k[0], k[1], k[2]); err != nil || len(gone) != 0 {
			t.Errorf("another %s = %v, %v", name, gone, err)
		}
	}
}

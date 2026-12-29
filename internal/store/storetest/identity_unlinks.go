package storetest

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

func unlinkedAccount(t *testing.T, s store.Store, tenant, gate, issuer, external string) bool {
	t.Helper()
	out, err := s.UserIdentityUnlinked(context.Background(), tenant, gate, issuer, external)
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
		if ok, err := s.UserIdentityUnlink(ctx, miss[0], miss[1], miss[2], at); err != nil || ok {
			t.Fatalf("unlink %v = %v, %v; want nothing to unlink", miss, ok, err)
		}
	}
	if ok, err := s.UserIdentityUnlink(ctx, "acme", "alice", "oidc", at); err != nil || !ok {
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
	if err := s.UserIdentityLink(ctx, other); pwgConflictKind(err) != "user_identity" {
		t.Fatalf("linking a second account of the gate = %v, want a conflict", err)
	}
	if !unlinkedAccount(t, s, "acme", "oidc", iss, "sub-1") {
		t.Fatal("a refused link forgot the unlink")
	}
	if err := s.UserIdentityLink(ctx, idp); err != nil {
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
	if _, err := s.UserIdentityUnlink(ctx, "acme", "alice", "oidc", at); err != nil {
		t.Fatal(err)
	}
	idp.Subject = "carol"
	if err := s.UserIdentityCreate(ctx, idp); err != nil { // past the memory, as a raced sign-in would
		t.Fatal(err)
	}
	if ok, err := s.UserIdentityUnlink(ctx, "acme", "carol", "oidc", at.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("unlink of a remembered account = %v, %v", ok, err)
	}
	if gone, err := s.UserIdentityUnlinkListSubject(ctx, "acme", "alice"); err != nil || len(gone) != 0 {
		t.Errorf("alice's = %+v, %v; want none", gone, err)
	}
	if gone, err := s.UserIdentityUnlinkListSubject(ctx, "acme", "carol"); err != nil || len(gone) != 1 || !gone[0].UnlinkedAt.Equal(at.Add(time.Minute)) {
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

// An invitation an operator made lets an unlinked account back in.
func testGateInvitationRedeemForgetsTheUnlink(t *testing.T, s store.Store) {
	ctx := context.Background()
	invitedUser(t, s, "acme", "alice")
	id := googleSignIn("acme", "alice", "g-1", pwgT0)
	if err := s.UserIdentityCreate(ctx, id); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UserIdentityUnlink(ctx, "acme", "alice", invGate, pwgT0); err != nil || !ok {
		t.Fatalf("unlink = %v, %v", ok, err)
	}
	inviteTo(t, s, gateInvitation("giv-1", "acme", "alice", "a@example.com"))
	if _, ok, err := s.GateInvitationRedeem(ctx, "giv-1", id); err != nil || !ok {
		t.Fatalf("redeem = %v, %v", ok, err)
	}
	if unlinkedAccount(t, s, "acme", invGate, id.Issuer, "g-1") {
		t.Error("still remembered as unlinked after the invitation linked it")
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
	if _, err := s.UserIdentityUnlink(ctx, "acme", "carol", pwgGate, pwgT0.Add(time.Hour)); err != nil {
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

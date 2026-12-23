package storetest

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IV contract: gate invitations.

const invGate = "google"

func gateInvitation(id, tenant, subject, email string) store.GateInvitationRow {
	return store.GateInvitationRow{ID: id, TenantID: tenant, Gate: invGate, Issuer: "https://idp", EmailNorm: email, Subject: subject,
		CreatedBy: "op", CreatedAt: pwgT0, ExpiresAt: pwgT0.Add(24 * time.Hour)}
}

// inviteTo makes the invitation, failing the test when it cannot.
func inviteTo(t *testing.T, s store.Store, r store.GateInvitationRow) store.GateInvitationRow {
	t.Helper()
	if err := s.GateInvitationCreate(context.Background(), store.GateInvitationNew{Invitation: r}); err != nil {
		t.Fatalf("invite %s: %v", r.ID, err)
	}
	return r
}

func invitedUser(t *testing.T, s store.Store, tenant, subject string) {
	t.Helper()
	if err := s.UserCreate(context.Background(), *pwgUser(tenant, subject)); err != nil {
		t.Fatal(err)
	}
}

// googleSignIn is the identity a first sign-in at `at` would write.
func googleSignIn(tenant, subject, sub string, at time.Time) store.UserIdentityRow {
	return store.UserIdentityRow{TenantID: tenant, Subject: subject, Gate: invGate, Issuer: "https://idp", ExternalSubject: sub,
		Email: subject + "@example.com", EmailVerified: true, CreatedAt: at}
}

func invitationOf(t *testing.T, s store.Store, tenant, id string) store.GateInvitationRow {
	t.Helper()
	r, err := s.GateInvitationGet(context.Background(), tenant, id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return r
}

func testGateInvitationCreateReadsBackAndHoldsItsAddress(t *testing.T, s store.Store) {
	ctx := context.Background()
	invitedUser(t, s, "acme", "alice")
	invitedUser(t, s, "other", "eve")
	want := gateInvitation("giv-1", "acme", "alice", "a@example.com")
	want.Note, want.IssuedByManager = "order 7", true
	inviteTo(t, s, want)

	got, err := s.GateInvitationOpen(ctx, invGate, "a@example.com")
	got.CreatedAt, got.ExpiresAt = got.CreatedAt.UTC(), got.ExpiresAt.UTC()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("open = %+v, %v; want %+v", got, err, want)
	}
	if !got.Live(pwgT0) || got.Live(got.ExpiresAt) {
		t.Fatal("an invitation is live until its expiry and not at it")
	}
	// The address is taken in every tenant, expired or not, on this gate only.
	err = s.GateInvitationCreate(ctx, store.GateInvitationNew{Invitation: gateInvitation("giv-2", "other", "eve", "a@example.com")})
	if pwgConflictKind(err) != "gate_invitation" {
		t.Fatalf("second invitation for the address = %v, want a gate_invitation conflict", err)
	}
	elsewhere := gateInvitation("giv-3", "other", "eve", "a@example.com")
	elsewhere.Gate = "okta"
	inviteTo(t, s, elsewhere)

	if _, err := s.GateInvitationGet(ctx, "other", "giv-1"); !missing(err) {
		t.Fatalf("another tenant's get = %v, want not found", err)
	}
	if ok, err := s.GateInvitationEnd(ctx, "other", "giv-1", pwgT0); err != nil || ok {
		t.Fatalf("another tenant's end = %v, %v", ok, err)
	}
	if ok, err := s.GateInvitationEnd(ctx, "acme", "giv-1", pwgT0.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("end = %v, %v", ok, err)
	}
	if ok, err := s.GateInvitationEnd(ctx, "acme", "giv-1", pwgT0.Add(time.Hour)); err != nil || ok {
		t.Fatalf("second end = %v, %v; want nothing left to end", ok, err)
	}
	if r := invitationOf(t, s, "acme", "giv-1"); !r.EndedAt.Equal(pwgT0.Add(time.Minute)) || r.Open() {
		t.Fatalf("ended = %+v", r)
	}
	// An ended one frees the address.
	inviteTo(t, s, gateInvitation("giv-4", "acme", "alice", "a@example.com"))

	open, err := s.GateInvitationList(ctx, "acme", false)
	if err != nil || len(open) != 1 || open[0].ID != "giv-4" {
		t.Fatalf("list = %+v, %v", open, err)
	}
	if all, err := s.GateInvitationList(ctx, "acme", true); err != nil || len(all) != 2 {
		t.Fatalf("list all = %+v, %v", all, err)
	}
	if n, err := s.GateInvitationCountLive(ctx, "acme", "alice", pwgT0); err != nil || n != 1 {
		t.Fatalf("live = %d, %v", n, err)
	}
	if n, err := s.GateInvitationCountLive(ctx, "acme", "alice", pwgT0.Add(48*time.Hour)); err != nil || n != 0 {
		t.Fatalf("live after the expiry = %d, %v", n, err)
	}
}

func testGateInvitationNeedsAUserItCanBind(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, sub := range []string{"linked", "off", "erased"} {
		invitedUser(t, s, "acme", sub)
	}
	if err := s.UserIdentityCreate(ctx, googleSignIn("acme", "linked", "g-0", pwgT0)); err != nil {
		t.Fatal(err)
	}
	setUserStatus(t, s, "acme", "off", "disabled")
	if _, err := s.UserErase(ctx, "acme", "erased", pwgT0); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"nobody", "linked", "off", "erased"} {
		err := s.GateInvitationCreate(ctx, store.GateInvitationNew{Invitation: gateInvitation("giv-"+sub, "acme", sub, sub+"@example.com")})
		if !missing(err) {
			t.Errorf("invite %s = %v, want user not found", sub, err)
		}
		if _, err := s.GateInvitationGet(ctx, "acme", "giv-"+sub); !missing(err) {
			t.Errorf("a refused invitation for %s left a row: %v", sub, err)
		}
	}
}

func testGateInvitationMakesItsUserOrNothing(t *testing.T, s store.Store) {
	ctx := context.Background()
	guestGroup(t, s, "acme", "devs")
	hard := int64(500)
	n := store.GateInvitationNew{Invitation: gateInvitation("giv-1", "acme", "inv-1", "a@example.com"),
		User:   &store.UserRow{TenantID: "acme", Subject: "inv-1", AccessMode: "isolated", Status: "active", CreatedAt: pwgT0, CreatedBy: "op"},
		Groups: []string{"devs"}, Budget: &store.TokenLimitRow{HardLimit: &hard, UpdatedBy: "op"}}
	if err := s.GateInvitationCreate(ctx, n); err != nil {
		t.Fatal(err)
	}
	if u, err := s.UserGet(ctx, "acme", "inv-1"); err != nil || u.AccessMode != "isolated" || u.Status != "active" || u.CreatedBy != "op" {
		t.Fatalf("user = %+v, %v", u, err)
	}
	if g, err := s.GroupsOfSubject(ctx, "acme", "inv-1"); err != nil || !reflect.DeepEqual(g, []string{"devs"}) {
		t.Fatalf("groups = %v, %v", g, err)
	}
	limits, err := s.TokenLimitsAll(ctx)
	if err != nil || len(limits) != 1 || limits[0].ScopeID != "inv-1" || limits[0].HardLimit == nil || *limits[0].HardLimit != hard {
		t.Fatalf("limits = %+v, %v", limits, err)
	}

	// Refused as a whole: a taken address makes no user, a taken subject or
	// an unknown group no invitation.
	for name, c := range map[string]struct {
		email, subject, group string
		ok                    func(error) bool
	}{
		"address": {"a@example.com", "inv-2", "devs", func(err error) bool { return pwgConflictKind(err) == "gate_invitation" }},
		"subject": {"b@example.com", "inv-1", "devs", func(err error) bool { return pwgConflictKind(err) == "user" }},
		"group":   {"c@example.com", "inv-3", "nope", missing},
	} {
		inv, u := gateInvitation("giv-"+name, "acme", c.subject, c.email), *n.User
		u.Subject = c.subject
		if err := s.GateInvitationCreate(ctx, store.GateInvitationNew{Invitation: inv, User: &u, Groups: []string{c.group}}); !c.ok(err) {
			t.Errorf("taken %s = %v", name, err)
		}
		if _, err := s.GateInvitationGet(ctx, "acme", inv.ID); !missing(err) {
			t.Errorf("taken %s left an invitation", name)
		}
		if _, err := s.UserGet(ctx, "acme", c.subject); c.subject != "inv-1" && !missing(err) {
			t.Errorf("taken %s left a user", name)
		}
	}
}

func testGateInvitationRedeemBindsOnceAndEndsTheRest(t *testing.T, s store.Store) {
	ctx := context.Background()
	invitedUser(t, s, "acme", "alice")
	invitedUser(t, s, "acme", "bob")
	inviteTo(t, s, gateInvitation("giv-1", "acme", "alice", "a@example.com"))
	inviteTo(t, s, gateInvitation("giv-2", "acme", "alice", "a2@example.com"))
	inviteTo(t, s, gateInvitation("giv-bob", "acme", "bob", "b@example.com"))
	okta := gateInvitation("giv-okta", "acme", "alice", "a@example.com")
	okta.Gate = "okta"
	inviteTo(t, s, okta)
	// Another tenant's user of the same name is another person.
	invitedUser(t, s, "other", "alice")
	inviteTo(t, s, gateInvitation("giv-namesake", "other", "alice", "n@example.com"))

	at := pwgT0.Add(time.Hour)
	id := googleSignIn("acme", "alice", "g-1", at)
	ended, ok, err := s.GateInvitationRedeem(ctx, "giv-1", id)
	if err != nil || !ok || len(ended) != 1 || ended[0].ID != "giv-2" {
		t.Fatalf("redeem = %+v, %v, %v", ended, ok, err)
	}
	got, err := s.UserIdentityGet(ctx, invGate, "https://idp", "g-1")
	if err != nil || got.TenantID != "acme" || got.Subject != "alice" || got.Email != id.Email || !got.EmailVerified ||
		!got.CreatedAt.Equal(at) || !got.LastLoginAt.IsZero() {
		t.Fatalf("identity = %+v, %v", got, err)
	}
	if r := invitationOf(t, s, "acme", "giv-1"); !r.UsedAt.Equal(at) || r.UsedSubject != "g-1" || !r.EndedAt.IsZero() {
		t.Fatalf("used = %+v", r)
	}
	if r := invitationOf(t, s, "acme", "giv-2"); !r.EndedAt.Equal(at) || !r.UsedAt.IsZero() {
		t.Fatalf("the user's other invitation = %+v, want ended", r)
	}
	for _, other := range []string{"giv-bob", "giv-okta"} {
		if !invitationOf(t, s, "acme", other).Open() {
			t.Errorf("%s was ended by alice's sign-in at %s", other, invGate)
		}
	}
	if !invitationOf(t, s, "other", "giv-namesake").Open() {
		t.Error("another tenant's alice lost her invitation")
	}
	if _, ok, err := s.GateInvitationRedeem(ctx, "giv-1", googleSignIn("acme", "alice", "g-2", at)); err != nil || ok {
		t.Fatalf("second redemption = %v, %v", ok, err)
	}
	if _, err := s.UserIdentityGet(ctx, invGate, "https://idp", "g-2"); !missing(err) {
		t.Fatalf("a refused redemption linked an identity: %v", err)
	}
	if ok, err := s.GateInvitationEnd(ctx, "acme", "giv-1", at); err != nil || ok {
		t.Fatalf("ending a used invitation = %v, %v", ok, err)
	}
}

func testGateInvitationRedeemRefusesWhatDoesNotMatch(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, sub := range []string{"alice", "bob", "carol", "off"} {
		invitedUser(t, s, "acme", sub)
	}
	invitedUser(t, s, "other", "alice")
	inviteTo(t, s, gateInvitation("giv-1", "acme", "alice", "a@example.com"))
	inviteTo(t, s, gateInvitation("giv-bob", "acme", "bob", "b@example.com"))
	inviteTo(t, s, gateInvitation("giv-off", "acme", "off", "o@example.com"))
	inviteTo(t, s, gateInvitation("giv-old", "acme", "bob", "old@example.com"))
	setUserStatus(t, s, "acme", "off", "disabled")
	if _, err := s.GateInvitationEnd(ctx, "acme", "giv-old", pwgT0); err != nil {
		t.Fatal(err)
	}
	if err := s.UserIdentityCreate(ctx, googleSignIn("acme", "bob", "g-bob", pwgT0)); err != nil {
		t.Fatal(err)
	}
	okta := googleSignIn("acme", "alice", "g-1", pwgT0)
	okta.Gate = "okta"
	for name, c := range map[string]struct {
		id    string
		ident store.UserIdentityRow
	}{
		"expired":            {"giv-1", googleSignIn("acme", "alice", "g-1", pwgT0.Add(24*time.Hour))},
		"ended":              {"giv-old", googleSignIn("acme", "bob", "g-1", pwgT0)},
		// Both users exist and are active: the invitation is what refuses.
		"another tenant":     {"giv-1", googleSignIn("other", "alice", "g-1", pwgT0)},
		"another subject":    {"giv-1", googleSignIn("acme", "carol", "g-1", pwgT0)},
		"another gate":       {"giv-1", okta},
		"disabled user":      {"giv-off", googleSignIn("acme", "off", "g-1", pwgT0)},
		"identity linked":    {"giv-1", googleSignIn("acme", "alice", "g-bob", pwgT0)},
		"user linked":        {"giv-bob", googleSignIn("acme", "bob", "g-1", pwgT0)},
		"no such invitation": {"giv-none", googleSignIn("acme", "alice", "g-1", pwgT0)},
	} {
		if _, ok, err := s.GateInvitationRedeem(ctx, c.id, c.ident); err != nil || ok {
			t.Errorf("%s: redeem = %v, %v; want refused", name, ok, err)
		}
	}
	if _, err := s.UserIdentityGet(ctx, invGate, "https://idp", "g-1"); !missing(err) {
		t.Fatalf("a refused redemption linked an identity: %v", err)
	}
	for _, id := range []string{"giv-1", "giv-bob", "giv-off"} {
		if !invitationOf(t, s, "acme", id).Open() {
			t.Errorf("%s was used up by a refused redemption", id)
		}
	}
}

func testGateInvitationConcurrentRedemptionsHaveOneWinner(t *testing.T, s store.Store) {
	ctx := context.Background()
	invitedUser(t, s, "acme", "alice")
	inviteTo(t, s, gateInvitation("giv-1", "acme", "alice", "a@example.com"))
	const n = 8
	won := make([]bool, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, won[i], errs[i] = s.GateInvitationRedeem(ctx, "giv-1", googleSignIn("acme", "alice", "g-"+string(rune('a'+i)), pwgT0))
		}()
	}
	close(start)
	wg.Wait()
	winner := -1
	for i := range n {
		if errs[i] != nil {
			t.Errorf("redemption %d: %v", i, errs[i])
		}
		if won[i] {
			if winner >= 0 {
				t.Fatalf("redemptions %d and %d both won", winner, i)
			}
			winner = i
		}
	}
	if winner < 0 {
		t.Fatal("nobody won")
	}
	ids, err := s.UserIdentityListSubject(ctx, "acme", "alice")
	if err != nil || len(ids) != 1 || ids[0].ExternalSubject != invitationOf(t, s, "acme", "giv-1").UsedSubject {
		t.Fatalf("identities = %+v, %v", ids, err)
	}
}

func testGateInvitationExpiredListAndUserDelete(t *testing.T, s store.Store) {
	ctx := context.Background()
	invitedUser(t, s, "acme", "alice")
	invitedUser(t, s, "other", "bob")
	early := gateInvitation("giv-early", "other", "bob", "b@example.com")
	early.ExpiresAt = pwgT0.Add(time.Hour)
	inviteTo(t, s, early)
	inviteTo(t, s, gateInvitation("giv-1", "acme", "alice", "a@example.com"))
	inviteTo(t, s, gateInvitation("giv-2", "acme", "alice", "a2@example.com"))
	due := func(at time.Time, limit int) []string {
		t.Helper()
		rows, err := s.GateInvitationListExpired(ctx, at, limit)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	if got := due(pwgT0, 10); len(got) != 0 {
		t.Fatalf("due at the start = %v", got)
	}
	if got := due(pwgT0.Add(24*time.Hour), 10); !reflect.DeepEqual(got, []string{"giv-early", "giv-1", "giv-2"}) {
		t.Fatalf("due = %v", got)
	}
	if got := due(pwgT0.Add(24*time.Hour), 1); !reflect.DeepEqual(got, []string{"giv-early"}) {
		t.Fatalf("due, one = %v", got)
	}
	// A user made later under the same subject is not the person invited.
	if ok, err := s.UserDelete(ctx, "acme", "alice"); err != nil || !ok {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	if rows, err := s.GateInvitationList(ctx, "acme", true); err != nil || len(rows) != 0 {
		t.Fatalf("a deleted user's invitations = %+v, %v", rows, err)
	}
}

func testGateInvitationDeleteSpentKeepsTheOpenOnes(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, who := range [][2]string{{"acme", "alice"}, {"acme", "bob"}, {"other", "eve"}} {
		invitedUser(t, s, who[0], who[1])
	}
	cut := pwgT0.Add(2 * time.Hour)
	// Open and long expired: only the sweep's audited end closes it.
	stale := gateInvitation("giv-open", "acme", "alice", "open@example.com")
	stale.ExpiresAt = pwgT0.Add(time.Minute)
	inviteTo(t, s, stale)
	for id, at := range map[string]time.Time{"giv-ended": cut.Add(-time.Second), "giv-ended-at": cut} {
		inviteTo(t, s, gateInvitation(id, "acme", "alice", id+"@example.com"))
		if ok, err := s.GateInvitationEnd(ctx, "acme", id, at); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	for _, u := range []struct {
		id, tenant, subject string
		at                  time.Time
	}{{"giv-used", "other", "eve", cut.Add(-time.Second)}, {"giv-used-late", "acme", "bob", cut.Add(time.Second)}} {
		inviteTo(t, s, gateInvitation(u.id, u.tenant, u.subject, u.id+"@example.com"))
		if _, ok, err := s.GateInvitationRedeem(ctx, u.id, googleSignIn(u.tenant, u.subject, u.id, u.at)); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	if n, err := s.GateInvitationDeleteSpent(ctx, cut); err != nil || n != 2 {
		t.Fatalf("deleted %d, %v; want 2", n, err)
	}
	for id, want := range map[string]bool{"giv-open": true, "giv-ended": false, "giv-ended-at": true, "giv-used-late": true} {
		if _, err := s.GateInvitationGet(ctx, "acme", id); missing(err) == want {
			t.Errorf("%s after the delete: %v; want kept %v", id, err, want)
		}
	}
	if _, err := s.GateInvitationGet(ctx, "other", "giv-used"); !missing(err) {
		t.Errorf("another tenant's used one = %v, want gone", err)
	}
	// The person it let in stays linked.
	if _, err := s.UserIdentityGet(ctx, invGate, "https://idp", "giv-used"); err != nil {
		t.Errorf("identity after the delete: %v", err)
	}
}

// A website's invitation ends when its user's authority rises; an operator's
// stays.
func testGateInvitationManagersEndsWhenTheUserIsRaised(t *testing.T, s store.Store) {
	ctx := context.Background()
	u := pwgUser("acme", "alice")
	u.AccessMode = "isolated"
	if err := s.UserCreate(ctx, *u); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	mgr, op := gateInvitation("giv-mgr", "acme", "alice", "m@example.com"), gateInvitation("giv-op", "acme", "alice", "o@example.com")
	// Another tenant's user of the same name, who is not raised.
	namesake := gateInvitation("giv-namesake", "other", "alice", "n@example.com")
	u.TenantID = "other"
	if err := s.UserCreate(ctx, *u); err != nil {
		t.Fatal(err)
	}
	mgr.IssuedByManager, namesake.IssuedByManager = true, true
	for _, r := range []store.GateInvitationRow{mgr, op, namesake} {
		r.CreatedAt, r.ExpiresAt = now, now.Add(time.Hour)
		inviteTo(t, s, r)
	}
	mode := "tenant"
	if err := s.UserUpdate(ctx, "acme", "alice", store.UserPatch{AccessMode: &mode}); err != nil {
		t.Fatal(err)
	}
	if invitationOf(t, s, "acme", "giv-mgr").Open() {
		t.Error("the website's invitation outlived the user's promotion")
	}
	if !invitationOf(t, s, "acme", "giv-op").Open() {
		t.Error("the operator's invitation was ended")
	}
	if !invitationOf(t, s, "other", "giv-namesake").Open() {
		t.Error("a promotion in one tenant ended an invitation in another")
	}
}

func missing(err error) bool {
	var nf *store.ErrNotFound
	return errors.As(err, &nf)
}

func gateInvitationTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"GateInvitationCreateReadsBackAndHoldsItsAddress", testGateInvitationCreateReadsBackAndHoldsItsAddress},
		{"GateInvitationNeedsAUserItCanBind", testGateInvitationNeedsAUserItCanBind},
		{"GateInvitationMakesItsUserOrNothing", testGateInvitationMakesItsUserOrNothing},
		{"GateInvitationRedeemBindsOnceAndEndsTheRest", testGateInvitationRedeemBindsOnceAndEndsTheRest},
		{"GateInvitationRedeemRefusesWhatDoesNotMatch", testGateInvitationRedeemRefusesWhatDoesNotMatch},
		{"GateInvitationConcurrentRedemptionsHaveOneWinner", testGateInvitationConcurrentRedemptionsHaveOneWinner},
		{"GateInvitationExpiredListAndUserDelete", testGateInvitationExpiredListAndUserDelete},
		{"GateInvitationDeleteSpentKeepsTheOpenOnes", testGateInvitationDeleteSpentKeepsTheOpenOnes},
		{"GateInvitationManagersEndsWhenTheUserIsRaised", testGateInvitationManagersEndsWhenTheUserIsRaised},
	}
}

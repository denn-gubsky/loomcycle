package storetest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IP contract: guest memberships.

const guestAlice = "guest:pool:alice"

func guestUser(t *testing.T, s store.Store, tenant, subject, name string) {
	t.Helper()
	if err := s.UserCreate(context.Background(), store.UserRow{TenantID: tenant, Subject: subject, DisplayName: name,
		AccessMode: "isolated", Status: "active", CreatedAt: pwgT0.Add(123456789 * time.Nanosecond)}); err != nil {
		t.Fatal(err)
	}
}

func guestGroup(t *testing.T, s store.Store, tenant string, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := s.GroupPut(context.Background(), store.GroupRow{TenantID: tenant, Name: n}); err != nil {
			t.Fatal(err)
		}
	}
}

func admission(tenant string) store.GuestAdmission {
	return store.GuestAdmission{TenantID: tenant, HomeTenant: "pool", HomeSubject: "alice", AccessMode: "tenant", At: pwgT0, By: "op"}
}

func setUserStatus(t *testing.T, s store.Store, tenant, subject, status string) {
	t.Helper()
	if err := s.UserUpdate(context.Background(), tenant, subject, store.UserPatch{Status: &status}); err != nil {
		t.Fatal(err)
	}
}

func testGuestAdmitMakesTheUserTheGroupsAndTheBudget(t *testing.T, s store.Store) {
	ctx := context.Background()
	guestUser(t, s, "pool", "alice", "Alice")
	guestGroup(t, s, "acme", "devs", "docs")
	before, err := s.AclVersion(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	hard := int64(500)
	a := admission("acme")
	a.ExpiresAt, a.Note, a.AddGroups = pwgT0.Add(time.Hour), "order 7", []string{"devs", "docs"}
	a.Budget = &store.TokenLimitRow{HardLimit: &hard, UpdatedBy: "floor"}
	got, err := s.GuestAdmit(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if got.TenantID != "acme" || got.Subject != guestAlice || got.HomeTenant != "pool" || got.HomeSubject != "alice" ||
		!got.ExpiresAt.Equal(a.ExpiresAt) || got.Note != "order 7" || !got.CreatedAt.Equal(pwgT0) || got.CreatedBy != "op" ||
		!got.EndedAt.IsZero() || got.DisplayName != "Alice" || got.AccessMode != "tenant" || got.Status != "active" || !got.HomeActive {
		t.Fatalf("admitted = %+v", got)
	}
	if !got.Live(pwgT0) || got.Live(a.ExpiresAt) {
		t.Fatal("the membership must stand until its expiry and not at it")
	}
	u, err := s.UserGet(ctx, "acme", guestAlice)
	if err != nil || u.Status != "active" || u.AccessMode != "tenant" || u.CreatedBy != "op" {
		t.Fatalf("guest user = %+v, %v", u, err)
	}
	if g, err := s.GroupsOfSubject(ctx, "acme", guestAlice); err != nil || !reflect.DeepEqual(g, []string{"devs", "docs"}) {
		t.Fatalf("groups = %v, %v", g, err)
	}
	if after, err := s.AclVersion(ctx, "acme"); err != nil || after <= before {
		t.Fatalf("acl version %d -> %d, %v; a membership change must move it", before, after, err)
	}
	if l, err := s.TokenLimitGet(ctx, "acme", "user", guestAlice); err != nil || l.HardLimit == nil || *l.HardLimit != 500 {
		t.Fatalf("budget = %+v, %v", l, err)
	}
	// The home user is untouched, and a second admission is a conflict.
	if h, err := s.UserGet(ctx, "pool", "alice"); err != nil || h.AccessMode != "isolated" || h.Status != "active" {
		t.Fatalf("home = %+v, %v", h, err)
	}
	var conflict *store.ErrConflict
	if _, err := s.GuestAdmit(ctx, a); !errors.As(err, &conflict) || conflict.Kind != "guest" {
		t.Fatalf("second admission: %v", err)
	}
}

func testGuestAdmitRefusesAHomeThatCannotBeOne(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.GuestAdmit(ctx, admission("acme")); !errors.Is(err, store.ErrGuestHome) {
		t.Fatalf("no home user: %v", err)
	}
	guestUser(t, s, "pool", "alice", "")
	setUserStatus(t, s, "pool", "alice", "disabled")
	if _, err := s.GuestAdmit(ctx, admission("acme")); !errors.Is(err, store.ErrGuestHome) {
		t.Fatalf("disabled home user: %v", err)
	}
	setUserStatus(t, s, "pool", "alice", "active")
	if _, err := s.GuestAdmit(ctx, admission("acme")); err != nil {
		t.Fatal(err)
	}
	chain := admission("globex")
	chain.HomeTenant, chain.HomeSubject = "acme", guestAlice
	if _, err := s.GuestAdmit(ctx, chain); !errors.Is(err, store.ErrGuestHome) {
		t.Fatalf("a guest as a home: %v", err)
	}
	same := admission("pool")
	if _, err := s.GuestAdmit(ctx, same); err == nil {
		t.Fatal("a tenant admitted its own user")
	}
}

// A refused admission leaves nothing behind: no membership, user or group edge.
func testGuestAdmitNeverTakesOverALocalUser(t *testing.T, s store.Store) {
	ctx := context.Background()
	guestUser(t, s, "pool", "alice", "")
	guestUser(t, s, "acme", guestAlice, "local")
	setUserStatus(t, s, "acme", guestAlice, "disabled")
	var conflict *store.ErrConflict
	if _, err := s.GuestAdmit(ctx, admission("acme")); !errors.As(err, &conflict) || conflict.Kind != "user" {
		t.Fatalf("local user: %v", err)
	}
	var nf *store.ErrNotFound
	if _, err := s.GuestGet(ctx, "acme", guestAlice); !errors.As(err, &nf) {
		t.Fatalf("a refused admission left a membership: %v", err)
	}
	// Ending a subject that is no guest must not disable a local user.
	setUserStatus(t, s, "acme", guestAlice, "active")
	if ended, err := s.GuestEnd(ctx, "acme", guestAlice, "removed", pwgT0); err != nil || ended {
		t.Fatalf("end: %v %v", ended, err)
	}
	if u, err := s.UserGet(ctx, "acme", guestAlice); err != nil || u.Status != "active" || u.DisplayName != "local" {
		t.Fatalf("local user = %+v, %v", u, err)
	}
	a := admission("globex")
	a.AddGroups = []string{"nope"}
	if _, err := s.GuestAdmit(ctx, a); !errors.As(err, &nf) || nf.Kind != "group" {
		t.Fatalf("unknown group: %v", err)
	}
	if _, err := s.UserGet(ctx, "globex", guestAlice); !errors.As(err, &nf) {
		t.Fatalf("a refused admission left a user: %v", err)
	}
}

func testGuestEndDisablesAndAdmittingAgainRevivesTheRow(t *testing.T, s store.Store) {
	ctx := context.Background()
	guestUser(t, s, "pool", "alice", "Alice")
	guestGroup(t, s, "acme", "devs", "docs")
	a := admission("acme")
	a.AddGroups, a.Note = []string{"devs"}, "first"
	if _, err := s.GuestAdmit(ctx, a); err != nil {
		t.Fatal(err)
	}
	born, err := s.UserGet(ctx, "acme", guestAlice)
	if err != nil {
		t.Fatal(err)
	}
	end := pwgT0.Add(time.Hour)
	if ended, err := s.GuestEnd(ctx, "acme", guestAlice, "removed", end); err != nil || !ended {
		t.Fatalf("end: %v %v", ended, err)
	}
	if ended, err := s.GuestEnd(ctx, "acme", guestAlice, "expired", end.Add(time.Hour)); err != nil || ended {
		t.Fatalf("second end: %v %v; only one call ends a membership", ended, err)
	}
	g, err := s.GuestGet(ctx, "acme", guestAlice)
	if err != nil || !g.EndedAt.Equal(end) || g.EndReason != "removed" || g.Status != "disabled" || g.Live(pwgT0) {
		t.Fatalf("ended = %+v, %v", g, err)
	}
	if l, err := s.GuestList(ctx, "acme"); err != nil || len(l) != 0 {
		t.Fatalf("list after the end = %+v, %v", l, err)
	}
	note := "x"
	var nf *store.ErrNotFound
	if _, err := s.GuestUpdate(ctx, "acme", guestAlice, store.GuestPatch{Note: &note}); !errors.As(err, &nf) {
		t.Fatalf("an ended membership was changed: %v", err)
	}
	again := admission("acme")
	again.At, again.By, again.AccessMode, again.Note = end.Add(time.Hour), "op2", "isolated", "second"
	again.AddGroups, again.RemoveGroups = []string{"docs"}, []string{"devs"}
	// A removal running a stage holds the admission; one only pending goes,
	// so it never unbinds or erases the user this makes active.
	if ok, err := s.AuthRemovalStart(ctx, store.AuthRemovalRow{TenantID: "acme", Subject: guestAlice, Reason: store.RemovalReasonOperator,
		DisabledAt: end, UnbindDueAt: end.Add(time.Hour), CreatedBy: "op"}); err != nil || !ok {
		t.Fatalf("removal: %v %v", ok, err)
	}
	if ok, err := s.AuthRemovalClaimStage(ctx, "acme", guestAlice, store.RemovalStageUnbinding); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	var held *store.ErrConflict
	if _, err := s.GuestAdmit(ctx, again); !errors.As(err, &held) || held.Kind != "removal" {
		t.Fatalf("admitting while the removal runs a stage: %v", err)
	}
	if g, err := s.GuestGet(ctx, "acme", guestAlice); err != nil || g.EndedAt.IsZero() {
		t.Fatalf("the refused admission revived the membership: %+v, %v", g, err)
	}
	if ok, err := s.AuthRemovalMarkUnbound(ctx, "acme", guestAlice, end.Add(time.Hour)); err != nil || !ok {
		t.Fatalf("unbound: %v %v", ok, err)
	}
	g, err = s.GuestAdmit(ctx, again)
	if err != nil || !g.Live(again.At) || g.Note != "second" || g.CreatedBy != "op2" || g.AccessMode != "isolated" || g.EndReason != "" {
		t.Fatalf("admitted again = %+v, %v", g, err)
	}
	if _, err := s.AuthRemovalGet(ctx, "acme", guestAlice); !errors.As(err, &nf) {
		t.Fatalf("the pending removal outlived the admission: %v", err)
	}
	u, err := s.UserGet(ctx, "acme", guestAlice)
	if err != nil || u.Status != "active" || !u.CreatedAt.Equal(born.CreatedAt) {
		t.Fatalf("revived user = %+v, %v; want the row of %v", u, err, born.CreatedAt)
	}
	if got, err := s.GroupsOfSubject(ctx, "acme", guestAlice); err != nil || !reflect.DeepEqual(got, []string{"docs"}) {
		t.Fatalf("groups = %v, %v", got, err)
	}
	// An erased guest is never revived.
	if gone, err := s.UserErase(ctx, "acme", guestAlice, again.At); err != nil || gone[store.AuthFamilyGuestMembership] != 1 {
		t.Fatalf("erase = %v, %v; want the membership removed", gone, err)
	}
	var conflict *store.ErrConflict
	if _, err := s.GuestAdmit(ctx, again); !errors.As(err, &conflict) || conflict.Kind != "user" {
		t.Fatalf("admitting an erased guest: %v", err)
	}
}

func testGuestUpdateChangesOnlyWhatThePatchNames(t *testing.T, s store.Store) {
	ctx := context.Background()
	guestUser(t, s, "pool", "alice", "")
	guestGroup(t, s, "acme", "devs", "docs")
	a := admission("acme")
	a.ExpiresAt, a.Note, a.AddGroups = pwgT0.Add(time.Hour), "n", []string{"devs"}
	if _, err := s.GuestAdmit(ctx, a); err != nil {
		t.Fatal(err)
	}
	g, err := s.GuestUpdate(ctx, "acme", guestAlice, store.GuestPatch{AddGroups: []string{"docs"}, RemoveGroups: []string{"devs"}, By: "op"})
	if err != nil || g.Note != "n" || !g.ExpiresAt.Equal(a.ExpiresAt) {
		t.Fatalf("groups only = %+v, %v", g, err)
	}
	if got, _ := s.GroupsOfSubject(ctx, "acme", guestAlice); !reflect.DeepEqual(got, []string{"docs"}) {
		t.Fatalf("groups = %v", got)
	}
	never, note := time.Time{}, "m"
	if g, err = s.GuestUpdate(ctx, "acme", guestAlice, store.GuestPatch{ExpiresAt: &never, Note: &note}); err != nil || !g.ExpiresAt.IsZero() || g.Note != "m" {
		t.Fatalf("expiry removed = %+v, %v", g, err)
	}
}

// The home user decides every membership it has, in every tenant, and a home
// account made again under the same subject revives none.
func testGuestDueListsExpiredAndHomeless(t *testing.T, s store.Store) {
	ctx := context.Background()
	guestUser(t, s, "pool", "alice", "")
	a := admission("acme")
	a.ExpiresAt = pwgT0.Add(time.Hour)
	if _, err := s.GuestAdmit(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GuestAdmit(ctx, admission("globex")); err != nil {
		t.Fatal(err)
	}
	due := func(now time.Time) []string {
		t.Helper()
		rows, err := s.GuestListDue(ctx, now, 10)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, r := range rows {
			out = append(out, r.TenantID)
		}
		return out
	}
	if got := due(pwgT0); len(got) != 0 {
		t.Fatalf("due = %v", got)
	}
	if got := due(a.ExpiresAt); !reflect.DeepEqual(got, []string{"acme"}) {
		t.Fatalf("due at the expiry = %v", got)
	}
	if l, err := s.GuestListByHome(ctx, "pool", "alice"); err != nil || len(l) != 2 {
		t.Fatalf("by home = %+v, %v", l, err)
	}
	if l, err := s.GuestList(ctx, "globex"); err != nil || len(l) != 1 || l[0].TenantID != "globex" {
		t.Fatalf("list = %+v, %v; want globex's own", l, err)
	}
	setUserStatus(t, s, "pool", "alice", "disabled")
	if g, err := s.GuestGet(ctx, "globex", guestAlice); err != nil || g.Live(pwgT0) {
		t.Fatalf("a disabled home user's guest stands: %+v, %v", g, err)
	}
	if got := due(pwgT0); !reflect.DeepEqual(got, []string{"acme", "globex"}) {
		t.Fatalf("due with the home disabled = %v", got)
	}
	if _, err := s.UserDelete(ctx, "pool", "alice"); err != nil {
		t.Fatal(err)
	}
	if got := due(pwgT0); len(got) != 2 {
		t.Fatalf("due with the home deleted = %v", got)
	}
	if err := s.UserCreate(ctx, store.UserRow{TenantID: "pool", Subject: "alice", AccessMode: "tenant", Status: "active", CreatedAt: pwgT0.Add(48 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if g, err := s.GuestGet(ctx, "globex", guestAlice); err != nil || g.Live(pwgT0) {
		t.Fatalf("a new home account took over the membership: %+v, %v", g, err)
	}
	// Deleting the guest's user removes its membership with it.
	if _, err := s.UserDelete(ctx, "acme", guestAlice); err != nil {
		t.Fatal(err)
	}
	var nf *store.ErrNotFound
	if _, err := s.GuestGet(ctx, "acme", guestAlice); !errors.As(err, &nf) {
		t.Fatalf("a deleted guest's membership stayed: %v", err)
	}
}

// guestTests are the guest memberships' part of the contract (RFC IP).
func guestTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"GuestAdmitMakesTheUserTheGroupsAndTheBudget", testGuestAdmitMakesTheUserTheGroupsAndTheBudget},
		{"GuestAdmitRefusesAHomeThatCannotBeOne", testGuestAdmitRefusesAHomeThatCannotBeOne},
		{"GuestAdmitNeverTakesOverALocalUser", testGuestAdmitNeverTakesOverALocalUser},
		{"GuestEndDisablesAndAdmittingAgainRevivesTheRow", testGuestEndDisablesAndAdmittingAgainRevivesTheRow},
		{"GuestUpdateChangesOnlyWhatThePatchNames", testGuestUpdateChangesOnlyWhatThePatchNames},
		{"GuestDueListsExpiredAndHomeless", testGuestDueListsExpiredAndHomeless},
	}
}

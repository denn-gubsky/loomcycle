package storetest

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A credential placed for a user (RFC ID part B) records who placed it, and
// every read path returns that: the user's own list shows it, and the
// engine's no-silent-overwrite rule reads it. A write without it (the user's
// own create) clears it, and a conditional write (a crypto rotation) keeps it.
func testCredentialDefPlacedByRoundTripsAndAPlainWriteClearsIt(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkCredentialDef("t", "user", "ana", "forge", "sealed-1")
	row.PlacedBy = "provisioner"
	if _, err := s.CredentialDefPut(ctx, row); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, err := s.CredentialDefGet(ctx, "t", "user", "ana", "forge")
	if err != nil || got.PlacedBy != "provisioner" {
		t.Fatalf("get after a placed put: placed_by=%q err=%v, want provisioner", got.PlacedBy, err)
	}
	list, err := s.CredentialDefList(ctx, "t", "user", "ana")
	if err != nil || len(list) != 1 || list[0].PlacedBy != "provisioner" {
		t.Fatalf("list after a placed put = %+v err=%v, want one row placed by provisioner", list, err)
	}
	all, err := s.CredentialDefListAll(ctx)
	if err != nil || len(all) != 1 || all[0].PlacedBy != "provisioner" {
		t.Fatalf("list all after a placed put = %+v err=%v, want one row placed by provisioner", all, err)
	}

	// A conditional write carries the row as read, placed_by included.
	next := got
	next.Definition = mkCredentialDef("", "", "", "", "sealed-2").Definition
	if _, ok, err := s.CredentialDefPutIf(ctx, next, got.Definition); err != nil || !ok {
		t.Fatalf("PutIf: ok=%v err=%v", ok, err)
	}
	if got, _ = s.CredentialDefGet(ctx, "t", "user", "ana", "forge"); got.PlacedBy != "provisioner" {
		t.Errorf("placed_by after a PutIf = %q, want it kept", got.PlacedBy)
	}

	// The user's own write replaces the row and clears the mark.
	if _, err := s.CredentialDefPut(ctx, mkCredentialDef("t", "user", "ana", "forge", "sealed-own")); err != nil {
		t.Fatalf("put own: %v", err)
	}
	if got, _ = s.CredentialDefGet(ctx, "t", "user", "ana", "forge"); got.PlacedBy != "" {
		t.Errorf("placed_by after the user's own put = %q, want cleared", got.PlacedBy)
	}
}

// credentialPlacedTests are the RFC ID part B cases, appended to Run's table
// (kept out of it so Run stays within its length allowance).
func credentialPlacedTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"CredentialDefPlacedByRoundTripsAndAPlainWriteClearsIt", testCredentialDefPlacedByRoundTripsAndAPlainWriteClearsIt},
	}
}

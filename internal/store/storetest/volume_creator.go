package storetest

import (
	"context"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RunVolumeCreator runs the contract of a volume's recorded creator against a
// store. Its own runner, not a row of Run, as RunDefPromoter is.
func RunVolumeCreator(t *testing.T, factory Factory) {
	t.Helper()
	t.Run("VolumeDefCreatorIsKept", func(t *testing.T) {
		s, cleanup := factory(t)
		defer cleanup()
		testVolumeDefCreatorIsKept(t, s)
	})
}

// testVolumeDefCreatorIsKept: a volume keeps the creator its first create
// recorded, whoever re-creates it, on every read and through a snapshot
// restore; one never recorded reads back unrecorded, not as nobody's.
func testVolumeDefCreatorIsKept(t *testing.T, s store.Store) {
	ctx := context.Background()
	dev := store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "acme", Subject: "dev", Class: "member"}, Class: store.DefPromoterMember}
	other := store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "acme", Subject: "carol", Class: "member"}, Class: store.DefPromoterMember}
	made := mkVolumeDef("acme", "a", "/pool/acme/a", "rw")
	made.Creator = dev
	unknown := mkVolumeDef("acme", "b", "/pool/acme/b", "rw")
	restored := mkVolumeDef("acme", "c", "/pool/acme/c", "rw")
	restored.Creator = store.DefPromoter{Class: store.DefPromoterRun}
	for _, r := range []store.VolumeDefRow{made, unknown} {
		if _, err := s.VolumeDefCreate(ctx, r); err != nil {
			t.Fatal(err)
		}
		r.Creator = other
		if _, err := s.VolumeDefCreate(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.SnapshotRestoreVolumeDef(ctx, restored); err != nil || !ok {
		t.Fatalf("restore: %v %v", ok, err)
	}
	want := []store.DefPromoter{dev, {}, restored.Creator}
	check := func(what string, rows []store.VolumeDefRow, err error) {
		t.Helper()
		if err != nil || len(rows) != len(want) {
			t.Fatalf("%s: %d rows, %v", what, len(rows), err)
		}
		for i, r := range rows {
			if !reflect.DeepEqual(r.Creator, want[i]) {
				t.Errorf("%s: %s creator %+v, want %+v", what, r.Name, r.Creator, want[i])
			}
		}
	}
	rows, err := s.VolumeDefList(ctx, "acme")
	check("list", rows, err)
	rows, err = s.SnapshotReadVolumeDefs(ctx)
	check("snapshot read", rows, err)

	// A delete keeps the creator as the name's leftover until it is forgotten,
	// and each delete records its own.
	leftover := func(what, name string, want store.DefPromoter) {
		t.Helper()
		if got, err := s.VolumeDefLeftoverCreator(ctx, "acme", name); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: leftover of %s = %+v (%v), want %+v", what, name, got, err, want)
		}
	}
	leftover("live", "a", store.DefPromoter{})
	for _, name := range []string{"a", "b"} {
		if found, err := s.VolumeDefDelete(ctx, "acme", name); err != nil || !found {
			t.Fatalf("delete %s: %v %v", name, found, err)
		}
	}
	leftover("deleted", "a", dev)
	leftover("deleted", "b", store.DefPromoter{})
	made.Creator = other
	if _, err := s.VolumeDefCreate(ctx, made); err != nil {
		t.Fatal(err)
	}
	if _, err := s.VolumeDefDelete(ctx, "acme", "a"); err != nil {
		t.Fatal(err)
	}
	leftover("deleted again", "a", other)
	if found, err := s.VolumeDefDelete(ctx, "acme", "a"); err != nil || found {
		t.Fatalf("a second delete: %v %v", found, err)
	}
	leftover("a delete of nothing", "a", other)
	if err := s.VolumeDefForgetLeftover(ctx, "acme", "a"); err != nil {
		t.Fatal(err)
	}
	leftover("forgotten", "a", store.DefPromoter{})
}

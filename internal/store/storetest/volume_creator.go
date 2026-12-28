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
	for name, test := range map[string]func(*testing.T, store.Store){
		"VolumeDefCreatorIsKept":         testVolumeDefCreatorIsKept,
		"VolumeDefLeftover":              testVolumeDefLeftover,
		"VolumeDefDeleteNamesTheRowRead": testVolumeDefDeleteNamesTheRowRead,
	} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			test(t, s)
		})
	}
}

// testVolumeDefCreatorIsKept: a volume keeps the creator its first create
// recorded, whoever re-creates it, on every read and through a snapshot
// restore; one never recorded reads back unrecorded, not as nobody's.
func testVolumeDefCreatorIsKept(t *testing.T, s store.Store) {
	ctx := context.Background()
	dev, other := volumeMember("dev"), volumeMember("carol")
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
}

// testVolumeDefLeftover: a delete that leaves files keeps the creator as the
// name's leftover, each delete its own; a live volume, restored or created, has
// none, and neither has a name deleted with nothing on disk.
func testVolumeDefLeftover(t *testing.T, s store.Store) {
	ctx := context.Background()
	dev, carol := volumeMember("dev"), volumeMember("carol")
	leftover := func(what string, want store.DefPromoter) {
		t.Helper()
		if got, err := s.VolumeDefLeftoverCreator(ctx, "acme", "a"); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: leftover = %+v (%v), want %+v", what, got, err, want)
		}
	}
	create := func(by store.DefPromoter) store.VolumeDefRow {
		t.Helper()
		r := mkVolumeDef("acme", "a", "/pool/acme/a", "rw")
		r.Creator = by
		r, err := s.VolumeDefCreate(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	del := func(r store.VolumeDefRow, filesLeft bool) {
		t.Helper()
		if found, err := s.VolumeDefDelete(ctx, r, filesLeft); err != nil || !found {
			t.Fatalf("delete: %v %v", found, err)
		}
	}
	r := create(dev)
	leftover("live", store.DefPromoter{})
	del(r, true)
	leftover("deleted", dev)
	if found, err := s.VolumeDefDelete(ctx, r, true); err != nil || found {
		t.Fatalf("a second delete: %v %v", found, err)
	}
	leftover("a delete of nothing", dev)
	r = create(carol)
	leftover("created again", store.DefPromoter{})
	del(r, true)
	leftover("deleted again", carol)
	r.Creator = dev
	if ok, err := s.SnapshotRestoreVolumeDef(ctx, r); err != nil || !ok {
		t.Fatalf("restore: %v %v", ok, err)
	}
	leftover("restored", store.DefPromoter{})
	del(r, false)
	leftover("deleted with no files", store.DefPromoter{})
	del(create(store.DefPromoter{}), true)
	leftover("deleted, creator not recorded", store.DefPromoter{})
}

// testVolumeDefDeleteNamesTheRowRead: a delete removes the volume the caller
// read and no other. One that took the name since, or was restored under the
// same creation time by somebody else, stays, and no leftover is recorded.
func testVolumeDefDeleteNamesTheRowRead(t *testing.T, s store.Store) {
	ctx := context.Background()
	read := mkVolumeDef("acme", "a", "/pool/acme/a", "rw")
	read.Creator = volumeMember("dev")
	read, err := s.VolumeDefCreate(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	bobs := read
	bobs.Creator = volumeMember("bob")
	for what, put := range map[string]func() error{
		"created":                               func() error { _, err := s.VolumeDefCreate(ctx, bobs); return err },
		"restored under the same creation time": func() error { _, err := s.SnapshotRestoreVolumeDef(ctx, bobs); return err },
	} {
		live, err := s.VolumeDefGetByName(ctx, "acme", "a")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.VolumeDefDelete(ctx, live, false); err != nil {
			t.Fatal(err)
		}
		if err := put(); err != nil {
			t.Fatal(err)
		}
		for _, filesLeft := range []bool{true, false} {
			if found, err := s.VolumeDefDelete(ctx, read, filesLeft); err != nil || found {
				t.Errorf("%s: the stale delete: %v %v", what, found, err)
			}
		}
		if got, err := s.VolumeDefGetByName(ctx, "acme", "a"); err != nil || !reflect.DeepEqual(got.Creator, bobs.Creator) {
			t.Errorf("%s: the new volume after a stale delete: %+v %v", what, got.Creator, err)
		}
		if got, err := s.VolumeDefLeftoverCreator(ctx, "acme", "a"); err != nil || got.Recorded() {
			t.Errorf("%s: a stale delete recorded a leftover: %+v %v", what, got, err)
		}
	}
}

func volumeMember(subject string) store.DefPromoter {
	return store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "acme", Subject: subject, Class: "member"}, Class: store.DefPromoterMember}
}

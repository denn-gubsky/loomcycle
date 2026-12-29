package storetest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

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
		"VolumeDefStaleCreateRefused":    testVolumeDefStaleCreateRefused,
		"VolumeDefOneCreateWins":         testVolumeDefOneCreateWins,
	} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			test(t, s)
		})
	}
}

// testVolumeDefCreatorIsKept: a volume keeps the creator its create recorded,
// through an update, on every read and through a snapshot
// restore; one never recorded reads back unrecorded, not as nobody's.
func testVolumeDefCreatorIsKept(t *testing.T, s store.Store) {
	ctx := context.Background()
	dev := volumeMember("dev")
	made := mkVolumeDef("acme", "a", "/pool/acme/a", "rw")
	made.Creator = dev
	unknown := mkVolumeDef("acme", "b", "/pool/acme/b", "rw")
	restored := mkVolumeDef("acme", "c", "/pool/acme/c", "rw")
	restored.Creator = store.DefPromoter{Class: store.DefPromoterRun}
	for _, r := range []store.VolumeDefRow{made, unknown} {
		live, err := s.VolumeDefCreate(ctx, r, store.DefPromoter{})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.VolumeDefUpdate(ctx, live, r.Definition); err != nil || !reflect.DeepEqual(got.Creator, r.Creator) {
			t.Fatalf("update: creator %+v (%v), want %+v", got.Creator, err, r.Creator)
		}
	}
	if ok, err := s.SnapshotRestoreVolumeDef(ctx, restored, store.DefPromoter{}); err != nil || !ok {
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
	create := func(by, left store.DefPromoter) store.VolumeDefRow {
		t.Helper()
		r := mkVolumeDef("acme", "a", "/pool/acme/a", "rw")
		r.Creator = by
		r, err := s.VolumeDefCreate(ctx, r, left)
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
	none := store.DefPromoter{}
	r := create(dev, none)
	leftover("live", store.DefPromoter{})
	del(r, true)
	leftover("deleted", dev)
	if found, err := s.VolumeDefDelete(ctx, r, true); err != nil || found {
		t.Fatalf("a second delete: %v %v", found, err)
	}
	leftover("a delete of nothing", dev)
	r = create(carol, dev)
	leftover("created again", store.DefPromoter{})
	del(r, true)
	leftover("deleted again", carol)
	r.Creator = dev
	if ok, err := s.SnapshotRestoreVolumeDef(ctx, r, carol); err != nil || !ok {
		t.Fatalf("restore: %v %v", ok, err)
	}
	leftover("restored", store.DefPromoter{})
	del(r, false)
	leftover("deleted with no files", store.DefPromoter{})
	del(create(none, none), true)
	leftover("deleted, creator not recorded", store.DefPromoter{})
}

// testVolumeDefDeleteNamesTheRowRead: a delete removes the volume the caller
// read and no other. One that took the name since, or was restored under the
// same creation time by somebody else, stays, and no leftover is recorded.
func testVolumeDefDeleteNamesTheRowRead(t *testing.T, s store.Store) {
	ctx := context.Background()
	read := mkVolumeDef("acme", "a", "/pool/acme/a", "rw")
	read.Creator = volumeMember("dev")
	read, err := s.VolumeDefCreate(ctx, read, store.DefPromoter{})
	if err != nil {
		t.Fatal(err)
	}
	bobs := read
	bobs.Creator = volumeMember("bob")
	for what, put := range map[string]func() error{
		"created":                               func() error { _, err := s.VolumeDefCreate(ctx, bobs, store.DefPromoter{}); return err },
		"restored under the same creation time": func() error { _, err := s.SnapshotRestoreVolumeDef(ctx, bobs, store.DefPromoter{}); return err },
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

// testVolumeDefStaleCreateRefused: a create, a restore and an update write
// nothing when the name, the leftover record or the volume is no longer what the
// caller judged.
func testVolumeDefStaleCreateRefused(t *testing.T, s store.Store) {
	ctx := context.Background()
	dev, bob, none := volumeMember("dev"), volumeMember("bob"), store.DefPromoter{}
	row := func(by store.DefPromoter, mode string) store.VolumeDefRow {
		r := mkVolumeDef("acme", "a", "/pool/acme/a", mode)
		r.Creator = by
		return r
	}
	changed := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, store.ErrVolumeDefChanged) {
			t.Errorf("%s: %v, want ErrVolumeDefChanged", what, err)
		}
	}
	// bobs checks that bob's volume stands as bob made it.
	bobs := func(what string) store.VolumeDefRow {
		t.Helper()
		got, err := s.VolumeDefGetByName(ctx, "acme", "a")
		if err != nil || !reflect.DeepEqual(got.Creator, bob) || !jsonEqual(got.Definition, `{"path":"/pool/acme/a","mode":"ro"}`) {
			t.Fatalf("%s: bob's volume is now %+v (%v)", what, got, err)
		}
		return got
	}

	live, err := s.VolumeDefCreate(ctx, row(bob, "ro"), none)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.VolumeDefCreate(ctx, row(dev, "rw"), none)
	changed("a create of a name taken since", err)
	bobs("after the create")

	// The files are bob's now, whoever's they were when they were judged.
	if found, err := s.VolumeDefDelete(ctx, live, true); err != nil || !found {
		t.Fatalf("delete: %v %v", found, err)
	}
	for _, judged := range []store.DefPromoter{none, dev} {
		_, err = s.VolumeDefCreate(ctx, row(dev, "rw"), judged)
		changed("a create over another leftover", err)
		_, err = s.SnapshotRestoreVolumeDef(ctx, row(dev, "rw"), judged)
		changed("a restore over another leftover", err)
	}
	var nf *store.ErrNotFound
	if _, err := s.VolumeDefGetByName(ctx, "acme", "a"); !errors.As(err, &nf) {
		t.Errorf("a refused create left a volume: %v", err)
	}
	if got, err := s.VolumeDefLeftoverCreator(ctx, "acme", "a"); err != nil || !reflect.DeepEqual(got, bob) {
		t.Errorf("a refused create changed the leftover: %+v %v", got, err)
	}

	// An update of a volume that is gone, then of one bob took the name of.
	stale := live
	stale.Creator = dev
	_, err = s.VolumeDefUpdate(ctx, live, row(bob, "rw").Definition)
	changed("an update of a deleted volume", err)
	if ok, err := s.SnapshotRestoreVolumeDef(ctx, live, bob); err != nil || !ok {
		t.Fatalf("restore: %v %v", ok, err)
	}
	_, err = s.VolumeDefUpdate(ctx, stale, row(dev, "rw").Definition)
	changed("an update of a volume with the same creation time and another creator", err)
	stale.CreatedAt = stale.CreatedAt.Add(-time.Second)
	stale.Creator = bob
	_, err = s.VolumeDefUpdate(ctx, stale, row(dev, "rw").Definition)
	changed("an update of an earlier volume", err)
	bobs("after the updates")
}

// testVolumeDefOneCreateWins: of several creates of one free name at the same
// moment exactly one writes, and the volume is wholly that one's; of several
// deletes of it exactly one finds it.
func testVolumeDefOneCreateWins(t *testing.T, s store.Store) {
	ctx := context.Background()
	const callers = 8
	modes := [2]string{"rw", "ro"}
	errs, found := make([]error, callers), make([]bool, callers)
	together := func(f func(i int)) {
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				f(i)
			}()
		}
		close(start)
		wg.Wait()
	}
	together(func(i int) {
		r := mkVolumeDef("acme", "a", fmt.Sprintf("/pool/%d", i), modes[i%2])
		r.Creator = volumeMember(fmt.Sprintf("m%d", i))
		_, errs[i] = s.VolumeDefCreate(ctx, r, store.DefPromoter{})
	})
	winner := -1
	for i, err := range errs {
		switch {
		case err == nil && winner < 0:
			winner = i
		case !errors.Is(err, store.ErrVolumeDefChanged):
			t.Errorf("caller %d: %v (winner %d)", i, err, winner)
		}
	}
	if winner < 0 {
		t.Fatal("no create won")
	}
	live, err := s.VolumeDefGetByName(ctx, "acme", "a")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(live.Creator, volumeMember(fmt.Sprintf("m%d", winner))) ||
		!jsonEqual(live.Definition, fmt.Sprintf(`{"path":"/pool/%d","mode":%q}`, winner, modes[winner%2])) {
		t.Errorf("caller %d won, the volume is %+v %s", winner, live.Creator, live.Definition)
	}
	together(func(i int) { found[i], errs[i] = s.VolumeDefDelete(ctx, live, true) })
	n := 0
	for i := range callers {
		if errs[i] != nil {
			t.Errorf("delete %d: %v", i, errs[i])
		}
		if found[i] {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d deletes found the volume, want 1", n)
	}
}

func volumeMember(subject string) store.DefPromoter {
	return store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "acme", Subject: subject, Class: "member"}, Class: store.DefPromoterMember}
}

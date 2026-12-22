package storetest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IR P1 — the surface media store (store.SurfaceMediaStore).

// RunSurfaceMedia asserts the surface media contract against a backend, each
// case on a fresh store from factory.
func RunSurfaceMedia(t *testing.T, factory Factory) {
	t.Helper()
	cases := map[string]func(*testing.T, store.Store){
		"PutIsIdempotentAndCountedOnce":   testSurfaceMediaPutIdempotent,
		"PutRefusesAWrongHash":            testSurfaceMediaPutRefusesWrongHash,
		"QuotaRefusalWritesNothing":       testSurfaceMediaQuotaRefusal,
		"ConcurrentPutsHoldTheQuota":      testSurfaceMediaConcurrentPuts,
		"TenantsDoNotSeeEachOther":        testSurfaceMediaTenants,
		"SetRefsReplacesAndRefusesUnheld": testSurfaceMediaSetRefs,
		"MissingNamesWhatTheTenantLacks":  testSurfaceMediaMissing,
		"CloseDropsTheExposuresRefs":      testSurfaceMediaCloseDropsRefs,
		"TreeAndRefsAreOneWrite":          testSurfaceMediaTreeAndRefsAreOneWrite,
		"WorkspaceDeleteDropsItsRefs":     testSurfaceMediaWorkspaceDeleteDropsRefs,
		"OfSubjectSplitsSharedMedia":      testSurfaceMediaOfSubject,
		"CollectKeepsReferencedAndYoung":  testSurfaceMediaCollect,
		"ReleaseKeepsReferenced":          testSurfaceMediaRelease,
	}
	maps.Copy(cases, surfaceMediaPartsCases())
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			fn(t, s)
		})
	}
}

// mkSurfaceMedia is size bytes of fill for tenant, named by their real hash.
func mkSurfaceMedia(tenant string, fill byte, size int) store.SurfaceMedia {
	data := bytes.Repeat([]byte{fill}, size)
	sum := sha256.Sum256(data)
	return store.SurfaceMedia{TenantID: tenant, SHA256: hex.EncodeToString(sum[:]), MediaType: "image/png",
		Size: int64(size), Width: 2, Height: 3, Frames: 1, Data: data}
}

func testSurfaceMediaPutIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	m := mkSurfaceMedia("t1", 'a', 100)
	got, err := s.SurfaceMediaPut(ctx, m, 1000)
	if err != nil || got.SHA256 != m.SHA256 || got.Size != 100 || got.Width != 2 || got.Height != 3 || got.Frames != 1 ||
		got.MediaType != "image/png" || got.CreatedAt.IsZero() || got.Data != nil {
		t.Fatalf("put: %+v %v", got, err)
	}
	if _, err := s.SurfaceMediaPut(ctx, m, 1000); err != nil {
		t.Fatalf("re-put: %v", err)
	}
	if n, err := s.SurfaceMediaUsage(ctx, "t1"); err != nil || n != 100 {
		t.Errorf("usage %d %v, want 100 (stored once)", n, err)
	}
	back, err := s.SurfaceMediaGet(ctx, "t1", m.SHA256)
	if err != nil || !bytes.Equal(back.Data, m.Data) || back.Size != 100 || back.MediaType != "image/png" {
		t.Errorf("read back: %d bytes, %v", len(back.Data), err)
	}
	// A re-put of a held hash adds nothing, so a lowered bound does not
	// refuse it.
	if _, err := s.SurfaceMediaPut(ctx, m, 10); err != nil {
		t.Errorf("re-put under a lower bound: %v", err)
	}
	if n, _ := s.SurfaceMediaUsage(ctx, "t9"); n != 0 {
		t.Errorf("usage of a tenant with nothing: %d", n)
	}
}

func testSurfaceMediaPutRefusesWrongHash(t *testing.T, s store.Store) {
	ctx := context.Background()
	m := mkSurfaceMedia("t1", 'a', 10)
	m.SHA256 = mkSurfaceMedia("t1", 'b', 10).SHA256
	if _, err := s.SurfaceMediaPut(ctx, m, 1000); err == nil {
		t.Fatal("bytes stored under another hash")
	}
	if n, _ := s.SurfaceMediaUsage(ctx, "t1"); n != 0 {
		t.Errorf("a refused put counted %d bytes", n)
	}
}

func testSurfaceMediaQuotaRefusal(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.SurfaceMediaPut(ctx, mkSurfaceMedia("t1", 'a', 600), 1000); err != nil {
		t.Fatal(err)
	}
	over := mkSurfaceMedia("t1", 'b', 401)
	var q *store.ErrSurfaceMediaQuota
	if _, err := s.SurfaceMediaPut(ctx, over, 1000); !errors.As(err, &q) || q.Used != 600 || q.Adding != 401 || q.Limit != 1000 {
		t.Fatalf("over the bound: %v", err)
	}
	var nf *store.ErrNotFound
	if _, err := s.SurfaceMediaGet(ctx, "t1", over.SHA256); !errors.As(err, &nf) {
		t.Errorf("a refused put left its media: %v", err)
	}
	if n, _ := s.SurfaceMediaUsage(ctx, "t1"); n != 600 {
		t.Errorf("usage after a refusal %d, want 600", n)
	}
	// Exactly at the bound is taken; another tenant has its own bound.
	if _, err := s.SurfaceMediaPut(ctx, mkSurfaceMedia("t1", 'c', 400), 1000); err != nil {
		t.Errorf("at the bound: %v", err)
	}
	if _, err := s.SurfaceMediaPut(ctx, mkSurfaceMedia("t2", 'd', 900), 1000); err != nil {
		t.Errorf("t2's own bound: %v", err)
	}
}

// Puts racing on one tenant, each alone within the bound and together over
// it: exactly one is stored.
func testSurfaceMediaConcurrentPuts(t *testing.T, s store.Store) {
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.SurfaceMediaPut(ctx, mkSurfaceMedia("t1", byte('a'+i), 600), 1000)
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		}
	}
	if n, _ := s.SurfaceMediaUsage(ctx, "t1"); ok != 1 || n != 600 {
		t.Errorf("%d puts stored, usage %d; want 1 and 600 (errors %v)", ok, n, errs)
	}
}

func testSurfaceMediaTenants(t *testing.T, s store.Store) {
	ctx := context.Background()
	m := mkSurfaceMedia("t1", 'a', 10)
	if _, err := s.SurfaceMediaPut(ctx, m, 1000); err != nil {
		t.Fatal(err)
	}
	var nf *store.ErrNotFound
	if _, err := s.SurfaceMediaGet(ctx, "t2", m.SHA256); !errors.As(err, &nf) {
		t.Errorf("t2 read t1's media by hash: %v", err)
	}
	// Naming t1's hash does not let t2 refer to it.
	if err := s.SurfaceMediaSetRefs(ctx, "t2", "exp_1", []string{m.SHA256}); !errors.As(err, &nf) {
		t.Errorf("t2 referred to t1's media: %v", err)
	}
	if n, _ := s.SurfaceMediaUsage(ctx, "t2"); n != 0 {
		t.Errorf("t2's usage %d, want 0", n)
	}
	// The same bytes put by t2 are t2's own row, counted for t2.
	if _, err := s.SurfaceMediaPut(ctx, store.SurfaceMedia{TenantID: "t2", SHA256: m.SHA256, MediaType: m.MediaType,
		Size: m.Size, Data: m.Data}, 1000); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.SurfaceMediaUsage(ctx, "t2"); n != 10 {
		t.Errorf("t2's usage %d, want 10", n)
	}
}

func testSurfaceMediaSetRefs(t *testing.T, s store.Store) {
	ctx := context.Background()
	a, b := mkSurfaceMedia("t1", 'a', 10), mkSurfaceMedia("t1", 'b', 20)
	for _, m := range []store.SurfaceMedia{a, b} {
		if _, err := s.SurfaceMediaPut(ctx, m, 1000); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SurfaceMediaSetRefs(ctx, "t1", "exp_1", []string{a.SHA256, a.SHA256}); err != nil {
		t.Fatalf("set refs (a duplicate hash): %v", err)
	}
	// Replacing the set with b alone leaves a unreferenced: collected.
	if err := s.SurfaceMediaSetRefs(ctx, "t1", "exp_1", []string{b.SHA256}); err != nil {
		t.Fatal(err)
	}
	// An unheld hash refuses the whole replacement: b stays referenced.
	var nf *store.ErrNotFound
	if err := s.SurfaceMediaSetRefs(ctx, "t1", "exp_1", []string{mkSurfaceMedia("t1", 'z', 5).SHA256}); !errors.As(err, &nf) {
		t.Errorf("unheld hash: %v, want not found", err)
	}
	removed, freed, err := s.SurfaceMediaCollect(ctx, time.Now().Add(time.Hour), 100)
	if err != nil || removed != 1 || freed != 10 {
		t.Fatalf("collect: %d rows %d bytes %v, want a alone", removed, freed, err)
	}
	if _, err := s.SurfaceMediaGet(ctx, "t1", b.SHA256); err != nil {
		t.Errorf("referenced media collected: %v", err)
	}
	if err := s.SurfaceMediaDropRefs(ctx, "t1", "exp_1"); err != nil {
		t.Fatal(err)
	}
	if removed, _, _ := s.SurfaceMediaCollect(ctx, time.Now().Add(time.Hour), 100); removed != 1 {
		t.Errorf("after dropping the refs collected %d, want 1", removed)
	}
	if n, _ := s.SurfaceMediaUsage(ctx, "t1"); n != 0 {
		t.Errorf("usage after collecting all %d, want 0", n)
	}
	if err := s.SurfaceMediaSetRefs(ctx, "t1", "", nil); err == nil {
		t.Error("refs set for an empty exposure id")
	}
}

func testSurfaceMediaCollect(t *testing.T, s store.Store) {
	ctx := context.Background()
	ref, old1, old2 := mkSurfaceMedia("t1", 'a', 10), mkSurfaceMedia("t1", 'b', 20), mkSurfaceMedia("t2", 'c', 40)
	for _, m := range []store.SurfaceMedia{ref, old1, old2} {
		if _, err := s.SurfaceMediaPut(ctx, m, 1000); err != nil {
			t.Fatal(err)
		}
	}
	// One exposure of another tenant naming the same hash does not keep
	// t1's row: refs match the tenant.
	if err := s.SurfaceMediaSetRefs(ctx, "t1", "exp_1", []string{ref.SHA256}); err != nil {
		t.Fatal(err)
	}
	// Everything was stored just now: inside the grace, nothing goes.
	if removed, _, err := s.SurfaceMediaCollect(ctx, time.Now().Add(-time.Hour), 100); err != nil || removed != 0 {
		t.Fatalf("collect inside the grace: %d %v, want 0", removed, err)
	}
	// The limit bounds one pass.
	removed, _, err := s.SurfaceMediaCollect(ctx, time.Now().Add(time.Hour), 1)
	if err != nil || removed != 1 {
		t.Fatalf("collect with limit 1: %d %v", removed, err)
	}
	removed, _, err = s.SurfaceMediaCollect(ctx, time.Now().Add(time.Hour), 100)
	if err != nil || removed != 1 {
		t.Fatalf("second pass: %d %v, want the other old row", removed, err)
	}
	if _, err := s.SurfaceMediaGet(ctx, "t1", ref.SHA256); err != nil {
		t.Errorf("referenced media collected: %v", err)
	}
	if n, _ := s.SurfaceMediaUsage(ctx, "t1"); n != 10 {
		t.Errorf("t1 usage %d, want 10", n)
	}
	if n, _ := s.SurfaceMediaUsage(ctx, "t2"); n != 0 {
		t.Errorf("t2 usage %d, want 0", n)
	}
	if removed, _, _ := s.SurfaceMediaCollect(ctx, time.Now().Add(time.Hour), 0); removed != 0 {
		t.Errorf("limit 0 removed %d", removed)
	}
}

func testSurfaceMediaRelease(t *testing.T, s store.Store) {
	ctx := context.Background()
	ref, loose, untouched, other := mkSurfaceMedia("t1", 'a', 10), mkSurfaceMedia("t1", 'b', 20), mkSurfaceMedia("t1", 'e', 30), mkSurfaceMedia("t2", 'b', 40)
	for _, m := range []store.SurfaceMedia{ref, loose, untouched, other} {
		if _, err := s.SurfaceMediaPut(ctx, m, 1000); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SurfaceMediaSetRefs(ctx, "t1", "exp_1", []string{ref.SHA256}); err != nil {
		t.Fatal(err)
	}
	// Named: the referenced one stays, the young unreferenced one goes (no
	// grace); one not named stays whatever it is; another tenant's of the
	// same hash is untouched.
	removed, freed, err := s.SurfaceMediaRelease(ctx, "t1", []string{ref.SHA256, loose.SHA256, strings.Repeat("f", 64)})
	if err != nil || removed != 1 || freed != 20 {
		t.Fatalf("release: %d %d %v, want the young unreferenced named row", removed, freed, err)
	}
	if _, err := s.SurfaceMediaGet(ctx, "t1", untouched.SHA256); err != nil {
		t.Errorf("a hash not named was released: %v", err)
	}
	if _, err := s.SurfaceMediaGet(ctx, "t2", other.SHA256); err != nil {
		t.Errorf("another tenant's media released: %v", err)
	}
	if n, _ := s.SurfaceMediaUsage(ctx, "t1"); n != 40 {
		t.Errorf("t1 usage %d, want 40", n)
	}
	if removed, _, err := s.SurfaceMediaRelease(ctx, "t1", nil); err != nil || removed != 0 {
		t.Errorf("release of nothing: %d %v", removed, err)
	}
}

func testSurfaceMediaMissing(t *testing.T, s store.Store) {
	ctx := context.Background()
	held := mkSurfaceMedia("t1", 'h', 10)
	other := mkSurfaceMedia("t2", 'o', 10)
	for _, m := range []store.SurfaceMedia{held, other} {
		if _, err := s.SurfaceMediaPut(ctx, m, 1000); err != nil {
			t.Fatal(err)
		}
	}
	unknown := mkSurfaceMedia("t1", 'u', 10).SHA256
	got, err := s.SurfaceMediaMissing(ctx, "t1", []string{held.SHA256, other.SHA256, unknown, other.SHA256})
	if err != nil {
		t.Fatal(err)
	}
	// Another tenant's media is as missing as an unknown hash.
	if want := []string{other.SHA256, unknown}; !slices.Equal(got, want) {
		t.Errorf("missing = %v, want %v", got, want)
	}
	if got, err := s.SurfaceMediaMissing(ctx, "t1", []string{held.SHA256}); err != nil || len(got) != 0 {
		t.Errorf("all held: %v, %v", got, err)
	}
}

// A closed surface refers to nothing: its media may be collected after the
// grace, while another surface's refs keep theirs.
func testSurfaceMediaCloseDropsRefs(t *testing.T, s store.Store) {
	ctx := context.Background()
	mine, theirs := mkSurfaceMedia("t1", 'm', 10), mkSurfaceMedia("t1", 'n', 10)
	for _, m := range []store.SurfaceMedia{mine, theirs} {
		if _, err := s.SurfaceMediaPut(ctx, m, 1000); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SurfaceMediaSetRefs(ctx, "t1", "exp_1", []string{mine.SHA256}); err != nil {
		t.Fatal(err)
	}
	if err := s.SurfaceMediaSetRefs(ctx, "t1", "exp_2", []string{theirs.SHA256}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkspaceExposureClose(ctx, "t1", "exp_1", store.WorkspaceExposureClosedUnexposed, time.Now()); err != nil {
		t.Fatal(err)
	}
	removed, _, err := s.SurfaceMediaCollect(ctx, time.Now().Add(time.Hour), 100)
	if err != nil || removed != 1 {
		t.Fatalf("collect after close: %d %v, want the closed surface's one", removed, err)
	}
	if _, err := s.SurfaceMediaGet(ctx, "t1", theirs.SHA256); err != nil {
		t.Errorf("the open surface's media was collected: %v", err)
	}
}

// The tree and its refs are one write: a lost compare-and-set leaves the
// winner's refs, and a hash the tenant does not hold refuses the tree too.
func testSurfaceMediaTreeAndRefsAreOneWrite(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex1", "acme", "ws1", 8790), 4); err != nil {
		t.Fatal(err)
	}
	a, b := mkSurfaceMedia("acme", 'a', 10), mkSurfaceMedia("acme", 'b', 10)
	for _, m := range []store.SurfaceMedia{a, b} {
		if _, err := s.SurfaceMediaPut(ctx, m, 1000); err != nil {
			t.Fatal(err)
		}
	}
	str := func(v string) *string { return &v }
	r1, r2 := str(`{"rev":1}`), str(`{"rev":2}`)
	if ok, err := s.WorkspaceExposureSetTreeMedia(ctx, "acme", "ex1", nil, r1, []string{a.SHA256}); err != nil || !ok {
		t.Fatalf("first write = %v, %v", ok, err)
	}
	// A stale writer loses and leaves a's ref in place.
	if ok, err := s.WorkspaceExposureSetTreeMedia(ctx, "acme", "ex1", nil, r2, []string{b.SHA256}); err != nil || ok {
		t.Fatalf("stale write = %v, %v; want a lost compare-and-set", ok, err)
	}
	var nf *store.ErrNotFound
	if ok, err := s.WorkspaceExposureSetTreeMedia(ctx, "acme", "ex1", r1, r2, []string{strings.Repeat("9", 64)}); !errors.As(err, &nf) || ok {
		t.Fatalf("an unheld hash = %v, %v; want NotFound", ok, err)
	}
	if e, err := s.WorkspaceExposureGet(ctx, "acme", "ex1"); err != nil || e.FluidTree == nil || *e.FluidTree != *r1 {
		t.Fatalf("the refused write changed the tree: %v", err)
	}
	removed, _, err := s.SurfaceMediaCollect(ctx, time.Now().Add(time.Hour), 100)
	if err != nil || removed != 1 {
		t.Fatalf("collect = %d %v, want only b (unreferenced)", removed, err)
	}
	if _, err := s.SurfaceMediaGet(ctx, "acme", a.SHA256); err != nil {
		t.Errorf("the winner's media was collected: %v", err)
	}
}

// Deleting a workspace closes its pages without WorkspaceExposureClose, and
// drops their refs with them: nothing it showed is held for good.
func testSurfaceMediaWorkspaceDeleteDropsRefs(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	createWorkspace(t, s, mkWorkspace("ws2", "acme", "run2", "v", "wk1"))
	for _, e := range []store.WorkspaceExposure{mkExposure("ex1", "acme", "ws1", 8790), mkExposure("ex2", "acme", "ws2", 8791)} {
		if _, err := s.WorkspaceExposureCreate(ctx, e, 4); err != nil {
			t.Fatal(err)
		}
	}
	gone, kept := mkSurfaceMedia("acme", 'g', 10), mkSurfaceMedia("acme", 'k', 10)
	for _, m := range []store.SurfaceMedia{gone, kept} {
		if _, err := s.SurfaceMediaPut(ctx, m, 1000); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SurfaceMediaSetRefs(ctx, "acme", "ex1", []string{gone.SHA256}); err != nil {
		t.Fatal(err)
	}
	if err := s.SurfaceMediaSetRefs(ctx, "acme", "ex2", []string{kept.SHA256}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceDelete(ctx, "acme", "ws1"); err != nil || !ok {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	removed, _, err := s.SurfaceMediaCollect(ctx, time.Now().Add(time.Hour), 100)
	if err != nil || removed != 1 {
		t.Fatalf("collect after the delete = %d %v, want the deleted workspace's one", removed, err)
	}
	if _, err := s.SurfaceMediaGet(ctx, "acme", kept.SHA256); err != nil {
		t.Errorf("the other workspace's media was collected: %v", err)
	}
}

// What an erasure of one user may free: media only that user's surfaces
// refer to; one another user's surface shows too is shared; one nobody
// refers to (another user's picture in its grace) and another tenant's are
// neither.
func testSurfaceMediaOfSubject(t *testing.T, s store.Store) {
	ctx := context.Background()
	alice := mkWorkspace("wa", "acme", "run1", "a", "wk1")
	bob := mkWorkspace("wb", "acme", "run2", "b", "wk1")
	bob.UserID = "bob"
	createWorkspace(t, s, alice)
	createWorkspace(t, s, bob)
	ea := mkExposure("exa", "acme", "wa", 8790)
	eb := mkExposure("exb", "acme", "wb", 8791)
	eb.UserID = "bob"
	for _, e := range []store.WorkspaceExposure{ea, eb} {
		if _, err := s.WorkspaceExposureCreate(ctx, e, 4); err != nil {
			t.Fatal(err)
		}
	}
	only, shared, loose, theirs := mkSurfaceMedia("acme", '1', 10), mkSurfaceMedia("acme", '2', 10), mkSurfaceMedia("acme", '3', 10), mkSurfaceMedia("other", '4', 10)
	for _, m := range []store.SurfaceMedia{only, shared, loose, theirs} {
		if _, err := s.SurfaceMediaPut(ctx, m, 1000); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SurfaceMediaSetRefs(ctx, "acme", "exa", []string{only.SHA256, shared.SHA256}); err != nil {
		t.Fatal(err)
	}
	if err := s.SurfaceMediaSetRefs(ctx, "acme", "exb", []string{shared.SHA256}); err != nil {
		t.Fatal(err)
	}
	gotOnly, gotShared, err := s.SurfaceMediaOfSubject(ctx, "acme", "alice")
	if err != nil || len(gotOnly) != 1 || gotOnly[0] != only.SHA256 || len(gotShared) != 1 || gotShared[0] != shared.SHA256 {
		t.Errorf("alice's = %v %v %v, want only [%s] shared [%s]", gotOnly, gotShared, err, only.SHA256, shared.SHA256)
	}
	gotOnly, gotShared, err = s.SurfaceMediaOfSubject(ctx, "acme", "bob")
	if err != nil || len(gotOnly) != 0 || len(gotShared) != 1 || gotShared[0] != shared.SHA256 {
		t.Errorf("bob's = %v %v %v, want only none, shared [%s]", gotOnly, gotShared, err, shared.SHA256)
	}
}

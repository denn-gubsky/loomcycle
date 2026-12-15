package storetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HM Amendment 5 §A5.1 — a tenant's own font families and their face
// files (store.FontDefStore).

// RunFontDefs asserts the font_defs contract against a backend, each case on
// a fresh store from factory. Its own runner beside Run, as
// RunDesignSystemDefs is.
func RunFontDefs(t *testing.T, factory Factory) {
	t.Helper()
	for name, fn := range map[string]func(*testing.T, store.Store){
		"CreateStoresFilesOnceAndNumbersVersions": testFontDefCreateStoresFilesOnce,
		"ActivePointerFollowsPromoteAndRetire":    testFontDefActivePointer,
		"TenantsDoNotSeeEachOther":                testFontDefTenantsDoNotSeeEachOther,
		"QuotaRefusesTheWholeWrite":               testFontDefQuotaRefusesWholeWrite,
		"ConcurrentCreatesHoldTheQuota":           testFontDefConcurrentCreatesHoldQuota,
	} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			fn(t, s)
		})
	}
}

func mkFontDef(tenant, name, id string) store.FontDefRow {
	return store.FontDefRow{DefID: id, TenantID: tenant, Name: name,
		Definition: json.RawMessage(`{"family":"` + name + `"}`), ContentSHA256: "sha-" + id, CreatedBy: "op"}
}

func mkFontFile(sha string, size int) store.FontFile {
	return store.FontFile{SHA256: sha, Size: int64(size), Data: bytes.Repeat([]byte{byte(len(sha))}, size)}
}

func testFontDefCreateStoresFilesOnce(t *testing.T, s store.Store) {
	ctx := context.Background()
	f := mkFontFile("aa", 100)
	v1, err := s.FontDefCreate(ctx, mkFontDef("t1", "acme", "fd_1"), []string{"aa"}, []store.FontFile{f}, 1000)
	if err != nil || v1.Version != 1 {
		t.Fatalf("create v1: %+v %v", v1, err)
	}
	// v2 names the same file by hash only, and uploads it again too: stored
	// once, counted once.
	v2row := mkFontDef("t1", "acme", "fd_2")
	v2row.ParentDefID = v1.DefID
	v2, err := s.FontDefCreate(ctx, v2row, []string{"aa"}, []store.FontFile{f}, 1000)
	if err != nil || v2.Version != 2 {
		t.Fatalf("create v2: %+v %v", v2, err)
	}
	if n, err := s.FontFileUsage(ctx, "t1"); err != nil || n != 100 {
		t.Errorf("usage %d %v, want 100", n, err)
	}
	got, err := s.FontFileGet(ctx, "t1", "aa")
	if err != nil || got.Size != 100 || !bytes.Equal(got.Data, f.Data) || got.CreatedAt.IsZero() {
		t.Errorf("file read back: %d bytes, %v", len(got.Data), err)
	}
	row, err := s.FontDefGet(ctx, "t1", "fd_2")
	if err != nil || row.ParentDefID != "fd_1" || row.CreatedBy != "op" || string(row.Definition) != `{"family":"acme"}` {
		t.Errorf("row read back: %+v %v", row, err)
	}
	if list, err := s.FontDefListByName(ctx, "t1", "acme"); err != nil || len(list) != 2 || list[0].Version != 2 {
		t.Errorf("list by name: %+v %v", list, err)
	}
	// A face the tenant does not hold is refused, and nothing is written.
	var nf *store.ErrNotFound
	if _, err := s.FontDefCreate(ctx, mkFontDef("t1", "acme", "fd_3"), []string{"zz"}, nil, 1000); !errors.As(err, &nf) {
		t.Errorf("unknown face: %v, want not found", err)
	}
	if list, _ := s.FontDefListByName(ctx, "t1", "acme"); len(list) != 2 {
		t.Errorf("a refused create left a version: %d", len(list))
	}
}

func testFontDefActivePointer(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.FontDefCreate(ctx, mkFontDef("t1", "acme", "fd_1"), nil, nil, 1000); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FontDefCreate(ctx, mkFontDef("t1", "acme", "fd_2"), nil, nil, 1000); err != nil {
		t.Fatal(err)
	}
	var nf *store.ErrNotFound
	if _, err := s.FontDefGetActive(ctx, "t1", "acme"); !errors.As(err, &nf) {
		t.Errorf("active before promote: %v", err)
	}
	if err := s.FontDefSetActive(ctx, "t1", "acme", "fd_2", "op"); err != nil {
		t.Fatal(err)
	}
	if a, err := s.FontDefGetActive(ctx, "t1", "acme"); err != nil || a.DefID != "fd_2" {
		t.Errorf("active: %+v %v", a, err)
	}
	names, err := s.FontDefListNames(ctx, "t1")
	if err != nil || len(names) != 1 || names[0].ActiveVersion != 2 || names[0].VersionCount != 2 {
		t.Errorf("names: %+v %v", names, err)
	}
	if err := s.FontDefSetRetired(ctx, "t1", "fd_2", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FontDefGetActive(ctx, "t1", "acme"); !errors.As(err, &nf) {
		t.Errorf("retiring the active version left a pointer: %v", err)
	}
	if err := s.FontDefSetActive(ctx, "t1", "acme", "fd_2", "op"); err == nil {
		t.Error("a retired version was promoted")
	}
}

func testFontDefTenantsDoNotSeeEachOther(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.FontDefCreate(ctx, mkFontDef("t1", "acme", "fd_1"), []string{"aa"}, []store.FontFile{mkFontFile("aa", 10)}, 1000); err != nil {
		t.Fatal(err)
	}
	if err := s.FontDefSetActive(ctx, "t1", "acme", "fd_1", "op"); err != nil {
		t.Fatal(err)
	}
	var nf *store.ErrNotFound
	if _, err := s.FontDefGet(ctx, "t2", "fd_1"); !errors.As(err, &nf) {
		t.Errorf("t2 read t1's version: %v", err)
	}
	if _, err := s.FontDefGetActive(ctx, "t2", "acme"); !errors.As(err, &nf) {
		t.Errorf("t2 resolved t1's name: %v", err)
	}
	if _, err := s.FontFileGet(ctx, "t2", "aa"); !errors.As(err, &nf) {
		t.Errorf("t2 read t1's file by hash: %v", err)
	}
	if names, _ := s.FontDefListNames(ctx, "t2"); len(names) != 0 {
		t.Errorf("t2 lists t1's names: %+v", names)
	}
	if err := s.FontDefSetRetired(ctx, "t2", "fd_1", true); !errors.As(err, &nf) {
		t.Errorf("t2 retired t1's version: %v", err)
	}
	if err := s.FontDefSetActive(ctx, "t2", "acme", "fd_1", "op"); err == nil {
		t.Error("t2 promoted t1's version")
	}
	// Naming t1's hash without its bytes does not resolve for t2: no
	// existence oracle by hash.
	if _, err := s.FontDefCreate(ctx, mkFontDef("t2", "acme", "fd_2"), []string{"aa"}, nil, 1000); !errors.As(err, &nf) {
		t.Errorf("t2 named t1's file: %v", err)
	}
	if n, _ := s.FontFileUsage(ctx, "t2"); n != 0 {
		t.Errorf("t2's usage %d, want 0", n)
	}
}

func testFontDefQuotaRefusesWholeWrite(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.FontDefCreate(ctx, mkFontDef("t1", "acme", "fd_1"), []string{"aa"}, []store.FontFile{mkFontFile("aa", 600)}, 1000); err != nil {
		t.Fatal(err)
	}
	var q *store.ErrFontQuota
	_, err := s.FontDefCreate(ctx, mkFontDef("t1", "acme", "fd_2"), []string{"bb"}, []store.FontFile{mkFontFile("bb", 401)}, 1000)
	if !errors.As(err, &q) || q.Used != 600 || q.Adding != 401 || q.Limit != 1000 {
		t.Fatalf("over the bound: %v", err)
	}
	if _, err := s.FontFileGet(ctx, "t1", "bb"); err == nil {
		t.Error("a refused write left its file")
	}
	if list, _ := s.FontDefListByName(ctx, "t1", "acme"); len(list) != 1 {
		t.Errorf("a refused write left a version: %d", len(list))
	}
	// Exactly at the bound is taken; another tenant has its own bound.
	if _, err := s.FontDefCreate(ctx, mkFontDef("t1", "acme", "fd_3"), []string{"bb"}, []store.FontFile{mkFontFile("bb", 400)}, 1000); err != nil {
		t.Errorf("at the bound: %v", err)
	}
	if _, err := s.FontDefCreate(ctx, mkFontDef("t2", "acme", "fd_4"), []string{"cc"}, []store.FontFile{mkFontFile("cc", 900)}, 1000); err != nil {
		t.Errorf("t2's own bound: %v", err)
	}
}

// Two creates racing on one tenant, each alone within the bound and together
// over it: exactly one is stored.
func testFontDefConcurrentCreatesHoldQuota(t *testing.T, s store.Store) {
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sha := string(rune('a'+i)) + "x"
			_, errs[i] = s.FontDefCreate(ctx, mkFontDef("t1", "acme"+sha, "fd_"+sha), []string{sha}, []store.FontFile{mkFontFile(sha, 600)}, 1000)
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		}
	}
	if n, _ := s.FontFileUsage(ctx, "t1"); ok != 1 || n != 600 {
		t.Errorf("%d creates stored, usage %d; want 1 and 600 (errors %v)", ok, n, errs)
	}
}

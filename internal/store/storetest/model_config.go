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

// RunModelConfig asserts the model configuration contract (RFC IU) against a
// backend, each case on a fresh store from factory.
func RunModelConfig(t *testing.T, factory Factory) {
	t.Helper()
	for name, fn := range map[string]func(*testing.T, store.Store){
		"AppendGetHistory": testModelConfigAppendGetHistory,
		"StaleBase":        testModelConfigStaleBase,
		"KeepsTheLast":     testModelConfigKeepsTheLast,
		"Policy":           testModelConfigPolicy,
	} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			fn(t, s)
		})
	}
}

func testModelConfigAppendGetHistory(t *testing.T, s store.Store) {
	ctx := context.Background()
	var nf *store.ErrNotFound
	if _, err := s.ModelConfigGet(ctx, store.ModelConfigTenant, "acme", 0); !errors.As(err, &nf) {
		t.Fatalf("a layer that was never set: %v; want ErrNotFound", err)
	}
	at := time.Date(2026, 12, 22, 9, 0, 0, 123456789, time.UTC)
	put := func(scope, tenant, body string, base int64) store.ModelConfigRow {
		t.Helper()
		r, err := s.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: scope, TenantID: tenant, Body: body, Action: "update", CreatedBy: "ops", CreatedAt: at}, base)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.ModelConfigGet(ctx, scope, tenant, 0); err != nil || !reflect.DeepEqual(got, r) {
			t.Fatalf("read back %+v, %v; wrote %+v", got, err, r)
		}
		return r
	}
	// The body is text: key order and spacing are kept.
	put(store.ModelConfigTenant, "acme", `{"tiers": {"low":["b"]},"models":{}}`, 0)
	second := put(store.ModelConfigTenant, "acme", `{}`, 1)
	// The shared tenant is "", and is not the deployment.
	shared := put(store.ModelConfigTenant, "", `{"tiers":{"low":["shared"]}}`, 0)
	dep := put(store.ModelConfigDeployment, "", `{"tiers":{"low":["dep"]}}`, 0)

	if cur, err := s.ModelConfigCurrent(ctx); err != nil || !reflect.DeepEqual(cur, []store.ModelConfigRow{dep, shared, second}) {
		t.Errorf("current = %+v, %v", cur, err)
	}
	hist, err := s.ModelConfigRevisions(ctx, store.ModelConfigTenant, "acme")
	if err != nil || len(hist) != 2 || hist[0].Revision != 2 || hist[1].Body != `{"tiers": {"low":["b"]},"models":{}}` {
		t.Errorf("history = %+v, %v", hist, err)
	}
	if r, err := s.ModelConfigGet(ctx, store.ModelConfigTenant, "acme", 1); err != nil || r.Revision != 1 {
		t.Errorf("revision 1 = %+v, %v", r, err)
	}
	if _, err := s.ModelConfigGet(ctx, store.ModelConfigTenant, "acme", 9); !errors.As(err, &nf) {
		t.Errorf("revision 9: %v; want ErrNotFound", err)
	}
	for name, bad := range map[string]store.ModelConfigRow{
		"no scope":              {TenantID: "a", Body: "{}"},
		"no body":               {Scope: store.ModelConfigTenant, TenantID: "a"},
		"a deployment's tenant": {Scope: store.ModelConfigDeployment, TenantID: "a", Body: "{}"},
	} {
		if _, err := s.ModelConfigAppend(ctx, bad, 0); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func testModelConfigStaleBase(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "acme", Body: `{}`}
	var conflict *store.ErrConflict
	if _, err := s.ModelConfigAppend(ctx, row, 3); !errors.As(err, &conflict) {
		t.Fatalf("a base that does not exist: %v; want ErrConflict", err)
	}
	if _, err := s.ModelConfigAppend(ctx, row, 0); err != nil {
		t.Fatal(err)
	}
	// Eight writers that all saw revision 1: one wins and the rest are told.
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = s.ModelConfigAppend(ctx, row, 1)
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.As(err, &conflict):
			t.Errorf("a losing writer got %v; want ErrConflict", err)
		}
	}
	if cur, err := s.ModelConfigGet(ctx, row.Scope, row.TenantID, 0); won != 1 || err != nil || cur.Revision != 2 {
		t.Errorf("%d writers won, current %+v, %v; want one and revision 2", won, cur, err)
	}
}

func testModelConfigKeepsTheLast(t *testing.T, s store.Store) {
	ctx := context.Background()
	other := store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "beta", Body: `{}`}
	if _, err := s.ModelConfigAppend(ctx, other, 0); err != nil {
		t.Fatal(err)
	}
	row := store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "acme", Body: `{}`}
	const n = store.ModelConfigKeep + 3
	for i := range int64(n) {
		if _, err := s.ModelConfigAppend(ctx, row, i); err != nil {
			t.Fatal(err)
		}
	}
	hist, err := s.ModelConfigRevisions(ctx, row.Scope, row.TenantID)
	if err != nil || len(hist) != store.ModelConfigKeep || hist[0].Revision != n || hist[len(hist)-1].Revision != 4 {
		t.Errorf("kept %d revisions, %v", len(hist), err)
	}
	if hist, err := s.ModelConfigRevisions(ctx, other.Scope, other.TenantID); err != nil || len(hist) != 1 {
		t.Errorf("another tenant's history = %d, %v", len(hist), err)
	}
}

func testModelConfigPolicy(t *testing.T, s store.Store) {
	ctx := context.Background()
	var nf *store.ErrNotFound
	if _, err := s.ModelConfigPolicyGet(ctx, "acme"); !errors.As(err, &nf) {
		t.Fatalf("no policy: %v; want ErrNotFound", err)
	}
	at := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	acme := store.ModelConfigPolicyRow{TenantID: "acme", Body: `{"self_service":false}`, UpdatedBy: "admin", UpdatedAt: at}
	for _, body := range []string{`{}`, acme.Body} {
		r := acme
		r.Body = body
		if err := s.ModelConfigPolicyPut(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.ModelConfigPolicyGet(ctx, "acme"); err != nil || !reflect.DeepEqual(got, acme) {
		t.Errorf("policy = %+v, %v", got, err)
	}
	if err := s.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: "x"}); err == nil {
		t.Error("a policy with no body was accepted")
	}
	if list, err := s.ModelConfigPolicyList(ctx); err != nil || !reflect.DeepEqual(list, []store.ModelConfigPolicyRow{acme}) {
		t.Errorf("list = %+v, %v", list, err)
	}
	for _, want := range []bool{true, false} {
		if had, err := s.ModelConfigPolicyDelete(ctx, "acme"); err != nil || had != want {
			t.Errorf("delete = %v, %v; want %v", had, err, want)
		}
	}
}

package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/snapshot/migrations"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func TestSnapshotModelConfig_CarriesWhatIsInForceAndTheLiveRowStands(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()
	if raw := mustCapture(t, src); strings.Contains(string(raw), `"model_config"`) {
		t.Fatal("a capture with nothing stored carries the section")
	}
	at := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	put := func(s store.Store, scope, tenant, body string, base int64) {
		t.Helper()
		if _, err := s.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: scope, TenantID: tenant, Body: body, CreatedBy: "ops", CreatedAt: at}, base); err != nil {
			t.Fatal(err)
		}
	}
	put(src, store.ModelConfigDeployment, "", `{"tiers":{"low":["dep"]}}`, 0)
	put(src, store.ModelConfigTenant, "acme", `{"tiers":{"low":["old"]}}`, 0)
	put(src, store.ModelConfigTenant, "acme", `{"tiers":{"low":["new"]}}`, 1)
	put(src, store.ModelConfigTenant, "beta", `{"tiers":{"low":["src"]}}`, 0)
	put(src, store.ModelConfigTenant, "gone", `{"tiers":{"low":["x"]}}`, 0)
	put(src, store.ModelConfigTenant, "gone", `{}`, 1)
	if err := src.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: "acme", Body: `{"self_service":false}`, UpdatedBy: "admin", UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	// The target took beta's configuration away itself: that stands.
	put(dst, store.ModelConfigTenant, "beta", `{"tiers":{"low":["dst"]}}`, 0)
	put(dst, store.ModelConfigTenant, "beta", `{}`, 1)

	raw := mustCapture(t, src)
	res := mustRestore(t, dst, raw, RestoreOptions{Validators: passValidators()})
	if res.ModelConfigRestored != 3 || !res.Refresh.ModelConfig {
		t.Errorf("restored %d, refresh %v; want 2 layers and a policy\n%s", res.ModelConfigRestored, res.Refresh.ModelConfig, strings.Join(res.Warnings, "\n"))
	}
	for _, tc := range []struct{ scope, tenant, body string }{
		{store.ModelConfigDeployment, "", `{"tiers":{"low":["dep"]}}`}, {store.ModelConfigTenant, "acme", `{"tiers":{"low":["new"]}}`}, {store.ModelConfigTenant, "beta", `{}`}} {
		if r, err := dst.ModelConfigGet(ctx, tc.scope, tc.tenant, 0); err != nil || r.Body != tc.body {
			t.Errorf("%s %q on the target = %+v, %v; want %s", tc.scope, tc.tenant, r, err, tc.body)
		}
	}
	var nf *store.ErrNotFound
	if _, err := dst.ModelConfigGet(ctx, store.ModelConfigTenant, "gone", 0); !errors.As(err, &nf) {
		t.Errorf("a layer taken away at the source was carried: %v", err)
	}
	if p, err := dst.ModelConfigPolicyGet(ctx, "acme"); err != nil || p.Body != `{"self_service":false}` || p.UpdatedBy != "admin" {
		t.Errorf("policy = %+v, %v", p, err)
	}
	if res := mustRestore(t, dst, raw, RestoreOptions{Validators: passValidators()}); res.ModelConfigRestored != 0 || res.Refresh.ModelConfig {
		t.Errorf("a second restore wrote %d rows", res.ModelConfigRestored)
	}
}

// A layer is written under its tenant's policy, so it is not restored without.
func TestSnapshotModelConfig_WhatCannotBeCheckedIsSkipped(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	ctx := context.Background()
	for _, tenant := range []string{"acme", "beta"} {
		if _, err := src.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: tenant, Body: `{"tiers":{"low":["a"]}}`}, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := src.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: "acme", Body: `{"bad":1}`}); err != nil {
		t.Fatal(err)
	}
	raw := mustCapture(t, src)
	bad := passValidators()
	bad[migrations.SectionModelConfig] = func(e json.RawMessage) error {
		if strings.Contains(string(e), `"bad"`) {
			return errors.New("bad policy")
		}
		return nil
	}
	for name, tc := range map[string]struct {
		opts RestoreOptions
		want int
		says []string
	}{
		"no validator":     {RestoreOptions{}, 0, []string{"nothing on this host can check it"}},
		"a refused policy": {RestoreOptions{Validators: bad}, 1, []string{"bad policy", "the policy it was written under was not restored"}},
	} {
		dst, dstClose := newTestStore(t)
		defer dstClose()
		res := mustRestore(t, dst, raw, tc.opts)
		if res.ModelConfigRestored != tc.want {
			t.Errorf("%s: restored %d, want %d", name, res.ModelConfigRestored, tc.want)
		}
		for _, s := range tc.says {
			if !strings.Contains(strings.Join(res.Warnings, "\n"), s) {
				t.Errorf("%s: no warning saying %q:\n%s", name, s, strings.Join(res.Warnings, "\n"))
			}
		}
	}
}

// One damaged row must not make every capture of the deployment fail.
func TestSnapshotModelConfig_ARowThatIsNotJSONIsLeftOut(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	ctx := context.Background()
	for tenant, body := range map[string]string{"acme": `{"tiers":{"low":["a"]}}`, "beta": `{"tiers":`} {
		if _, err := src.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: tenant, Body: body}, 0); err != nil {
			t.Fatal(err)
		}
		if err := src.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: tenant, Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	// A policy that was taken away has nothing to carry.
	if err := src.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: "gone", Body: `{}`}); err != nil {
		t.Fatal(err)
	}
	var env struct {
		Sections map[string]json.RawMessage `json:"sections"`
	}
	raw := mustCapture(t, src)
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	var sec ModelConfigSection
	if err := json.Unmarshal(env.Sections[migrations.SectionModelConfig], &sec); err != nil {
		t.Fatalf("%v in %s", err, raw)
	}
	if len(sec.Layers) != 1 || sec.Layers[0].TenantID != "acme" || len(sec.Policies) != 1 || sec.Policies[0].TenantID != "acme" {
		t.Errorf("section = %+v, want acme's only", sec)
	}
}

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

// A tenant's document this host cannot read is stored all the same: read back,
// it refuses the tenant's runs. Left out, they would go to the operator's
// models. The deployment's own is left out: stored, it would refuse everyone's.
func TestSnapshotModelConfig_ATenantsUnreadableDocumentIsStoredAndTheDeploymentsIsNot(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	ctx := context.Background()
	layer := func(s store.Store, scope, tenant, body string) {
		t.Helper()
		if _, err := s.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: scope, TenantID: tenant, Body: body}, 0); err != nil {
			t.Fatal(err)
		}
	}
	policy := func(s store.Store, tenant, body string) {
		t.Helper()
		if err := s.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: tenant, Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	layer(src, store.ModelConfigDeployment, "", `{"bad":0}`)
	layer(src, store.ModelConfigTenant, "acme", `{"bad":1}`)
	layer(src, store.ModelConfigTenant, "beta", `{"tiers":{"low":["a"]}}`)
	policy(src, "beta", `{"bad":2}`)
	layer(src, store.ModelConfigTenant, "live", `{"bad":3}`)
	policy(src, "live", `{"bad":4}`)
	raw := mustCapture(t, src)

	dst, dstClose := newTestStore(t)
	defer dstClose()
	layer(dst, store.ModelConfigTenant, "live", `{}`)
	policy(dst, "live", `{}`)
	v := passValidators()
	v[migrations.SectionModelConfig] = func(e json.RawMessage) error {
		if strings.Contains(string(e), `"bad"`) {
			return errors.New("not readable here")
		}
		return nil
	}
	res := mustRestore(t, dst, raw, RestoreOptions{Validators: v})
	if res.ModelConfigRestored != 3 || !res.Refresh.ModelConfig {
		t.Errorf("restored %d, refresh %v; want acme's layer, beta's layer and beta's policy", res.ModelConfigRestored, res.Refresh.ModelConfig)
	}
	for tenant, want := range map[string]string{"acme": `{"bad":1}`, "beta": `{"tiers":{"low":["a"]}}`, "live": `{}`} {
		if r, err := dst.ModelConfigGet(ctx, store.ModelConfigTenant, tenant, 0); err != nil || r.Body != want {
			t.Errorf("%s: layer = %q, %v; want %q", tenant, r.Body, err, want)
		}
	}
	for tenant, want := range map[string]string{"beta": `{"bad":2}`, "live": `{}`} {
		if p, err := dst.ModelConfigPolicyGet(ctx, tenant); err != nil || p.Body != want {
			t.Errorf("%s: policy = %q, %v; want %q", tenant, p.Body, err, want)
		}
	}
	var nf *store.ErrNotFound
	if _, err := dst.ModelConfigGet(ctx, store.ModelConfigDeployment, "", 0); !errors.As(err, &nf) {
		t.Errorf("the deployment's unreadable layer was stored: %v", err)
	}
	for _, says := range [][]string{
		{"model configuration of the deployment", "skipped"},
		{"model configuration of tenant acme", "runs are refused", "not readable here"},
		{"model configuration policy of tenant beta", "runs are refused", "not readable here"},
	} {
		if !hasWarning(res, says...) {
			t.Errorf("no warning saying %q:\n%s", says, strings.Join(res.Warnings, "\n"))
		}
	}
	if hasWarning(res, "tenant live") {
		t.Errorf("a warning about a tenant whose own documents stand:\n%s", strings.Join(res.Warnings, "\n"))
	}
}

func TestSnapshotModelConfig_WithoutAValidatorNothingIsRestored(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	if _, err := src.ModelConfigAppend(context.Background(), store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "acme", Body: `{"tiers":{"low":["a"]}}`}, 0); err != nil {
		t.Fatal(err)
	}
	dst, dstClose := newTestStore(t)
	defer dstClose()
	res := mustRestore(t, dst, mustCapture(t, src), RestoreOptions{})
	if res.ModelConfigRestored != 0 || !hasWarning(res, "nothing on this host can check it") {
		t.Errorf("restored %d:\n%s", res.ModelConfigRestored, strings.Join(res.Warnings, "\n"))
	}
}

type failingModelConfigStore struct {
	store.Store
	layer, policy error
}

func (s failingModelConfigStore) ModelConfigAppend(ctx context.Context, r store.ModelConfigRow, base int64) (store.ModelConfigRow, error) {
	if s.layer != nil {
		return store.ModelConfigRow{}, s.layer
	}
	return s.Store.ModelConfigAppend(ctx, r, base)
}

func (s failingModelConfigStore) ModelConfigPolicyPut(ctx context.Context, r store.ModelConfigPolicyRow) error {
	if s.policy != nil {
		return s.policy
	}
	return s.Store.ModelConfigPolicyPut(ctx, r)
}

// A tenant's document the store did not take would leave its runs on the
// operator's models, so the restore stops; a retry goes on from there.
func TestSnapshotModelConfig_AFailedWriteStopsTheRestore(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	ctx := context.Background()
	if _, err := src.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "acme", Body: `{"tiers":{"low":["a"]}}`}, 0); err != nil {
		t.Fatal(err)
	}
	if err := src.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: "acme", Body: `{"self_service":false}`}); err != nil {
		t.Fatal(err)
	}
	raw := mustCapture(t, src)
	down := errors.New("disk full")
	for name, tc := range map[string]struct {
		st   failingModelConfigStore
		want error
	}{
		"layer":  {failingModelConfigStore{layer: down}, down},
		"policy": {failingModelConfigStore{policy: down}, down},
		// Someone on the target wrote it meanwhile: theirs is the newer word.
		"conflict": {failingModelConfigStore{layer: &store.ErrConflict{Kind: "model_config"}}, nil},
	} {
		dst, dstClose := newTestStore(t)
		defer dstClose()
		tc.st.Store = dst
		if _, err := Restore(ctx, tc.st, raw, RestoreOptions{Validators: passValidators()}); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
		if res := mustRestore(t, dst, raw, RestoreOptions{Validators: passValidators()}); res.ModelConfigRestored == 0 {
			t.Errorf("%s: a retry restored nothing", name)
		}
	}
}

// One damaged row must not make every capture of the deployment fail. A tenant's
// is carried as a string, which no host reads as a document: its runs are
// refused where it is restored, as they are here.
func TestSnapshotModelConfig_ARowThatIsNotJSONIsCarriedAsText(t *testing.T) {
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
	if _, err := src.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: store.ModelConfigDeployment, Body: `{"tiers":`}, 0); err != nil {
		t.Fatal(err)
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
	const text = `"{\"tiers\":"`
	if len(sec.Layers) != 2 || sec.Layers[0].TenantID != "acme" || sec.Layers[1].TenantID != "beta" || string(sec.Layers[1].Body) != text {
		t.Errorf("layers = %+v, want acme's and beta's as text", sec.Layers)
	}
	if len(sec.Policies) != 2 || sec.Policies[0].TenantID != "acme" || sec.Policies[1].TenantID != "beta" || string(sec.Policies[1].Policy) != text {
		t.Errorf("policies = %+v, want acme's and beta's as text", sec.Policies)
	}
}

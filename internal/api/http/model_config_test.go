package http

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/snapshot"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
)

func TestReloadConfig_TheTenantModelPolicyAppliesWithoutARestart(t *testing.T) {
	s := &Server{cfgHolder: config.NewHolder(baselineCfg())}
	next := baselineCfg()
	next.ModelConfig.TenantPolicy.OperatorKey = "deny"
	s.SetConfigReloader(func() (*config.Config, error) { return next, nil })
	res, err := s.ReloadConfig(context.Background(), true)
	if err != nil || !slices.Contains(res.Applied, "model_config") || slices.Contains(res.RestartRequired, "model_config") {
		t.Errorf("reload = %+v, %v; want model_config applied", res, err)
	}
}

// An alias taken out of the yaml fails the runs of a tenant whose own tier names
// it, and the reload says so, the dry run included.
func TestReloadConfig_WarnsOfTheTenantsItBreaks(t *testing.T) {
	st, err := storesqlite.Open(t.TempDir() + "/models.db")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	running := baselineCfg()
	running.Models = map[string]config.ModelRef{"shared": {Provider: "ollama-local", Model: "m"}}
	s := &Server{cfgHolder: config.NewHolder(running)}
	s.modelConfig = modelconfig.NewManager(st, s.cfg)
	if _, err := st.ModelConfigAppend(context.Background(), store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "acme", Body: `{"tiers":{"middle":["shared"]}}`}, 0); err != nil {
		t.Fatal(err)
	}
	warned := func(next *config.Config) int {
		t.Helper()
		s.SetConfigReloader(func() (*config.Config, error) { return next, nil })
		res, err := s.ReloadConfig(context.Background(), true)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, w := range res.Warnings {
			if strings.Contains(w, "1 tenant(s)") {
				n++
			}
		}
		return n
	}
	if n := warned(baselineCfg()); n != 1 {
		t.Errorf("the alias is gone: %d warning(s), want 1", n)
	}
	same := baselineCfg()
	same.Models = running.Models
	if n := warned(same); n != 0 {
		t.Errorf("the alias is still there: %d warning(s)", n)
	}
}

// What a restore writes drives the next run, and a tenant whose documents this
// host cannot read is refused until someone replaces or removes them.
func TestRestoreSnapshot_TheRestoredModelConfigurationIsInForceAtOnce(t *testing.T) {
	ctx := context.Background()
	src, err := storesqlite.Open(t.TempDir() + "/src.db")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	for tenant, body := range map[string]string{
		"acme": `{"tiers":{"low":[{"provider":"openai","model":"from-the-snapshot"}]}}`, "beta": `{"from_the_future":1}`, "gamma": `{"tiers":{"low":[{"provider":"openai","model":"gammas"}]}}`, "delta": `{"tiers":`} {
		if _, err := src.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: tenant, Body: body}, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := src.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: "gamma", Body: `{"models":null}`}); err != nil {
		t.Fatal(err)
	}
	_, raw, err := snapshot.Capture(ctx, src, snapshot.CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	srv, st, cleanup := minimalServerWithSnapshotStore(t)
	defer cleanup()
	srv.modelConfig = modelconfig.NewManager(st, srv.cfg)
	if e, err := srv.ModelConfigManager().Effective(ctx, "acme"); err != nil || e.Layered() {
		t.Fatalf("before the restore: %v", err)
	}
	if _, err := srv.RestoreSnapshot(ctx, connector.RestoreSnapshotRequest{RawJSON: json.RawMessage(raw)}); err != nil {
		t.Fatal(err)
	}
	e, err := srv.ModelConfigManager().Effective(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if low := e.Config.Tiers["low"]; len(low) != 1 || low[0].Model != "from-the-snapshot" {
		t.Errorf("acme's low tier = %+v, want the restored one", low)
	}
	for _, tenant := range []string{"beta", "gamma", "delta"} {
		if _, err := srv.tenantModels(ctx, tenant); !errors.Is(err, modelconfig.ErrUnavailable) {
			t.Errorf("%s: err = %v; want its runs refused, not sent to the operator's models", tenant, err)
		}
	}
	if _, err := srv.tenantModels(ctx, "other"); err != nil {
		t.Errorf("a tenant with nothing restored: %v", err)
	}

	m := srv.ModelConfigManager()
	for _, tenant := range []string{"beta", "delta"} {
		c, err := m.PlanDelete(ctx, store.ModelConfigTenant, tenant)
		if err != nil {
			t.Fatalf("%s: removing the layer: %v", tenant, err)
		}
		if _, err := m.Commit(ctx, c, "admin"); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.SetPolicy(ctx, "gamma", nil, "admin"); err != nil {
		t.Fatal(err)
	}
	for _, tenant := range []string{"beta", "delta"} {
		if e, err := srv.tenantModels(ctx, tenant); err != nil || e.Layered() {
			t.Errorf("%s after its layer is removed: %v", tenant, err)
		}
	}
	if e, err := srv.tenantModels(ctx, "gamma"); err != nil {
		t.Errorf("gamma after its policy is removed: %v", err)
	} else if low := e.Config.Tiers["low"]; len(low) != 1 || low[0].Model != "gammas" {
		t.Errorf("gamma's low tier = %+v, want its restored one", low)
	}
}

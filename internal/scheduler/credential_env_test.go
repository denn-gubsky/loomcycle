package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// A schedule's run gets the variables on the operator's list. One of
// loomcycle's own secrets, or one a yaml webhook verifies deliveries with, is
// skipped although the list names it, and what is skipped is logged by schedule and name, never by value.
func TestScheduler_CredentialVariablesComeFromTheOperatorsList(t *testing.T) {
	t.Setenv("SCHEDULER_LISTED", "listed-value")
	t.Setenv("SCHEDULER_UNLISTED", "unlisted-value")
	t.Setenv("LOOMCYCLE_SECRET_KEY", "own-secret-value")
	t.Setenv("YAML_SIGNING_SECRET", "signing-value")
	cfg := &config.Config{Webhooks: map[string]config.Webhook{"from-yaml": {Auth: config.WebhookAuth{SigningSecretEnv: "YAML_SIGNING_SECRET"}}}}
	cfg.Env.SchedulerEnvAllowlist = []string{"SCHEDULER_LISTED", "LOOMCYCLE_SECRET_KEY", "YAML_SIGNING_SECRET"}
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	row, err := st.ScheduleDefCreate(ctx, store.ScheduleDefRow{DefID: "sd_1", Name: "digest", TenantID: "acme",
		Definition: json.RawMessage(`{"agent":"digest","schedule":"0 9 * * 1","user_credentials_from_env":
			{"listed":"SCHEDULER_LISTED","unlisted":"SCHEDULER_UNLISTED","own":"LOOMCYCLE_SECRET_KEY","signing":"YAML_SIGNING_SECRET","dropped":""}}`)})
	if err != nil {
		t.Fatal(err)
	}
	slot := time.Now().Add(-time.Minute)
	if err := st.ScheduleRunStateSeed(ctx, row.DefID, slot); err != nil {
		t.Fatal(err)
	}
	state, err := st.ScheduleRunStateGet(ctx, row.DefID)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	fr := &fakeRunner{}
	sched := New(Config{TickInterval: time.Hour, EnvAllowlist: cfg.SchedulerCredentialEnvAllowlist()},
		st, fr, nil, &fakeMCP{}, slog.New(slog.NewTextHandler(&logs, nil)))
	waitFiresOnCleanup(t, sched)
	sched.fireOne(ctx, store.ScheduleDueRow{DefID: row.DefID, Name: row.Name, OwnerTenantID: "acme", Definition: row.Definition, NextRunAt: state.NextRunAt}, time.Now())

	calls := fr.Calls()
	if len(calls) != 1 {
		t.Fatalf("fired %d runs, want 1", len(calls))
	}
	if want := map[string]string{"listed": "listed-value"}; !maps.Equal(calls[0].UserCredentials, want) {
		t.Errorf("run has %d credentials, want only \"listed\"", len(calls[0].UserCredentials))
	}
	for _, s := range []string{"schedule=digest", "def_id=sd_1", "SCHEDULER_UNLISTED", "LOOMCYCLE_SECRET_KEY", "YAML_SIGNING_SECRET"} {
		if !strings.Contains(logs.String(), s) {
			t.Errorf("the log does not hold %q:\n%s", s, logs.String())
		}
	}
	if strings.Contains(logs.String(), "credential_key=dropped") {
		t.Error("a key dropped with an empty name is logged as skipped")
	}
	if strings.Contains(logs.String(), "unlisted-value") || strings.Contains(logs.String(), "signing-value") || strings.Contains(logs.String(), "own-secret-value") {
		t.Error("the log holds a value")
	}
}

// The ScheduleDef tool refuses a create or fork naming a variable the
// scheduler would skip, and accepts a fork that only carries one over.
func TestScheduleDefTool_CredentialVariablesNeedTheOperatorsList(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{Webhooks: map[string]config.Webhook{"from-yaml": {Auth: config.WebhookAuth{SigningSecretEnv: "YAML_SIGNING_SECRET"}}}}
	cfg.Env.SchedulerEnvAllowlist = []string{"SCHEDULER_LISTED", "LOOMCYCLE_SECRET_KEY", "YAML_SIGNING_SECRET"}
	cfg.Env.WebhooksEnvAllowlist = []string{"WEBHOOKS_LISTED"}
	tool := &builtin.ScheduleDef{Store: st, Cfg: cfg}
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "operator"})
	ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane)
	ctx = tools.WithScheduleDefPolicy(ctx, tools.ScheduleDefPolicyValue{Scopes: []string{"any"}})
	exec := func(op, name, overlay string) tools.Result {
		t.Helper()
		res, err := tool.Execute(ctx, json.RawMessage(`{"op":"`+op+`","name":"`+name+`","overlay":{`+overlay+`}}`))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	env := func(name string) string { return `"user_credentials_from_env":{"svc":"` + name + `"}` }
	base := `"agent":"digest","schedule":"0 9 * * 1",`

	if res := exec("create", "ok", base+env("SCHEDULER_LISTED")); res.IsError {
		t.Fatalf("create with a listed variable: %s", res.Text)
	}
	for _, tc := range []struct{ op, name, overlay, want string }{
		{"create", "new", base + env("SCHEDULER_UNLISTED"), "SCHEDULER_UNLISTED is not in LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST"},
		{"create", "new", base + env("WEBHOOKS_LISTED"), "WEBHOOKS_LISTED is not in LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST"},
		{"create", "new", base + env("LOOMCYCLE_SECRET_KEY"), "one of loomcycle's own secrets"},
		{"fork", "ok", env("SCHEDULER_UNLISTED"), "SCHEDULER_UNLISTED is not in LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST"},
		{"create", "new", base + env("YAML_SIGNING_SECRET"), "YAML_SIGNING_SECRET verifies webhook deliveries"},
		{"fork", "ok", env("YAML_SIGNING_SECRET"), "YAML_SIGNING_SECRET verifies webhook deliveries"},
		{"fork", "ok", env("LOOMCYCLE_SECRET_KEY"), "one of loomcycle's own secrets"},
	} {
		if res := exec(tc.op, tc.name, tc.overlay); !res.IsError || !strings.Contains(res.Text, tc.want) {
			t.Errorf("%s %s {%s}: error=%v %q, want a refusal with %q", tc.op, tc.name, tc.overlay, res.IsError, res.Text, tc.want)
		}
	}

	// The operator takes the variable off the list: the stored definition can
	// still be disabled, and the name dropped.
	cfg.Env.SchedulerEnvAllowlist = nil
	if res := exec("fork", "ok", `"enabled":false`); res.IsError {
		t.Errorf("fork that only disables: %s", res.Text)
	}
	// The Web UI's form sends the parent's whole map back.
	if res := exec("fork", "ok", env("SCHEDULER_LISTED")); res.IsError {
		t.Errorf("fork repeating the parent's variable: %s", res.Text)
	}
	if res := exec("fork", "ok", env("SCHEDULER_UNLISTED")); !res.IsError {
		t.Error("a fork changing the key to another unlisted variable was accepted")
	}
	if res := exec("fork", "ok", env("")); res.IsError {
		t.Errorf("fork that drops the name: %s", res.Text)
	}
}

// The secret a forward-auth-hmac gate verifies with is one of loomcycle's own:
// a run gets no credential from it, although the operator's list names it.
func TestBuildRunInput_AForwardAuthGatesSecretIsNoCredential(t *testing.T) {
	const env = "LOOMCYCLE_SCHEDTEST_PROXY_SIGNER"
	t.Setenv(env, strings.Repeat("s", 40))
	t.Setenv("LOOMCYCLE_SECRET_KEY", "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
	t.Setenv("SCHEDULER_LISTED", "listed-value")
	cfg, err := config.LoadLayers(config.Layer{Name: "op", Data: []byte(`
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
auth:
  gates:
    proxy:
      kind: header
      preset: forward-auth-hmac
      secret_env: ` + env + `
      trusted_proxy_cidrs: [127.0.0.1]
      identity_map: { tenant: acme }
`)})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Env.SchedulerEnvAllowlist = []string{env, "SCHEDULER_LISTED"}
	in := buildRunInput(scheduleDef{UserCredentialsFromEnv: map[string]string{"gate": env, "listed": "SCHEDULER_LISTED"}},
		cfg.SchedulerCredentialEnvAllowlist(), nil)
	if want := map[string]string{"listed": "listed-value"}; !maps.Equal(in.UserCredentials, want) {
		t.Errorf("run has %d credentials, want only \"listed\"", len(in.UserCredentials))
	}
}

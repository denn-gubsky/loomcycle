package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// credEnvValues is the process environment of these tests.
var credEnvValues = map[string]string{
	"YAML_SIGNING_SECRET":   scopeSecret,
	"YAML_SERVICE_TOKEN":    "yaml-service-value",
	"YAML_BEARER_TOKEN":     "yaml-bearer-value",
	"OPERATOR_LISTED_TOKEN": "operator-listed-value",
	"SCHEDULER_LISTED":      "scheduler-listed-value",
	"LOOMCYCLE_SECRET_KEY":  "own-secret-value",
	// What the stored definitions verify with.
	"LOOMCYCLE_RUNTIME_SECRET": scopeSecret,
}

// credEnvConfig is an operator's yaml webhook declaring two variables, and the
// two operator lists, each naming one more variable.
func credEnvConfig() *config.Config {
	wh := scopeWebhook("")
	wh.Auth.SigningSecretEnv = "YAML_SIGNING_SECRET"
	wh.UserCredentialsFromEnv = map[string]string{"svc": "YAML_SERVICE_TOKEN"}
	cfg := &config.Config{Webhooks: map[string]config.Webhook{"from-yaml": wh}}
	cfg.Env.WebhooksEnvAllowlist = []string{"OPERATOR_LISTED_TOKEN"}
	cfg.Env.SchedulerEnvAllowlist = []string{"SCHEDULER_LISTED"}
	return cfg
}

// deliverForCredentials signs and posts one delivery to path through a
// receiver wired as main wires it, and returns the credentials the run got and
// what was logged.
func deliverForCredentials(t *testing.T, st store.Store, cfg *config.Config, path string) (map[string]string, string) {
	t.Helper()
	var logs bytes.Buffer
	fr := &fakeRunner{runID: "r", agentID: "a"}
	rec := New(Deps{
		Cfg: cfg, Store: st, Runner: fr,
		EnvAllowlist: BuildEnvAllowlist(cfg),
		Now:          fixedClock(time.Unix(1_700_000_000, 0)),
		Getenv:       mapGetenv(credEnvValues),
		Logger:       slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if code, body := postSigned(t, rec, path, []byte(`{"goal":"go"}`), ""); code != http.StatusAccepted {
		t.Fatalf("POST %s = %d %v, want 202", path, code, body)
	}
	return fr.input().UserCredentials, logs.String()
}

// storeWebhook writes an active definition row whose credentials come from
// creds (credential key -> env-var name), as one stored by an earlier release.
func storeWebhook(t *testing.T, st store.Store, row store.WebhookDefRow, creds map[string]string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"enabled": true, "delivery": "spawn", "agent": "x",
		"auth": map[string]any{"kind": "hmac", "header": "X-Hub-Signature-256",
			"signing_secret_env": "LOOMCYCLE_RUNTIME_SECRET"},
		"user_credentials_from_env": creds,
	})
	if err != nil {
		t.Fatal(err)
	}
	row.Definition = body
	if _, err := st.WebhookDefCreate(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if err := st.WebhookDefSetActive(context.Background(), row.TenantID, row.Name, row.DefID, "a_test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
}

// A runtime definition's run gets the variables the operator's two lists name,
// and no other: not one a yaml webhook declares for itself, and not one of
// loomcycle's own secrets. What is skipped is logged by definition and name,
// never by value, and the delivery is still accepted and verified.
func TestReceiver_ARuntimeDefinitionNeedsTheOperatorsList(t *testing.T) {
	creds := map[string]string{
		"signing": "YAML_SIGNING_SECRET",
		"service": "YAML_SERVICE_TOKEN",
		"listed":  "OPERATOR_LISTED_TOKEN",
		"sched":   "SCHEDULER_LISTED",
	}
	want := map[string]string{"listed": "operator-listed-value", "sched": "scheduler-listed-value"}
	for _, tc := range []struct {
		name, path string
		row        store.WebhookDefRow
	}{
		{"a tenant's own definition", "/v1/_webhooks/acme/hook", store.WebhookDefRow{DefID: "wh_t", Name: "hook", TenantID: "acme"}},
		{"a tenant's version of a yaml name", "/v1/_webhooks/acme/from-yaml", store.WebhookDefRow{DefID: "wh_f", Name: "from-yaml", TenantID: "acme"}},
		{"a row copied from the yaml", "/v1/_webhooks/acme/from-yaml", store.WebhookDefRow{DefID: "wh_b", Name: "from-yaml", TenantID: "acme", BootstrappedFromStatic: true}},
		{"a shared definition", "/v1/_webhooks/hook", store.WebhookDefRow{DefID: "wh_s", Name: "hook"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openScopeStore(t)
			storeWebhook(t, st, tc.row, creds)
			got, logs := deliverForCredentials(t, st, credEnvConfig(), tc.path)
			if !maps.Equal(got, want) {
				t.Errorf("run credentials = %v, want %v", got, want)
			}
			for _, s := range []string{"YAML_SERVICE_TOKEN", "YAML_SIGNING_SECRET", tc.row.Name, tc.row.DefID} {
				if !strings.Contains(logs, s) {
					t.Errorf("the log does not name %s:\n%s", s, logs)
				}
			}
			if strings.Contains(logs, "yaml-service-value") || strings.Contains(logs, scopeSecret) {
				t.Errorf("the log holds a value:\n%s", logs)
			}
		})
	}
}

// A yaml webhook still gets the variable it declares, with no list entry, and
// its deliveries still verify against the secret it declares.
func TestReceiver_AYamlWebhookGetsItsOwnDeclaredVariables(t *testing.T) {
	for _, path := range []string{"/v1/_webhooks/from-yaml", "/v1/_webhooks/acme/from-yaml"} {
		got, _ := deliverForCredentials(t, openScopeStore(t), credEnvConfig(), path)
		if want := map[string]string{"svc": "yaml-service-value"}; !maps.Equal(got, want) {
			t.Errorf("%s: run credentials = %v, want %v", path, got, want)
		}
	}
}

// loomcycle's own secrets are handed to no run: not with the name on an
// operator list, and not to a yaml webhook that declares it.
func TestReceiver_LoomcyclesOwnSecretIsNeverACredential(t *testing.T) {
	cfg := credEnvConfig()
	cfg.Env.WebhooksEnvAllowlist = append(cfg.Env.WebhooksEnvAllowlist, "LOOMCYCLE_SECRET_KEY")
	wh := cfg.Webhooks["from-yaml"]
	wh.UserCredentialsFromEnv = map[string]string{"own": "LOOMCYCLE_SECRET_KEY"}
	cfg.Webhooks["from-yaml"] = wh
	st := openScopeStore(t)
	storeWebhook(t, st, store.WebhookDefRow{DefID: "wh_t", Name: "hook", TenantID: "acme"}, wh.UserCredentialsFromEnv)
	for _, path := range []string{"/v1/_webhooks/from-yaml", "/v1/_webhooks/acme/hook"} {
		if got, _ := deliverForCredentials(t, st, cfg, path); len(got) != 0 {
			t.Errorf("%s: run credentials = %v, want none", path, slices.Collect(maps.Keys(got)))
		}
	}
}

// A variable a yaml webhook verifies deliveries with is handed to no run,
// though both lists name it and the yaml webhook asks for it: not to a runtime
// webhook, not to a yaml one. Deliveries still verify with it, and boot says
// the yaml webhook asks for it.
func TestReceiver_AVerificationSecretIsNeverACredential(t *testing.T) {
	cfg := credEnvConfig()
	cfg.Env.WebhooksEnvAllowlist = []string{"YAML_SIGNING_SECRET", "YAML_BEARER_TOKEN"}
	cfg.Env.SchedulerEnvAllowlist = []string{"YAML_SIGNING_SECRET", "YAML_BEARER_TOKEN"}
	cfg.Webhooks["bearer-hook"] = config.Webhook{Auth: config.WebhookAuth{Kind: "bearer", BearerTokenEnv: "YAML_BEARER_TOKEN"}}
	creds := map[string]string{"signing": "YAML_SIGNING_SECRET", "bearer": "YAML_BEARER_TOKEN"}
	wh := cfg.Webhooks["from-yaml"]
	wh.UserCredentialsFromEnv = creds
	cfg.Webhooks["from-yaml"] = wh
	st := openScopeStore(t)
	storeWebhook(t, st, store.WebhookDefRow{DefID: "wh_t", Name: "hook", TenantID: "acme"}, creds)
	for _, path := range []string{"/v1/_webhooks/from-yaml", "/v1/_webhooks/acme/hook"} {
		got, logs := deliverForCredentials(t, st, cfg, path)
		if len(got) != 0 {
			t.Errorf("%s: the run got %v, want no credential", path, slices.Collect(maps.Keys(got)))
		}
		if !strings.Contains(logs, "YAML_BEARER_TOKEN") || strings.Contains(logs, "yaml-bearer-value") {
			t.Errorf("%s: the log must name the variable and never its value:\n%s", path, logs)
		}
	}
	warns := strings.Join(UnresolvableStaticSecrets(cfg, BuildEnvAllowlist(cfg), mapGetenv(credEnvValues)), "\n")
	if !strings.Contains(warns, `"signing" names YAML_SIGNING_SECRET`) {
		t.Errorf("boot does not warn of the yaml webhook's credential:\n%s", warns)
	}
}

// The WebhookDef tool tells the author at once: a create or fork naming a
// variable the receiver would not hand over is refused and writes nothing. A
// fork that only carries such a name over is accepted, so a stored definition
// can still be changed or disabled.
func TestWebhookDefTool_CredentialVariablesNeedTheOperatorsList(t *testing.T) {
	cfg := credEnvConfig()
	cfg.Env.WebhooksEnvAllowlist = append(cfg.Env.WebhooksEnvAllowlist, "LOOMCYCLE_SECRET_KEY", "YAML_SIGNING_SECRET")
	st := openScopeStore(t)
	tool := &builtin.WebhookDef{Store: st, Cfg: cfg}
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "operator"})
	ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane)
	ctx = tools.WithWebhookDefPolicy(ctx, tools.WebhookDefPolicyValue{Scopes: []string{"any"}})
	exec := func(op, name, overlay string) tools.Result {
		t.Helper()
		res, err := tool.Execute(ctx, json.RawMessage(`{"op":"`+op+`","name":"`+name+`","overlay":{`+overlay+`}}`))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	env := func(name string) string { return `"user_credentials_from_env":{"svc":"` + name + `"}` }
	base := `"enabled":true,"delivery":"spawn","agent":"x","auth":{"signing_secret_env":"LOOMCYCLE_S"}`

	if res := exec("create", "ok", base+`,`+env("OPERATOR_LISTED_TOKEN")); res.IsError {
		t.Fatalf("create with a listed variable: %s", res.Text)
	}
	for _, tc := range []struct{ op, name, overlay, want string }{
		{"create", "new", base + `,` + env("YAML_SERVICE_TOKEN"), "YAML_SERVICE_TOKEN is not in LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST"},
		{"create", "new", base + `,` + env("YAML_SIGNING_SECRET"), "send an empty value for this key to drop it"},
		{"create", "new", base + `,` + env("LOOMCYCLE_SECRET_KEY"), "one of loomcycle's own secrets"},
		{"fork", "ok", env("YAML_SERVICE_TOKEN"), "YAML_SERVICE_TOKEN is not in LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST"},
		{"fork", "ok", env("YAML_SIGNING_SECRET"), "send an empty value for this key to drop it"},
		{"fork", "ok", env("LOOMCYCLE_SECRET_KEY"), "one of loomcycle's own secrets"},
	} {
		if res := exec(tc.op, tc.name, tc.overlay); !res.IsError || !strings.Contains(res.Text, tc.want) {
			t.Errorf("%s %s {%s}: error=%v %q, want a refusal with %q", tc.op, tc.name, tc.overlay, res.IsError, res.Text, tc.want)
		}
	}
	if rows, err := st.WebhookDefListByName(ctx, "new"); err != nil || len(rows) != 0 {
		t.Errorf("a refused create left %d rows (err %v), want none", len(rows), err)
	}

	// A fork of this yaml webhook names a verification variable of its own.
	own := `"auth":{"signing_secret_env":"LOOMCYCLE_S"},`
	if res := exec("fork", "from-yaml", own+`"agent":"y"`); res.IsError {
		t.Errorf("fork of the yaml webhook: %s", res.Text)
	}
	// The Web UI's form sends the parent's whole map back.
	if res := exec("fork", "from-yaml", own+`"enabled":false,`+env("YAML_SERVICE_TOKEN")); res.IsError {
		t.Errorf("fork repeating the parent's variable: %s", res.Text)
	}
	if res := exec("fork", "from-yaml", env("UNLISTED_TOKEN")); !res.IsError {
		t.Error("a fork changing the key to another unlisted variable was accepted")
	}
	if res := exec("fork", "from-yaml", `"user_credentials_from_env":{"other":"YAML_SERVICE_TOKEN"}`); !res.IsError {
		t.Error("a fork naming the parent's variable for a new key was accepted")
	}

	// A stored definition naming a verification secret, or an own secret, is
	// forked by dropping the name.
	storeWebhook(t, st, store.WebhookDefRow{DefID: "wh_v", Name: "verifier"}, map[string]string{"svc": "YAML_SIGNING_SECRET"})
	if res := exec("fork", "verifier", `"enabled":false`); !res.IsError {
		t.Error("a fork that carries over a verification secret was accepted")
	}
	if res := exec("fork", "verifier", env("")); res.IsError {
		t.Errorf("a fork that drops the verification secret: %s", res.Text)
	}
	storeWebhook(t, st, store.WebhookDefRow{DefID: "wh_old", Name: "old"}, map[string]string{"svc": "LOOMCYCLE_SECRET_KEY"})
	if res := exec("fork", "old", `"enabled":false`); !res.IsError {
		t.Error("a fork that carries over one of loomcycle's own secrets was accepted")
	}
	if res := exec("fork", "old", env("LOOMCYCLE_SECRET_KEY")); !res.IsError {
		t.Error("a fork that repeats one of loomcycle's own secrets was accepted")
	}
	if res := exec("fork", "old", env("")); res.IsError {
		t.Errorf("a fork that drops the name: %s", res.Text)
	}
}

// A stored webhook definition verifies only with a LOOMCYCLE_* variable. Any
// other name, listed by the operator, declared by a yaml webhook or known to
// the yaml's ${...}, is answered as a secret that does not resolve, and the log
// names the webhook and the variable, never the value. So is a definition
// stored before that rule, and a tenant's version of a yaml webhook's name;
// the yaml webhook itself still verifies.
func TestReceiver_AStoredDefinitionVerifiesOnlyWithALoomcycleVariable(t *testing.T) {
	env := maps.Clone(credEnvValues)
	env["OPERATOR_LISTED_TOKEN"], env["GITHUB_TOKEN"] = scopeSecret, scopeSecret
	for _, tc := range []struct {
		name, path, secretEnv string
		row                   *store.WebhookDefRow
		want                  int
	}{
		{"a tenant's, listed", "/v1/_webhooks/acme/hook", "OPERATOR_LISTED_TOKEN", &store.WebhookDefRow{DefID: "wh_t", Name: "hook", TenantID: "acme"}, http.StatusServiceUnavailable},
		{"a tenant's, yaml-declared", "/v1/_webhooks/acme/hook", "YAML_SIGNING_SECRET", &store.WebhookDefRow{DefID: "wh_t", Name: "hook", TenantID: "acme"}, http.StatusServiceUnavailable},
		{"a tenant's, known third-party", "/v1/_webhooks/acme/hook", "GITHUB_TOKEN", &store.WebhookDefRow{DefID: "wh_t", Name: "hook", TenantID: "acme"}, http.StatusServiceUnavailable},
		{"a tenant's version of a yaml name", "/v1/_webhooks/acme/from-yaml", "YAML_SIGNING_SECRET", &store.WebhookDefRow{DefID: "wh_f", Name: "from-yaml", TenantID: "acme"}, http.StatusServiceUnavailable},
		{"a shared one", "/v1/_webhooks/hook", "OPERATOR_LISTED_TOKEN", &store.WebhookDefRow{DefID: "wh_s", Name: "hook"}, http.StatusServiceUnavailable},
		{"a LOOMCYCLE_ name", "/v1/_webhooks/acme/hook", "LOOMCYCLE_RUNTIME_SECRET", &store.WebhookDefRow{DefID: "wh_t", Name: "hook", TenantID: "acme"}, http.StatusAccepted},
		{"the yaml webhook", "/v1/_webhooks/from-yaml", "YAML_SIGNING_SECRET", nil, http.StatusAccepted},
		{"the yaml webhook, listed", "/v1/_webhooks/from-yaml", "OPERATOR_LISTED_TOKEN", nil, http.StatusAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, st := credEnvConfig(), openScopeStore(t)
			if tc.row != nil {
				putWebhookDef(t, st, tc.row.TenantID, tc.row.Name, map[string]any{
					"enabled": true, "delivery": "spawn", "agent": "x",
					"auth": map[string]any{"kind": "hmac", "header": "X-Hub-Signature-256", "signing_secret_env": tc.secretEnv},
				})
			} else {
				wh := cfg.Webhooks["from-yaml"]
				wh.Auth.SigningSecretEnv = tc.secretEnv
				cfg.Webhooks["from-yaml"] = wh
			}
			var logs bytes.Buffer
			fr := &fakeRunner{runID: "r", agentID: "a"}
			rec := New(Deps{
				Cfg: cfg, Store: st, Runner: fr, EnvAllowlist: BuildEnvAllowlist(cfg),
				Now: fixedClock(time.Unix(1_700_000_000, 0)), Getenv: mapGetenv(env),
				Logger: slog.New(slog.NewTextHandler(&logs, nil)),
			})
			code, _ := postSigned(t, rec, tc.path, []byte(`{"goal":"go"}`), "")
			if code != tc.want || fr.wasCalled() != (tc.want == http.StatusAccepted) {
				t.Fatalf("POST %s = %d, run started %v, want %d", tc.path, code, fr.wasCalled(), tc.want)
			}
			if tc.want == http.StatusAccepted {
				return
			}
			if !strings.Contains(logs.String(), "webhook="+tc.row.Name) || !strings.Contains(logs.String(), tc.secretEnv) {
				t.Errorf("the log does not name the webhook and the variable:\n%s", logs.String())
			}
			if strings.Contains(logs.String(), scopeSecret) {
				t.Errorf("the log holds the value:\n%s", logs.String())
			}
		})
	}
}

// Boot names each yaml team's webhook that cannot verify, and no other.
func TestUnresolvableStaticSecrets_NamesATeamWebhookThatCannotVerify(t *testing.T) {
	cfg := &config.Config{Teams: map[string]config.Team{"triage": {Definition: json.RawMessage(`{"local":{"webhooks":{
		"old":{"channel":"./e","auth":{"signing_secret_env":"TEAM_HOOK_SECRET"}},
		"own":{"channel":"./e","auth":{"signing_secret_env":"LOOMCYCLE_AUTH_TOKEN"}},
		"unset":{"channel":"./e","auth":{"signing_secret_env":"LOOMCYCLE_UNSET_SECRET"}},
		"stored":{"channel":"./e","auth":{"secret":"$cred:hook"}},
		"good":{"channel":"./e","auth":{"signing_secret_env":"LOOMCYCLE_TEAM_SECRET"}}}}}`)}}}
	warns := UnresolvableStaticSecrets(cfg, BuildEnvAllowlist(cfg), mapGetenv(map[string]string{"LOOMCYCLE_TEAM_SECRET": "s", "LOOMCYCLE_AUTH_TOKEN": "t"}))
	slices.Sort(warns)
	want := [][3]string{{`"triage/old"`, "TEAM_HOOK_SECRET", "503"}, {`"triage/own"`, "LOOMCYCLE_AUTH_TOKEN", "the whole team is refused"}, {`"triage/unset"`, "LOOMCYCLE_UNSET_SECRET", "503"}}
	if len(warns) != len(want) {
		t.Fatalf("warnings = %q, want %d", warns, len(want))
	}
	for i, w := range want {
		if !strings.Contains(warns[i], w[0]) || !strings.Contains(warns[i], w[1]) || !strings.Contains(warns[i], w[2]) {
			t.Errorf("warning %q, want it to hold %q", warns[i], w)
		}
	}
}

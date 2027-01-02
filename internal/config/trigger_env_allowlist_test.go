package config

import (
	"maps"
	"strings"
	"testing"
)

// A variable a yaml team's own webhook verifies deliveries with is on neither
// credential list, though the operator lists it, whatever its name: as a
// variable a webhooks: entry verifies with is.
func TestCredentialEnvAllowlists_LeaveOutATeamWebhooksSecret(t *testing.T) {
	cfg := mustLoadYAML(t, `
teams:
  triage:
    entry: done
    local:
      channels: {events: {scope: tenant}}
      webhooks:
        hmac: {channel: ./events, auth: {signing_secret_env: LOOMCYCLE_TEAM_HMAC}}
        bearer: {channel: ./events, auth: {kind: bearer, bearer_token_env: TEAM_BEARER}}
    states: [{state: done, handler: {kind: terminal}}]
`)
	cfg.Env.WebhooksEnvAllowlist = []string{"LOOMCYCLE_TEAM_HMAC", "TEAM_BEARER", "WEBHOOKS_LISTED"}
	cfg.Env.SchedulerEnvAllowlist = []string{"LOOMCYCLE_TEAM_HMAC", "TEAM_BEARER", "SCHEDULER_LISTED"}
	if got, want := cfg.WebhookVerificationEnvs(), map[string]bool{"LOOMCYCLE_TEAM_HMAC": true, "TEAM_BEARER": true}; !maps.Equal(got, want) {
		t.Errorf("verification names = %v, want %v", got, want)
	}
	if got, want := cfg.SchedulerCredentialEnvAllowlist(), map[string]bool{"SCHEDULER_LISTED": true}; !maps.Equal(got, want) {
		t.Errorf("a schedule's credential names = %v, want %v", got, want)
	}
	if got, want := cfg.WebhookCredentialEnvAllowlist(), map[string]bool{"SCHEDULER_LISTED": true, "WEBHOOKS_LISTED": true}; !maps.Equal(got, want) {
		t.Errorf("a webhook's credential names = %v, want %v", got, want)
	}
}

// Outside the yaml's webhooks: block a webhook verifies with a LOOMCYCLE_*
// variable or a stored credential. The variable judged is the one its kind
// reads.
func TestCheckRuntimeWebhookSecretEnv_TakesOnlyTheLoomcycleNamespace(t *testing.T) {
	for _, tc := range []struct {
		name string
		auth WebhookAuth
		want string // in the refusal; "" when accepted
	}{
		{"hmac", WebhookAuth{SigningSecretEnv: "LOOMCYCLE_S"}, ""},
		{"bearer", WebhookAuth{Kind: "bearer", BearerTokenEnv: "LOOMCYCLE_B"}, ""},
		{"a stored credential", WebhookAuth{Secret: "$cred:s"}, ""},
		{"none", WebhookAuth{Kind: "none"}, ""},
		{"a leftover of the other kind", WebhookAuth{Kind: "bearer", BearerTokenEnv: "LOOMCYCLE_B", SigningSecretEnv: "OTHER"}, ""},
		{"hmac, other name", WebhookAuth{SigningSecretEnv: "OTHER"}, `auth.signing_secret_env "OTHER"`},
		{"hmac spelled out", WebhookAuth{Kind: " HMAC ", SigningSecretEnv: "OTHER"}, `auth.signing_secret_env "OTHER"`},
		{"bearer, other name", WebhookAuth{Kind: "bearer", BearerTokenEnv: "OTHER"}, `auth.bearer_token_env "OTHER"`},
		{"a known third-party name", WebhookAuth{SigningSecretEnv: "GITHUB_TOKEN"}, `"GITHUB_TOKEN"`},
	} {
		err := CheckRuntimeWebhookSecretEnv(tc.auth)
		if (err != nil) != (tc.want != "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want a refusal with %q", tc.name, err, tc.want)
		}
	}
}

// The receiver and the boot scan both ask this one, so a name that only the
// own-secret rule refuses must be refused here too.
func TestCheckRuntimeWebhookVerifies_RefusesLoomcyclesOwnSecrets(t *testing.T) {
	if err := CheckRuntimeWebhookVerifies(WebhookAuth{SigningSecretEnv: "LOOMCYCLE_AUTH_TOKEN"}); err == nil || !strings.Contains(err.Error(), "LOOMCYCLE_AUTH_TOKEN") {
		t.Errorf("own secret: %v, want a refusal naming it", err)
	}
	if err := CheckRuntimeWebhookVerifies(WebhookAuth{SigningSecretEnv: "OTHER"}); err == nil {
		t.Error("a name outside the namespace was accepted")
	}
	for _, a := range []WebhookAuth{{SigningSecretEnv: "LOOMCYCLE_S"}, {Secret: "$cred:s", SigningSecretEnv: "OTHER"}, {Kind: "none"}} {
		if err := CheckRuntimeWebhookVerifies(a); err != nil {
			t.Errorf("%+v: %v", a, err)
		}
	}
}

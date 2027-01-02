package config

import (
	"encoding/json"
	"fmt"
	"strings"
)

// The env-var-NAME allowlists the trigger fire paths read
// user_credentials_from_env through. They live here, not beside each fire
// path, because the ScheduleDef and WebhookDef tools must answer the same
// question the fire path does — "will this name actually resolve?" — before
// they re-enable a def restored without its credentials. One implementation
// per trigger keeps the tool and the fire path from drifting apart.

// CheckRuntimeWebhookSecretEnv refuses a verification secret that a webhook
// other than a plain yaml `webhooks:` entry (a stored definition, a team's own
// webhook) names outside the LOOMCYCLE_ namespace. No operator list admits
// such a name for it. a is the auth block as a delivery sees it
// (Webhook.WithProviderDefaults). Only the variable a's kind reads is judged,
// so a name left behind by a change of kind does not count.
//
// The receiver asks this on every delivery and the WebhookDef and TeamDef
// tools ask it before they write, so the two cannot differ. Whether the name is
// one of loomcycle's own secrets is asked separately (IsInfraSecretEnv).
func CheckRuntimeWebhookSecretEnv(a WebhookAuth) error {
	field, name := a.SecretEnv()
	if name == "" || strings.HasPrefix(name, "LOOMCYCLE_") {
		return nil
	}
	return fmt.Errorf("auth.%s %q cannot verify this webhook: only a webhooks: entry in the yaml may use a variable whose name does not start with LOOMCYCLE_. "+
		"Set auth.%s to a LOOMCYCLE_* variable, or store the value as a credential and set auth.secret to \"$cred:<name>\"", field, name, field)
}

// CheckRuntimeWebhookVerifies is CheckRuntimeWebhookSecretEnv plus the rule
// that one of loomcycle's own secrets verifies nothing: every reason the NAME of
// a's variable alone keeps a runtime webhook from ever taking a delivery. The
// receiver asks it on each delivery and the boot scan
// (lookup.UnverifiableWebhooks) asks it once, so the log and the receiver
// cannot disagree.
func CheckRuntimeWebhookVerifies(a WebhookAuth) error {
	if err := CheckRuntimeWebhookSecretEnv(a); err != nil {
		return err
	}
	if _, name := a.SecretEnv(); IsInfraSecretEnv(name) {
		return fmt.Errorf("auth: env var %q is one of loomcycle's own secrets and cannot verify a webhook", name)
	}
	return nil
}

// SecretEnv is the variable a delivery's secret is read from, and the field
// that names it: signing_secret_env for hmac (the default kind), bearer_token_env
// for bearer. Both are "" for any other kind and for a stored credential, which
// read no variable.
func (a WebhookAuth) SecretEnv() (field, name string) {
	if a.Secret != "" {
		return "", ""
	}
	switch strings.ToLower(strings.TrimSpace(a.Kind)) {
	case "", "hmac":
		return "signing_secret_env", a.SigningSecretEnv
	case "bearer":
		return "bearer_token_env", a.BearerTokenEnv
	}
	return "", ""
}

// TeamWebhookAuths is the auth block of every webhook a yaml team declares
// under local.webhooks, keyed "<team>/<webhook>".
func (c *Config) TeamWebhookAuths() map[string]WebhookAuth {
	out := make(map[string]WebhookAuth)
	if c == nil {
		return out
	}
	for team, t := range c.Teams {
		for name, a := range TeamDefinitionWebhookAuths(t.Definition) {
			out[team+"/"+name] = a
		}
	}
	return out
}

// TeamDefinitionWebhookAuths is the auth block of every webhook a team
// definition, from the yaml or the store, declares under local.webhooks, by
// webhook name. An entry that does not decode is left out: the team's own
// checks refuse it.
func TeamDefinitionWebhookAuths(definition json.RawMessage) map[string]WebhookAuth {
	out := make(map[string]WebhookAuth)
	var def struct {
		Local struct {
			Webhooks map[string]json.RawMessage `json:"webhooks"`
		} `json:"local"`
	}
	if json.Unmarshal(definition, &def) != nil {
		return out
	}
	for name, body := range def.Local.Webhooks {
		var w struct {
			Auth WebhookAuth `json:"auth"`
		}
		if json.Unmarshal(body, &w) == nil {
			out[name] = w.Auth
		}
	}
	return out
}

// WebhookVerificationEnvs is the env-var names the yaml's webhooks, and the
// webhooks its teams declare for themselves, verify their deliveries with: each
// one's signing_secret_env and bearer_token_env, a disabled webhook's too. Such
// a variable is never a run's credential, whatever
// a list or the webhook itself says, so both credential lists below leave it
// out. (auth.secret and previous_secret name stored credentials, not
// variables.)
func (c *Config) WebhookVerificationEnvs() map[string]bool {
	names := make(map[string]bool)
	if c == nil {
		return names
	}
	add := func(a WebhookAuth) {
		for _, name := range []string{a.SigningSecretEnv, a.BearerTokenEnv} {
			if name != "" {
				names[name] = true
			}
		}
	}
	for _, w := range c.Webhooks {
		add(w.Auth)
	}
	for _, a := range c.TeamWebhookAuths() {
		add(a)
	}
	return names
}

// SchedulerCredentialEnvAllowlist is the set of env-var names a scheduled run
// may read through user_credentials_from_env: exactly
// LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST without WebhookVerificationEnvs. Empty by
// default, so a default install resolves no env credential for a schedule at
// all.
func (c *Config) SchedulerCredentialEnvAllowlist() map[string]bool {
	allow := make(map[string]bool)
	if c == nil {
		return allow
	}
	verifies := c.WebhookVerificationEnvs()
	for _, name := range c.Env.SchedulerEnvAllowlist {
		if name != "" && !verifies[name] {
			allow[name] = true
		}
	}
	return allow
}

// WebhookCredentialEnvAllowlist is the set of env-var names the run of a
// RUNTIME webhook definition may read through user_credentials_from_env: the
// two operator lists, LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST and
// LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST without WebhookVerificationEnvs, and
// nothing else. A webhook declared in
// the yaml may also use the names it declares itself; the receiver adds those
// for that webhook alone.
//
// loomcycle's own secrets are not filtered here: IsInfraSecretEnv grows as
// principals are declared, so every reader of this list asks it at use time.
func (c *Config) WebhookCredentialEnvAllowlist() map[string]bool {
	allow := c.SchedulerCredentialEnvAllowlist()
	if c == nil {
		return allow
	}
	verifies := c.WebhookVerificationEnvs()
	for _, name := range c.Env.WebhooksEnvAllowlist {
		if name != "" && !verifies[name] {
			allow[name] = true
		}
	}
	return allow
}

// WebhookEnvAllowlist is the env-var-NAME allowlist the webhook receiver
// resolves the VERIFICATION secrets of the yaml's own webhooks through. A
// stored definition or a team's own webhook is held to
// CheckRuntimeWebhookSecretEnv first, which no list widens. It is the union of:
//
//   - the two operator lists (WebhookCredentialEnvAllowlist; the names that
//     leaves out come back from the webhooks below);
//   - every env-var NAME declared by a STATIC (operator-authored) webhook in
//     Webhooks: the HMAC signing secret, the bearer token, and every value
//     in user_credentials_from_env.
//
// Static-declared names are auto-trusted because the operator wrote the yaml.
// Requiring them to ALSO appear in the allowlist env var was the F23 trap: a
// static webhook's own signing_secret_env silently never resolved (the
// allowlist stayed at 0 names) and every signed delivery 503'd.
//
// It does not decide what a run is handed: user_credentials_from_env of a
// runtime definition needs an explicit entry on an operator list
// (WebhookCredentialEnvAllowlist).
func (c *Config) WebhookEnvAllowlist() map[string]bool {
	allow := c.WebhookCredentialEnvAllowlist()
	if c == nil {
		return allow
	}
	add := func(name string) {
		if name != "" {
			allow[name] = true
		}
	}
	for _, w := range c.Webhooks {
		add(w.Auth.SigningSecretEnv)
		add(w.Auth.BearerTokenEnv)
		for _, envName := range w.UserCredentialsFromEnv {
			add(envName)
		}
	}
	return allow
}

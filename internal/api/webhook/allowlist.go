package webhook

import (
	"fmt"
	"maps"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// BuildEnvAllowlist computes the env-var-NAME allowlist the receiver resolves
// a STATIC webhook's verification secret through: the operator knobs plus every
// name a STATIC webhook declares. See config.(*Config).WebhookEnvAllowlist for the rationale.
// What a run is handed is narrower: see credentialEnv.
func BuildEnvAllowlist(cfg *config.Config) map[string]bool {
	return cfg.WebhookEnvAllowlist()
}

// credentialEnv is the env-var names w's user_credentials_from_env may read.
// operatorList is config.(*Config).WebhookCredentialEnvAllowlist, which is all
// a runtime definition gets. static says w is the yaml's own entry
// (lookup.WebhookOwner.Static, never a stored row, whatever it was copied
// from): the operator wrote the names it declares, so it may read those too,
// except verifies (config.(*Config).WebhookVerificationEnvs), which operatorList
// already leaves out.
func credentialEnv(w config.Webhook, static bool, operatorList, verifies map[string]bool) map[string]bool {
	if !static || len(w.UserCredentialsFromEnv) == 0 {
		return operatorList
	}
	allow := maps.Clone(operatorList)
	if allow == nil {
		allow = make(map[string]bool, len(w.UserCredentialsFromEnv))
	}
	for _, envName := range w.UserCredentialsFromEnv {
		if !verifies[envName] {
			allow[envName] = true
		}
	}
	return allow
}

// UnresolvableStaticSecrets returns one human-readable warning per STATIC
// webhook that is misconfigured in a way that will fail every delivery:
//
//   - enabled:false (addressable but inert — 404s every delivery);
//   - a verify secret that will not resolve at request time (not allowlisted
//     and not LOOMCYCLE_*-prefixed, or allowlisted-but-unset/empty);
//   - auth.kind requires a secret but none is configured;
//   - a metadata key "webhook" on a webhook that lists events (the receiver
//     replaces it with the delivery's provider, event and id);
//   - a payload_mapping path that does not parse (the yaml load accepts it,
//     as it always has; the WebhookDef tool refuses it);
//   - a user_credentials_from_env variable that is one of loomcycle's own
//     secrets, or verifies a yaml webhook (deliveries work; their runs start
//     without it).
//
// A yaml team's own webhook whose secret env cannot verify it or is unset is
// reported too. Such a team is written and runs, and that webhook answers 503;
// but a team that names one of loomcycle's own secrets is not written at all: its
// webhooks answer 404, unless a version of it is active already (an older one of
// the yaml's, or one made over the API), which then goes on.
//
// Stored definitions are not here: lookup.UnverifiableWebhooks reads those.
//
// Logged once at boot so an operator seeing "env_allowlist=N names" also sees
// exactly which webhook will 503 and why — the discoverability gap that made
// F23 a multi-hour dead end. Pure + getenv-injected for unit-testing; the
// returned slice order is unspecified (map iteration).
func UnresolvableStaticSecrets(cfg *config.Config, allow map[string]bool, getenv func(string) string) []string {
	var warns []string
	if cfg == nil {
		return warns
	}
	verifies := cfg.WebhookVerificationEnvs()
	for name, w := range cfg.Webhooks {
		w = w.WithProviderDefaults() // as a delivery sees it
		if !w.Enabled {
			warns = append(warns, fmt.Sprintf("webhook %q: enabled:false — addressable but inert (every delivery 404s)", name))
			continue
		}
		if err := config.CheckWebhookMappingPaths(w.PayloadMapping); err != nil {
			warns = append(warns, fmt.Sprintf("webhook %q: %v — every delivery 400s bad_mapping", name, err))
		}
		if err := config.CheckWebhookMetadataKey(w); err != nil {
			warns = append(warns, fmt.Sprintf("webhook %q: %v — a run gets the receiver's value, not this one", name, err))
		}
		for k, envName := range w.UserCredentialsFromEnv {
			if config.IsInfraSecretEnv(envName) {
				warns = append(warns, fmt.Sprintf("webhook %q: user_credentials_from_env %q names %s, one of loomcycle's own secrets — its runs start without that credential", name, k, envName))
			} else if verifies[envName] {
				warns = append(warns, fmt.Sprintf("webhook %q: user_credentials_from_env %q names %s, which verifies a yaml webhook's (or a yaml team webhook's) deliveries — its runs start without that credential (store the value as a credential and use $cred: in user_credentials)", name, k, envName))
			}
		}
		kind := strings.ToLower(strings.TrimSpace(w.Auth.Kind))
		if w.Auth.Secret != "" && kind != "none" {
			// A stored credential, read on each delivery from the shared
			// tenant's credentials: nothing in the environment to check.
			continue
		}
		var envName string
		switch kind {
		case "", "hmac":
			envName = w.Auth.SigningSecretEnv
		case "bearer":
			envName = w.Auth.BearerTokenEnv
		case "none":
			continue // no verification secret needed (gated by allowUnauthenticated at request time)
		default:
			warns = append(warns, fmt.Sprintf("webhook %q: unknown auth.kind %q — every delivery 503s", name, w.Auth.Kind))
			continue
		}
		if envName == "" {
			warns = append(warns, fmt.Sprintf("webhook %q: auth.kind=%s but no secret env configured — every delivery 503s", name, kindOrHMAC(kind)))
			continue
		}
		if config.IsInfraSecretEnv(envName) {
			warns = append(warns, fmt.Sprintf("webhook %q: secret env %q is one of loomcycle's own secrets and cannot verify a webhook — every delivery 503s", name, envName))
			continue
		}
		if !allow[envName] && !config.ExpandEnvAllowed(envName) {
			warns = append(warns, fmt.Sprintf("webhook %q: secret env %q not allowlisted (add it to LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST or use a LOOMCYCLE_*-prefixed name) — every delivery 503s", name, envName))
			continue
		}
		if getenv(envName) == "" {
			warns = append(warns, fmt.Sprintf("webhook %q: secret env %q is allowlisted but unset/empty — every delivery 503s", name, envName))
		}
	}
	for name, a := range cfg.TeamWebhookAuths() {
		_, envName := a.SecretEnv()
		if config.IsInfraSecretEnv(envName) {
			warns = append(warns, fmt.Sprintf("team webhook %q: secret env %q is one of loomcycle's own secrets and cannot verify a webhook — the whole team is refused and not written (the version active now, if any, goes on)", name, envName))
		} else if err := config.CheckRuntimeWebhookVerifies(a); err != nil {
			warns = append(warns, fmt.Sprintf("team webhook %q: %v — every delivery 503s", name, err))
		} else if envName != "" && getenv(envName) == "" {
			warns = append(warns, fmt.Sprintf("team webhook %q: secret env %q is unset/empty — every delivery 503s", name, envName))
		}
	}
	return warns
}

func kindOrHMAC(kind string) string {
	if kind == "" {
		return "hmac"
	}
	return kind
}

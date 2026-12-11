package config

import (
	"sort"
	"strings"
)

// MinHandSetSecretLen is the length under which a hand-set bearer secret is
// reported at boot and by doctor (ruling R10 of the 2026-12-06 re-grade, A-7).
// A minted token is 64 hex characters (256 bits); a short secret an owner
// typed is the one guessable credential on a server others can reach. It is a
// warning, never a refusal: refusing would stop existing installs on upgrade.
const MinHandSetSecretLen = 32

// ShortAuthSecrets names each hand-set bearer secret shorter than
// MinHandSetSecretLen: LOOMCYCLE_AUTH_TOKEN, and each config principal as
// "principals.<name> (<token_env>)". Names only, never a value or a length.
// An inert principal (its token_env empty) has no secret and is not named.
func (c *Config) ShortAuthSecrets() []string {
	var out []string
	if s := c.Env.AuthToken; s != "" && len(s) < MinHandSetSecretLen {
		out = append(out, "LOOMCYCLE_AUTH_TOKEN")
	}
	var principals []string
	for _, dp := range c.ResolvedPrincipals {
		if dp.Secret == "" || len(dp.Secret) >= MinHandSetSecretLen {
			continue
		}
		name := strings.TrimPrefix(dp.Principal.TokenDefID, "cfg:")
		label := "principals." + name
		if env := c.Principals[name].TokenEnv; env != "" {
			label += " (" + env + ")"
		}
		principals = append(principals, label)
	}
	sort.Strings(principals)
	return append(out, principals...)
}

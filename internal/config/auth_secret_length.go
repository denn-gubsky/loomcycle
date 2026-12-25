package config

import (
	"fmt"
	"sort"
	"strings"
)

// MinHandSetSecretLen is the length under which a hand-set bearer secret is
// refused on a listener beyond loopback, and reported at boot and by doctor on
// any other.
// A minted token is 64 hex characters (256 bits); a short secret an owner
// typed is the one guessable credential on a server others can reach.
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

// ShortSecretRefusal returns the error that refuses this config, at boot and on
// a reload, for a hand-set bearer secret short enough to guess on a listener
// beyond loopback, or nil. The limit on wrong bearers slows one address, not
// many of them, so length is what protects such a secret.
// LOOMCYCLE_ALLOW_SHORT_SECRETS=1 lifts it. The message names the variables,
// never a value or a length.
func (c *Config) ShortSecretRefusal() error {
	short := c.ShortAuthSecrets()
	public := c.Env.NonLoopbackListeners()
	if len(short) == 0 || len(public) == 0 || c.Env.AllowShortSecrets {
		return nil
	}
	return fmt.Errorf("refusing to start on %s with a bearer secret shorter than %d characters: %s. "+
		"This address is reachable beyond this machine, and a short secret can be guessed. "+
		"Replace it with `openssl rand -hex 32` here and in every client that sends it, "+
		"bind to 127.0.0.1, or set LOOMCYCLE_ALLOW_SHORT_SECRETS=1 to start anyway",
		strings.Join(public, ", "), MinHandSetSecretLen, strings.Join(short, ", "))
}

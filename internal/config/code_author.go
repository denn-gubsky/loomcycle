package config

import (
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
)

// CodeAuthoring is LOOMCYCLE_CODEJS_AUTHORING, "" when it is not set. Load
// refused a value that does not parse; a Config built by hand with one reads
// as admin, the closed value.
func (c *Config) CodeAuthoring() codeauthor.Value {
	v, err := codeauthor.Parse(c.Env.CodeJSAuthoring)
	if err != nil {
		return codeauthor.Admin
	}
	return v
}

// CodeAuthorCount counts the principals the default of
// LOOMCYCLE_CODEJS_AUTHORING is decided on (RFC JF 4.4). stored is how many
// principals live stored tokens stand for, activeAdmins how many of those
// tokens hold substrate:admin.
//
// Unlike ConfiguredPrincipals it counts a declared principal whose secret did
// not resolve, and the legacy token while an admin token switched its login
// off: both are credentials the operator set up for somebody, and one env line
// away from working.
func (c *Config) CodeAuthorCount(stored, activeAdmins int) codeauthor.Count {
	n := max(len(c.Principals), len(c.ResolvedPrincipals))
	if strings.TrimSpace(c.Env.AuthToken) != "" {
		n++
	}
	if n == 0 && activeAdmins == 0 {
		n = 1 // open mode: whoever calls is the one principal
	}
	return codeauthor.Count{Principals: n + stored, Gate: len(c.ResolvedAuth.Gates) > 0}
}

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
)

// TestCodeAuthoring_DefaultFollowsThePrincipals is each row of RFC JF 4.4.
func TestCodeAuthoring_DefaultFollowsThePrincipals(t *testing.T) {
	legacy := Env{AuthToken: "x"}
	one := map[string]PrincipalDef{"ann": {}}
	gate := AuthPolicy{Gates: []AuthGate{{Name: "g"}}}
	for _, tc := range []struct {
		name           string
		cfg            Config
		stored, admins int
		want           codeauthor.Value
	}{
		{"open mode", Config{}, 0, 0, codeauthor.Member},
		{"open mode and a stored token", Config{}, 1, 0, codeauthor.Admin},
		{"legacy token alone", Config{Env: legacy}, 0, 0, codeauthor.Member},
		{"legacy token and a stored token", Config{Env: legacy}, 1, 0, codeauthor.Admin},
		{"legacy token an admin token switched off", Config{Env: legacy}, 1, 1, codeauthor.Admin},
		{"one stored admin token", Config{}, 1, 1, codeauthor.Member},
		{"two stored tokens", Config{}, 2, 1, codeauthor.Admin},
		{"one config principal, its secret not set", Config{Principals: one}, 0, 0, codeauthor.Member},
		{"legacy token and a config principal", Config{Env: legacy, Principals: one}, 0, 0, codeauthor.Admin},
		{"a sign-in gate", Config{Env: legacy, ResolvedAuth: gate}, 0, 0, codeauthor.Admin},
	} {
		if got := codeauthor.Decide(tc.cfg.CodeAuthoring(), tc.cfg.CodeAuthorCount(tc.stored, tc.admins)); got.Value != tc.want {
			t.Errorf("%s: %s (%s), want %s", tc.name, got.Value, got.Reason(), tc.want)
		}
	}
}

func TestCodeAuthoring_AnUnknownValueStopsTheLoad(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(p, []byte("agents: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(codeauthor.EnvVar, "members")
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), codeauthor.EnvVar) {
		t.Errorf("load with an unknown value: %v, want an error naming the setting", err)
	}
	t.Setenv(codeauthor.EnvVar, "tenant")
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.CodeAuthoring(); got != codeauthor.Tenant {
		t.Errorf("CodeAuthoring = %q, want tenant", got)
	}
}

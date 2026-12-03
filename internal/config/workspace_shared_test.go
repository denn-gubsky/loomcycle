package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadWorkspaceShared loads yaml with a clean auth environment plus env, and
// LOOMCYCLE_SECRET_KEY set so a multi-principal posture's audit requirement
// does not refuse first.
func loadWorkspaceShared(t *testing.T, yaml string, env map[string]string) (*Config, error) {
	t.Helper()
	for _, k := range []string{"LOOMCYCLE_AUTH_MODE", "LOOMCYCLE_ACL", "LOOMCYCLE_AUDIT_STORE", "LOOMCYCLE_AUTH_TOKEN",
		"LOOMCYCLE_ALICE_TOKEN", "LOOMCYCLE_BOB_TOKEN"} {
		t.Setenv(k, "")
	}
	t.Setenv("LOOMCYCLE_SECRET_KEY", "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=") // ggignore: a fixed test key ("0123456789abcdef…" in base64), not a secret
	for k, v := range env {
		t.Setenv(k, v)
	}
	path := filepath.Join(t.TempDir(), "loomcycle.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

var twoPrincipalTokens = map[string]string{"LOOMCYCLE_ALICE_TOKEN": "alice-secret-0123456789", "LOOMCYCLE_BOB_TOKEN": "bob-secret-0123456789"}

// workspace.mode local runs every agent's commands as the runtime's own
// user, who can read the runtime's keys and store. Where more than one
// principal can sign in, that hands one principal's reach to every other, so
// the load refuses it unless the operator says so with workspace.local_shared.
func TestWorkspaceLocal_RefusedWhenMoreThanOnePrincipalCanSignIn(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml string
		env  map[string]string
		want string
	}{
		"two principals":                   {yaml: twoPrincipals, env: twoPrincipalTokens, want: "more than one principal"},
		"a principal and the legacy token": {yaml: onePrincipal, env: map[string]string{"LOOMCYCLE_ALICE_TOKEN": "alice-secret-0123456789", "LOOMCYCLE_AUTH_TOKEN": "legacy-secret-0123456789"}, want: "more than one principal"},
		"a sign-in gate":                   {yaml: "auth:\n  gates:\n    paste: { kind: token }\n", want: "a sign-in gate is configured"},
	} {
		for _, mode := range []string{"local", "local+remote"} {
			ws := "workspace:\n  mode: " + mode + "\n"
			if mode == "local+remote" {
				ws = "worker_endpoint:\n  listen: 127.0.0.1:7788\n  insecure: true\n" + ws
			}
			_, err := loadWorkspaceShared(t, tc.yaml+ws, tc.env)
			if err == nil || !strings.Contains(err.Error(), "workspace.local_shared") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s, mode %s: err = %v, want a refusal naming workspace.local_shared and %q", name, mode, err, tc.want)
			}
			if _, err := loadWorkspaceShared(t, tc.yaml+ws+"  local_shared: true\n", tc.env); err != nil {
				t.Errorf("%s, mode %s, with local_shared: %v", name, mode, err)
			}
		}
	}
}

// A single operator keeps local mode with no opt-in: open mode, the legacy
// token alone, or one config principal.
func TestWorkspaceLocal_SingleOperatorLoads(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml string
		env  map[string]string
	}{
		"open mode":     {},
		"legacy token":  {env: map[string]string{"LOOMCYCLE_AUTH_TOKEN": "legacy-secret-0123456789"}},
		"one principal": {yaml: onePrincipal, env: map[string]string{"LOOMCYCLE_ALICE_TOKEN": "alice-secret-0123456789"}},
	} {
		if _, err := loadWorkspaceShared(t, tc.yaml+"workspace:\n  mode: local\n", tc.env); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// local_shared on a mode that starts no local worker does nothing, so it is
// refused like a workspace.local block there.
func TestWorkspaceLocalShared_RefusedWithoutALocalWorker(t *testing.T) {
	_, err := loadWorkspaceShared(t, "workspace:\n  mode: off\n  local_shared: true\n", nil)
	if err == nil || !strings.Contains(err.Error(), "local_shared") {
		t.Errorf("err = %v, want a refusal naming local_shared", err)
	}
}

// The boot counts the live operator tokens in the store, which config load
// cannot see: one stored token beside the legacy token is two principals.
func TestCheckWorkspaceLocalShared_CountsStoredPrincipals(t *testing.T) {
	cfg, err := loadWorkspaceShared(t, "workspace:\n  mode: local\n", map[string]string{"LOOMCYCLE_AUTH_TOKEN": "legacy-secret-0123456789"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.CheckWorkspaceLocalShared(0); err != nil {
		t.Errorf("no stored token: %v", err)
	}
	if err := cfg.CheckWorkspaceLocalShared(1); err == nil || !strings.Contains(err.Error(), "more than one principal") {
		t.Errorf("one stored token: err = %v, want the refusal", err)
	}
	cfg.Workspace.LocalShared = true
	if err := cfg.CheckWorkspaceLocalShared(1); err != nil {
		t.Errorf("one stored token, local_shared: %v", err)
	}
}

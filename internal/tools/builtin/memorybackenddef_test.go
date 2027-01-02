package builtin

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// memoryBackendDefFixture builds a MemoryBackendDef tool over in-memory
// SQLite + a stub Config with one yaml template. The template carries a
// populated `config` block so the fork/bootstrap tests can assert the whole
// definition round-trips, not just `kind`. RFC I MR-3a / mirrors
// webhookDefFixture.
func memoryBackendDefFixture(t *testing.T) (*MemoryBackendDef, context.Context, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	cfg := &config.Config{
		// The hosts these tests author remote peers at; a runtime-authored
		// remote peer is refused at any other host.
		Env: config.Env{HTTPHostAllowlist: remotePeerTestHosts},
		MemoryBackends: map[string]config.MemoryBackend{
			"primary": {
				Kind: "inprocess",
				Config: config.MemoryBackendConfig{
					BaseURL:   "https://backend.example.com",
					APIKeyEnv: "LOOMCYCLE_BACKEND_KEY",
				},
			},
		},
	}
	tool := &MemoryBackendDef{
		Store:               s,
		Cfg:                 cfg,
		MaxDefinitionBytes:  131072,
		MaxDescriptionBytes: 8192,
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "memory-orchestrator")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test"})
	// Off a run, as the operator: whom the promote guard lets through is
	// def_guard_trigger_families_test.go's subject.
	ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane)
	ctx = tools.WithMemoryBackendDefPolicy(ctx, tools.MemoryBackendDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: "memory-orchestrator",
	})
	return tool, ctx, func() { _ = s.Close() }
}

func TestMemoryBackendDefTool_CreateRefusesABackendThatCannotServe(t *testing.T) {
	tool, ctx, cleanup := memoryBackendDefFixture(t)
	defer cleanup()
	wantCreatesRefused(t, tool, ctx, []badOverlay{
		// The refusal lists the kinds there are. mem9 was one until the
		// external backend was removed; a definition an older build stored
		// with it still resolves, to the in-process backend
		// (TestMemoryBackend_Mem9KindDegradesGracefully).
		{"removed kind", `{"kind":"mem9","config":{"base_url":"https://m.example.com","api_key_env":"LOOMCYCLE_M_KEY"}}`, `unknown kind "mem9" (must be one of: inprocess, remote)`},
		{"unknown kind", `{"kind":"redis"}`, "unknown kind"},
		{"remote without base_url", `{"kind":"remote","config":{"api_key_env":"LOOMCYCLE_PEER_KEY"}}`, "base_url is required"},
		{"remote with tenancy by key prefix", `{"kind":"remote","config":{"base_url":"https://peer.example:8787"},"tenancy_strategy":{"kind":"shared_key_with_prefix","prefix_pattern":"t-{tenant_id}-"}}`, "shared_key_with_prefix"},
		{"tenancy pattern names no tenant", `{"kind":"inprocess","tenancy_strategy":{"kind":"key_per_tenant","env_pattern":"LOOMCYCLE_KEY_STATIC"}}`, "{tenant_id}"},
		// Checked for every kind: inprocess dials nothing, but the stored
		// shape must not hold a file:// URL for a later kind to act on.
		{"base_url is not http", `{"kind":"inprocess","config":{"base_url":"file:///etc/passwd"}}`, "base_url"},
		{"unknown fallback", `{"kind":"inprocess","fallback_on_error":"remote"}`, "fallback_on_error"},
	})
}

// RFC CD Part B: a remote peer is an authorable kind. Its api_key_env is an
// admin's to name.
func TestMemoryBackendDefTool_CreateRemote(t *testing.T) {
	tool, ctx, cleanup := memoryBackendDefFixture(t)
	defer cleanup()
	out := mustDef(t, tool, asAdmin(ctx), createInput("peerb", `{"kind":"remote","config":{"base_url":"https://peer.example:8787","api_key_env":"LOOMCYCLE_PEER_KEY"},"fallback_on_error":"inprocess"}`))
	if got := atPath(out["definition"], "kind"); got != "remote" {
		t.Errorf("kind = %v, want remote", got)
	}
}

// The value of api_key_env is sent to the base_url the same author supplies,
// so naming LOOMCYCLE_AUTH_TOKEN there would hand over the operator's bearer
// in one request. The name is judged when the definition is written, for
// every kind: an unsafe one is never stored.
func TestRemotePeerDefs_RefuseAnUnsafeAPIKeyEnv(t *testing.T) {
	memory, memoryCtx, memoryDone := memoryBackendDefFixture(t)
	defer memoryDone()
	source, sourceCtx, sourceDone := documentSourceDefFixture(t)
	defer sourceDone()
	for _, tc := range []struct {
		env    string
		refuse bool
		why    string
	}{
		{"LOOMCYCLE_AUTH_TOKEN", true, "the operator's bearer: its prefix is allowed, the infra-secret list denies it"},
		{"LOOMCYCLE_PG_DSN", true, "the runtime's own database credential"},
		{"AWS_SECRET_ACCESS_KEY", true, "not on the allowlist"},
		{"PATH", true, "not on the allowlist"},
		{"LOOMCYCLE_MEMORY_KEY", false, "the intended shape"},
		{"BRAVE_API_KEY", false, "a third-party name on the allowlist"},
	} {
		t.Run(tc.env, func(t *testing.T) {
			// As an admin, the one author who may name api_key_env at all.
			for kind, res := range map[string]tools.Result{
				"MemoryBackendDef":  execDef(t, memory, asAdmin(memoryCtx), createInput("m", `{"kind":"inprocess","config":{"api_key_env":"`+tc.env+`"}}`)),
				"DocumentSourceDef": execDef(t, source, asAdmin(sourceCtx), createInput("d", `{"config":{"base_url":"https://p.example.com","api_key_env":"`+tc.env+`"}}`)),
			} {
				if tc.refuse {
					wantRefused(t, res, kind+" ("+tc.why+")", "api_key_env")
				} else if res.IsError {
					t.Errorf("%s refused it (%s): %s", kind, tc.why, res.Text)
				}
			}
		})
	}
}

package builtin

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// documentSourceDefFixture builds a DocumentSourceDef tool over in-memory
// SQLite + a stub Config with one yaml template. The template carries a
// populated `config` block (with a valid base_url — required for a document
// source) so the fork/bootstrap tests can assert the whole definition
// round-trips. RFC CE / mirrors memoryBackendDefFixture.
func documentSourceDefFixture(t *testing.T) (*DocumentSourceDef, context.Context, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	cfg := &config.Config{
		// The hosts these tests author sources at; a runtime-authored source
		// is refused at any other host.
		Env: config.Env{HTTPHostAllowlist: remotePeerTestHosts},
		DocumentSources: map[string]config.DocumentSource{
			"primary": {
				Config: config.DocumentSourceConfig{
					BaseURL:   "https://docs.example.com",
					APIKeyEnv: "LOOMCYCLE_DOCS_KEY",
				},
			},
		},
	}
	tool := &DocumentSourceDef{
		Store:               s,
		Cfg:                 cfg,
		MaxDefinitionBytes:  131072,
		MaxDescriptionBytes: 8192,
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "document-orchestrator")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test"})
	// Off a run, as the operator: whom the promote guard lets through is
	// def_guard_trigger_families_test.go's subject.
	ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane)
	ctx = tools.WithDocumentSourceDefPolicy(ctx, tools.DocumentSourceDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: "document-orchestrator",
	})
	return tool, ctx, func() { _ = s.Close() }
}

func TestDocumentSourceDefTool_CreateRefusesASourceThatCannotBeRead(t *testing.T) {
	tool, ctx, cleanup := documentSourceDefFixture(t)
	defer cleanup()
	wantCreatesRefused(t, tool, ctx, []badOverlay{
		{"no base_url", `{"config":{"api_version":"v1"}}`, "base_url is required"},
		{"base_url is not http", `{"config":{"base_url":"file:///etc/passwd"}}`, "base_url"},
		// Valid for a MemoryBackend only: the document proxy has no key prefix.
		{"tenancy by key prefix", `{"config":{"base_url":"https://p.example.com"},"tenancy_strategy":{"kind":"shared_key_with_prefix"}}`, "key_per_tenant"},
		{"tenancy pattern names no tenant", `{"config":{"base_url":"https://p.example.com"},"tenancy_strategy":{"kind":"key_per_tenant","env_pattern":"LOOMCYCLE_KEY_STATIC"}}`, "{tenant_id}"},
	})
}

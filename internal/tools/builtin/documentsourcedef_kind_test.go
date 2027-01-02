package builtin

import (
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IC: a document source declares its kind: a peer loomcycle, a git
// repository, a Skybits doc or a Google Doc. What a kind cannot hold is
// refused when the source is authored, so a tenant never holds a source no
// sync can serve.
func TestDocumentSourceDef_EachKindTakesOnlyItsOwnFields(t *testing.T) {
	tool, op, cleanup := documentSourceDefFixture(t)
	defer cleanup()
	run := tools.WithCallerTier(op, tools.TierRun)

	wantCreatesRefused(t, tool, run, []badOverlay{
		{"unknown kind", `{"kind":"ftp","config":{"base_url":"https://local.example.com"}}`, "must be loomcycle"},
		{"peer with a default branch", `{"kind":"loomcycle","config":{"base_url":"https://local.example.com","allow_default_branch":true}}`, "for a git source"},
		{"peer with an MCP server", `{"kind":"loomcycle","config":{"base_url":"https://local.example.com","mcp_server":"remote"}}`, "for a skybits or google_docs source"},
		{"git over http", `{"kind":"git","config":{"base_url":"http://git.example.org/acme/docs.git"}}`, "https URL"},
		{"git without a path", `{"kind":"git","config":{"base_url":"https://git.example.org"}}`, "https URL"},
		{"git with a credential from the environment", `{"kind":"git","config":{"base_url":"https://git.example.org/acme/docs.git","api_key_env":"LOOMCYCLE_DOCS_KEY"}}`, "$cred:<name>"},
		{"git with tenancy", `{"kind":"git","config":{"base_url":"https://git.example.org/acme/docs.git"},"tenancy_strategy":{"kind":"key_per_tenant"}}`, "tenancy_strategy is not used"},
	})
	// Skybits and Google Docs sync through a mounted MCP server. Such a source
	// dials nothing and sends nothing itself.
	for _, kind := range []string{"skybits", "google_docs"} {
		with := func(config string) string { return `{"kind":"` + kind + `","config":{` + config + `}}` }
		wantCreatesRefused(t, tool, run, []badOverlay{
			{kind + " without a server", with(``), "config.mcp_server"},
			{kind + " with a base_url", with(`"mcp_server":"remote","base_url":"https://local.example.com"`), "config.base_url is not used"},
			{kind + " with a credential", with(`"mcp_server":"remote","api_key_env":"$cred:sb"`), "config.api_key_env is not used"},
			{kind + " with a malformed server name", with(`"mcp_server":"a__b"`), "config.mcp_server"},
		})
	}

	for _, ok := range []struct{ overlay, path, want string }{
		{`{"kind":"loomcycle","config":{"base_url":"https://local.example.com"}}`, "kind", "loomcycle"},
		// The git host lists judge the host at each sync, so one the HTTP
		// peer allowlist does not name is taken here.
		{`{"kind":"git","config":{"base_url":"https://git.unlisted.example.org/acme/docs.git","api_key_env":"$cred:forge"}}`, "config.api_key_env", "$cred:forge"},
		{`{"kind":"skybits","config":{"mcp_server":"remote"}}`, "config.mcp_server", "remote"},
		{`{"kind":"google_docs","config":{"mcp_server":"remote"}}`, "config.mcp_server", "remote"},
	} {
		if got := atPath(mustDef(t, tool, run, createInput("src", ok.overlay))["definition"], ok.path); got != ok.want {
			t.Errorf("%s stored %s = %v, want %s", ok.overlay, ok.path, got, ok.want)
		}
	}
}

// RFC IC Q3: only the operator may let a source's bindings push to the
// repository's default branch.
func TestDocumentSourceDef_OnlyTheOperatorPlaneAllowsTheDefaultBranch(t *testing.T) {
	tool, op, cleanup := documentSourceDefFixture(t)
	defer cleanup()
	create := createInput("repo-main", `{"kind":"git","config":{"base_url":"https://git.example.org/acme/docs.git","allow_default_branch":true}}`)
	wantRefused(t, execDef(t, tool, tools.WithCallerTier(op, tools.TierRun), create), "a run", "allow_default_branch")
	mustDef(t, tool, op, create)
}

// The new field crosses every mirror of a document source: the yaml shape, the
// persisted definition and the substrate read. Pairwise, so a missing edge is
// found where it is.
func TestDocumentSource_AllowDefaultBranchSurvivesEveryMirror(t *testing.T) {
	static := config.DocumentSource{Kind: config.DocumentSourceKindGit, Config: config.DocumentSourceConfig{
		BaseURL: "https://git.example.org/acme/docs.git", APIKeyEnv: "$cred:forge", AllowDefaultBranch: true}}
	merged := staticToMergedDocumentSourceDef(static)
	if !merged.Config.AllowDefaultBranch || !merged.toConfig().Config.AllowDefaultBranch {
		t.Errorf("config -> merged -> config lost allow_default_branch: %+v", merged)
	}
	raw, _ := json.Marshal(merged)
	var sub lookup.SubstrateDocumentSourceDef
	if err := json.Unmarshal(raw, &sub); err != nil {
		t.Fatal(err)
	}
	if got := sub.ToConfigDef(); got != static {
		t.Errorf("merged -> substrate -> config = %+v, want %+v", got, static)
	}
	var over mergedDocumentSourceDef
	over.applyOverlay(merged)
	if !over.Config.AllowDefaultBranch {
		t.Error("an overlay setting allow_default_branch was not applied")
	}
}

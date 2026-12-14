package builtin

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IC 3.1: a document source declares its kind. A peer loomcycle, a git
// repository and a Skybits doc are built; google_docs, reserved for a later
// phase, is refused when the source is authored, so a tenant never holds a
// source no sync can serve.
func TestDocumentSourceDef_KindNotBuiltYetIsRefused(t *testing.T) {
	tool, run, cleanup := documentSourceDefFixture(t)
	defer cleanup()
	exec := func(body string) (bool, string) {
		t.Helper()
		res, err := tool.Execute(run, json.RawMessage(body))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		return !res.IsError, res.Text
	}
	for _, kind := range []string{"google_docs"} {
		ok, text := exec(`{"op":"create","name":"src-` + kind + `","overlay":{"kind":"` + kind + `","config":{"base_url":"https://local.example.com"}}}`)
		if ok || !strings.Contains(text, "not built yet") {
			t.Errorf("kind %s was accepted or refused without saying it is not built: ok=%v %s", kind, ok, text)
		}
	}
	ok, text := exec(`{"op":"create","name":"peer","overlay":{"kind":"loomcycle","config":{"base_url":"https://local.example.com"}}}`)
	if !ok {
		t.Fatalf("kind loomcycle was refused: %s", text)
	}
	def, _ := json.Marshal(decodeResult(t, text)["definition"])
	if !strings.Contains(string(def), `"kind":"loomcycle"`) {
		t.Errorf("definition = %s, want kind loomcycle kept", def)
	}
}

// RFC IC 3.5: a git source is a repository's https URL with a $cred: or
// $ghapp: credential. Its host is the git host lists' to allow at each sync, so
// a host the HTTP peer allowlist does not name is taken; what a git source
// cannot hold is refused when it is authored.
func TestDocumentSourceDef_GitKindTakesARepositoryAndAGitCredential(t *testing.T) {
	tool, run, cleanup := documentSourceDefFixture(t)
	defer cleanup()
	exec := func(body string) (bool, string) {
		t.Helper()
		res, err := tool.Execute(run, json.RawMessage(body))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		return !res.IsError, res.Text
	}
	ok, text := exec(`{"op":"create","name":"repo","overlay":{"kind":"git","config":{"base_url":"https://git.unlisted.example.org/acme/docs.git","api_key_env":"$cred:forge"}}}`)
	if !ok {
		t.Fatalf("a git source was refused: %s", text)
	}
	for name, overlay := range map[string]string{
		"http":         `{"kind":"git","config":{"base_url":"http://git.example.org/acme/docs.git"}}`,
		"no path":      `{"kind":"git","config":{"base_url":"https://git.example.org"}}`,
		"env var cred": `{"kind":"git","config":{"base_url":"https://git.example.org/acme/docs.git","api_key_env":"LOOMCYCLE_DOCS_KEY"}}`,
		"tenancy":      `{"kind":"git","config":{"base_url":"https://git.example.org/acme/docs.git"},"tenancy_strategy":{"kind":"key_per_tenant"}}`,
		"peer default": `{"kind":"loomcycle","config":{"base_url":"https://local.example.com","allow_default_branch":true}}`,
	} {
		if ok, text := exec(`{"op":"create","name":"bad","overlay":` + overlay + `}`); ok {
			t.Errorf("%s: accepted: %s", name, text)
		}
	}
	// Q3: only the operator may let a source's bindings push to the default
	// branch. A run may not.
	ok, text = exec(`{"op":"create","name":"repo-main","overlay":{"kind":"git","config":{"base_url":"https://git.example.org/acme/docs.git","allow_default_branch":true}}}`)
	if ok || !strings.Contains(text, "allow_default_branch") {
		t.Errorf("a run declared allow_default_branch: ok=%v %s", ok, text)
	}
	op := tools.WithCallerTier(run, tools.TierOperatorPlane)
	res, err := tool.Execute(op, json.RawMessage(`{"op":"create","name":"repo-main","overlay":{"kind":"git","config":{"base_url":"https://git.example.org/acme/docs.git","allow_default_branch":true}}}`))
	if err != nil || res.IsError {
		t.Fatalf("the operator plane could not declare allow_default_branch: %v %s", err, res.Text)
	}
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

// RFC IC 3.6: a skybits source names the mounted MCP server it syncs through.
// It dials nothing and sends nothing itself, so a base_url or a credential on
// it is refused, and mcp_server is refused on any other kind.
func TestDocumentSourceDef_SkybitsKindNamesAnMCPServerOnly(t *testing.T) {
	tool, run, cleanup := documentSourceDefFixture(t)
	defer cleanup()
	exec := func(body string) (bool, string) {
		t.Helper()
		res, err := tool.Execute(run, json.RawMessage(body))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		return !res.IsError, res.Text
	}
	ok, text := exec(`{"op":"create","name":"sb","overlay":{"kind":"skybits","config":{"mcp_server":"skybits"}}}`)
	if !ok {
		t.Fatalf("a skybits source was refused: %s", text)
	}
	def, _ := json.Marshal(decodeResult(t, text)["definition"])
	if !strings.Contains(string(def), `"mcp_server":"skybits"`) {
		t.Fatalf("definition = %s, want mcp_server kept", def)
	}
	for name, overlay := range map[string]string{
		"no server":   `{"kind":"skybits"}`,
		"a base_url":  `{"kind":"skybits","config":{"mcp_server":"skybits","base_url":"https://local.example.com"}}`,
		"credential":  `{"kind":"skybits","config":{"mcp_server":"skybits","api_key_env":"$cred:sb"}}`,
		"on a peer":   `{"kind":"loomcycle","config":{"base_url":"https://local.example.com","mcp_server":"skybits"}}`,
		"server name": `{"kind":"skybits","config":{"mcp_server":"a__b"}}`,
	} {
		if ok, text := exec(`{"op":"create","name":"bad-sb","overlay":` + overlay + `}`); ok {
			t.Errorf("%s: accepted: %s", name, text)
		}
	}
}

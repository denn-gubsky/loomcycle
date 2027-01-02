package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const statementMethodsCodeJSHead = `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
agents:
  linker:
    provider: code-js
    code: "function run(){ return {final_text: 'ok'}; }"
    tools: [Document]
`

const statementMethodsModelHead = `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
agents:
  writer:
    model: claude-sonnet-4-6
    tools: [Document]
`

// A code-js agent's statement_methods reach its definition as declared.
func TestLoad_StatementMethodsReachACodeJSAgent(t *testing.T) {
	for _, tc := range []struct{ name, field, want string }{
		{"absent", "", ""},
		{"empty", "    statement_methods: []\n", ""},
		{"rule", "    statement_methods: [rule]\n", "rule"},
		{"both", "    statement_methods: [rule, extractor]\n", "rule,extractor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := mustLoadYAML(t, statementMethodsCodeJSHead+tc.field)
			if got := strings.Join(cfg.Agents["linker"].StatementMethods, ","); got != tc.want {
				t.Errorf("StatementMethods = %q, want %q", got, tc.want)
			}
		})
	}
}

// A model-driven agent may not hold the grant: a rule: stamp claims code made
// the relation, and a model is not code. Refused at load, naming the agent.
func TestLoad_RefusesStatementMethodsOnAModelAgent(t *testing.T) {
	refuseYAML(t, statementMethodsModelHead+"    statement_methods: [rule]\n", `"writer"`, "statement_methods", "code-js")
	// An empty list grants nothing, so it is no claim.
	mustLoadYAML(t, statementMethodsModelHead+"    statement_methods: []\n")
}

// An MD-declared code-js agent carries the grant too, and an MD model agent is
// held to the same rule as yaml.
func TestLoad_StatementMethodsFromAgentMarkdown(t *testing.T) {
	tmp := t.TempDir()
	agentsDir := filepath.Join(tmp, "agents")
	if err := os.Mkdir(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeAgentMD(t, agentsDir, "linker", "---\nname: linker\nprovider: code-js\ncode: \"function run(){ return {final_text: 'x'}; }\"\nstatement_methods: [rule]\n---\n")
	yamlPath := filepath.Join(tmp, "c.yaml")
	if err := os.WriteFile(yamlPath, []byte("defaults: { provider: anthropic, model: claude-sonnet-4-6 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOMCYCLE_AGENTS_ROOT", agentsDir)
	cfg, err := Load(yamlPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Agents["linker"].StatementMethods, ","); got != "rule" {
		t.Errorf("MD StatementMethods = %q, want rule", got)
	}
	writeAgentMD(t, agentsDir, "writer", "---\nname: writer\nmodel: claude-sonnet-4-6\nstatement_methods: [rule]\n---\nbody\n")
	_, err = Load(yamlPath)
	wantError(t, err, `"writer"`, "statement_methods", "code-js")
}

func TestValidateStatementMethods_RefusesUnknownRepeatedAndCodeOnlyMethods(t *testing.T) {
	const codeOnly = "is honoured only for provider: code-js"
	for _, tc := range []struct {
		provider string
		in       []string
		want     string // "" = accepted
	}{
		{"code-js", nil, ""},
		{"code-js", []string{}, ""},
		{"code-js", []string{"rule"}, ""},
		{"code-js", []string{"extractor", "rule"}, ""},
		{"code-js", []string{"rule", "extractor", "judge"}, ""},
		{"code-js", []string{"judge", "judge"}, `statement_methods[1]: "judge" is listed twice`},
		{"code-js", []string{"manual"}, `statement_methods[0]: unknown method "manual"`},
		{"code-js", []string{"Rule"}, `unknown method "Rule"`},
		{"anthropic", []string{"rule"}, codeOnly},
		{"anthropic", []string{"judge"}, codeOnly},
		{"", []string{"extractor"}, codeOnly},
		{"anthropic", nil, ""},
		// link and remember stamp no method and claim no code: any agent may hold them.
		{"anthropic", []string{"link"}, ""},
		{"anthropic", []string{"remember", "link"}, ""},
		{"code-js", []string{"rule", "link", "remember"}, ""},
		{"anthropic", []string{"link", "rule"}, codeOnly},
		{"anthropic", []string{"link", "link"}, `statement_methods[1]: "link" is listed twice`},
		// annotate writes what every reader is shown about a document: code-js only.
		{"code-js", []string{"annotate", "rule"}, ""},
		{"anthropic", []string{"annotate"}, codeOnly},
		// ontology (RFC GQ P6.2) lets a run read every scope's ontology signals and
		// hold the ontologist lease: code-js only.
		{"code-js", []string{"ontology", "annotate"}, ""},
		{"anthropic", []string{"ontology"}, codeOnly},
		{"", []string{"ontology"}, codeOnly},
		{"anthropic", []string{"link", "ontology"}, codeOnly},
	} {
		checkRefusal(t, ValidateStatementMethods(tc.provider, tc.in), tc.want)
	}
	if !StatementMethodKnown("ontology") || !StatementMethodCodeOnly("ontology") || StatementMethodCodeOnly("link") {
		t.Error("ontology must be known and code-only, link not code-only")
	}
}

package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// appAgentYAML is an agent holding the tools an app grant names, with the
// scopes it may narrow, and a workspace it opens.
const appAgentYAML = `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
worker_endpoint: { listen: 127.0.0.1:7788 }
workspace: { mode: remote, app: { enabled: true } }
agents:
  builder:
    model: claude-sonnet-4-6
    tools: [Workspace, Document, Path, Memory, File, Decision]
    memory_scopes: [user, tenant]
    sql_scopes: [user, tenant]
    workspace:
      ops: [read, write, exec]
      open: true
`

// RFC IO §5: workspace.app reaches the agent from yaml and JSON as written,
// and an unknown key in it or its budget is refused on both.
func TestAgentWorkspaceApp_ReadFromYAMLAndJSON(t *testing.T) {
	cfg, err := loadYAMLString(t, appAgentYAML+`      app:
        tools:
          Document: [get_document, search]
          Calc: [call]
        scopes: [user]
        rate_per_s: 10
        shared: true
`)
	if err != nil {
		t.Fatal(err)
	}
	want := &AgentWorkspaceApp{Tools: map[string][]string{"Document": {"get_document", "search"}, "Calc": {"call"}}, Scopes: []string{"user"}, RatePerS: 10, Shared: true}
	if got := cfg.Agents["builder"].Workspace.App; !reflect.DeepEqual(got, want) {
		t.Errorf("yaml: app = %+v, want %+v", got, want)
	}
	var w AgentWorkspace
	if err := json.Unmarshal([]byte(`{"open":true,"app":{"tools":{"Path":["ls"]},"scopes":["user"],"model_budget":{"tokens":5,"usd":1.5},"shared":true}}`), &w); err != nil {
		t.Fatal(err)
	}
	if want := (&AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"user"}, ModelBudget: &AppModelBudget{Tokens: 5, USD: 1.5}, Shared: true}); !reflect.DeepEqual(w.App, want) {
		t.Errorf("json: app = %+v, want %+v", w.App, want)
	}

	for _, bad := range []string{
		`{"open":true,"app":{"tools":{"Path":["ls"]},"everything":true}}`,
		`{"open":true,"app":{"tools":{"Path":["ls"]},"model_budget":{"tokens":5,"eur":1}}}`,
	} {
		if err := json.Unmarshal([]byte(bad), &w); err == nil {
			t.Errorf("json %s: an unknown key was accepted", bad)
		}
	}
	for _, bad := range []string{"        everything: true\n", "        model_budget: {tokens: 5, eur: 1}\n"} {
		_, err := loadYAMLString(t, appAgentYAML+"      app:\n        tools: {Path: [ls]}\n"+bad)
		if err == nil || !strings.Contains(err.Error(), "unknown key") {
			t.Errorf("yaml %q: err = %v, want an unknown key refusal", bad, err)
		}
	}
}

func TestAgentWorkspaceApp_CloneCopiesEverything(t *testing.T) {
	w := &AgentWorkspace{Open: true, App: &AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"user"}, ModelBudget: &AppModelBudget{Tokens: 5}}}
	c := w.Clone()
	c.App.Tools["Path"][0] = "rm"
	c.App.Tools["Document"] = []string{"search"}
	c.App.Scopes[0] = "tenant"
	c.App.ModelBudget.Tokens = 9
	if w.App.Tools["Path"][0] != "ls" || len(w.App.Tools) != 1 || w.App.Scopes[0] != "user" || w.App.ModelBudget.Tokens != 5 {
		t.Errorf("Clone aliased the app grant: %+v", w.App)
	}
}

// RFC IO §5: the shape of the grant is checked wherever a definition is
// written, each refusal named.
func TestAppGrant_WildcardOrMissingOpIsRefusedAtLoad(t *testing.T) {
	app := func(a AgentWorkspaceApp) *AgentWorkspace { return &AgentWorkspace{Open: true, App: &a} }
	for _, tc := range []struct {
		app  AgentWorkspaceApp
		want string
	}{
		{AgentWorkspaceApp{}, "workspace.app.tools: name at least one tool"},
		{AgentWorkspaceApp{Tools: map[string][]string{"Document": {"*"}}}, "app_op_wildcard"},
		{AgentWorkspaceApp{Tools: map[string][]string{"Document": {"get_*"}}}, "app_op_wildcard"},
		{AgentWorkspaceApp{Tools: map[string][]string{"*": {"call"}}}, "app_op_wildcard"},
		{AgentWorkspaceApp{Tools: map[string][]string{"Document": {}}}, "workspace.app.tools.Document: name at least one op"},
		{AgentWorkspaceApp{Tools: map[string][]string{"Document": {"frobnicate"}}}, "app_op_unknown"},
		{AgentWorkspaceApp{Tools: map[string][]string{"Document": {"search", "search"}}}, `"search" is listed twice`},
		{AgentWorkspaceApp{Tools: map[string][]string{"Document": {"sync"}}}, "app_op_forbidden"},
		{AgentWorkspaceApp{Tools: map[string][]string{"Agent": {"spawn"}}}, "app_op_forbidden"},
		{AgentWorkspaceApp{Tools: map[string][]string{"Write": {"call"}}}, "app_tool_unsupported"},
		{AgentWorkspaceApp{Tools: map[string][]string{"mcp__s__t": {"call"}}}, "app_tool_unsupported"},
		{AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"global"}}, `workspace.app.scopes[0]: "global"`},
		{AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"user", "user"}}, `workspace.app.scopes[1]: "user" is listed twice`},
		{AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, RatePerS: -1}, "workspace.app.rate_per_s"},
		{AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, RatePerS: MaxAppRatePerS + 1}, "workspace.app.rate_per_s"},
		{AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, ModelBudget: &AppModelBudget{}}, "workspace.app.model_budget.tokens"},
		{AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, ModelBudget: &AppModelBudget{Tokens: 5, USD: -1}}, "workspace.app.model_budget.usd"},
	} {
		err := ValidateAgentWorkspace(app(tc.app))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: err = %v, want %q", tc.app, err, tc.want)
		}
	}
	ok := AgentWorkspaceApp{Tools: map[string][]string{"Document": {"get_document", "update_chunk"}, "Memory": {"sql_query", "define"}, "Calc": {"call"}},
		Scopes: []string{"user", "tenant"}, RatePerS: 50}
	if err := ValidateAgentWorkspace(app(ok)); err != nil {
		t.Errorf("a well-formed grant was refused: %v", err)
	}
}

// RFC IO §5.1: a grant naming a model call needs a model_budget.
func TestAppGrant_ModelOpWithoutBudgetIsRefused(t *testing.T) {
	for _, tools := range []map[string][]string{
		{"Decision": {"call"}},
		{"Llm": {"chat"}},
		{"File": {"extract:ocr"}},
		{"File": {"transcribe"}},
		{"Memory": {"add:infer"}},
		{"Document": {"classify"}},
	} {
		w := &AgentWorkspace{Open: true, App: &AgentWorkspaceApp{Tools: tools}}
		if err := ValidateAgentWorkspace(w); err == nil || !strings.Contains(err.Error(), "app_budget_required") {
			t.Errorf("%v: err = %v, want app_budget_required", tools, err)
		}
		w.App.ModelBudget = &AppModelBudget{Tokens: 1000}
		if err := ValidateAgentWorkspace(w); err != nil {
			t.Errorf("%v with a budget: %v", tools, err)
		}
	}
}

// RFC IO §5: a tool the agent does not hold is refused, never dropped.
// Calc is every agent's by default, so naming it needs no tools entry;
// removing it does. Llm is no tool, so it needs none either.
func TestAppGrant_ToolNotGrantedToTheAgentIsRefusedAtLoad(t *testing.T) {
	c := &Config{}
	scopes := []string{"user"}
	check := func(agentTools []string, app map[string][]string) error {
		w := &AgentWorkspace{Open: true, App: &AgentWorkspaceApp{Tools: app, Scopes: scopes, ModelBudget: &AppModelBudget{Tokens: 10}}}
		return c.CheckAgentWorkspaceApp(w, agentTools, scopes, scopes)
	}
	if err := check([]string{"Workspace", "Path"}, map[string][]string{"Document": {"search"}}); err == nil || !strings.Contains(err.Error(), "app_tool_not_granted") {
		t.Errorf("err = %v, want app_tool_not_granted", err)
	}
	if err := check([]string{"Workspace", "Path"}, map[string][]string{"Calc": {"call"}, "Path": {"ls"}, "Llm": {"chat"}}); err != nil {
		t.Errorf("Calc (a default), Path (held) and Llm (no tool): %v", err)
	}
	if err := check([]string{"Workspace", "Path", "-Calc"}, map[string][]string{"Calc": {"call"}}); err == nil || !strings.Contains(err.Error(), "app_tool_not_granted") {
		t.Errorf("a removed default: err = %v, want app_tool_not_granted", err)
	}
	if err := c.CheckAgentWorkspaceApp(&AgentWorkspace{Open: true}, nil, nil, nil); err != nil {
		t.Errorf("no app block: %v", err)
	}
}

// RFC IO §5: scopes only narrow the agent's memory_scopes and sql_scopes; a
// scope missing from either is refused. Unset lists stand for their
// defaults (memory user and tenant, SQL user); "-*" for none.
func TestAppGrant_ScopeOutsideMemoryOrSqlScopesIsRefused(t *testing.T) {
	c := &Config{}
	check := func(app, mem, sql []string) error {
		w := &AgentWorkspace{Open: true, App: &AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: app}}
		return c.CheckAgentWorkspaceApp(w, []string{"Path"}, mem, sql)
	}
	for _, tc := range []struct{ app, mem, sql []string }{
		{[]string{"tenant"}, []string{"user", "tenant"}, []string{"user"}},
		{[]string{"agent"}, []string{"user"}, []string{"agent"}},
		{[]string{"tenant"}, nil, nil},
		{[]string{"user"}, []string{"-*"}, nil},
	} {
		if err := check(tc.app, tc.mem, tc.sql); err == nil || !strings.Contains(err.Error(), "app_scope_not_granted") {
			t.Errorf("%+v: err = %v, want app_scope_not_granted", tc, err)
		}
	}
	for _, tc := range []struct{ app, mem, sql []string }{
		{[]string{"user"}, nil, nil},
		{[]string{"tenant", "user"}, []string{"user", "tenant"}, []string{"tenant", "user"}},
		{nil, []string{"-*"}, []string{"-*"}},
	} {
		if err := check(tc.app, tc.mem, tc.sql); err != nil {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

// RFC IO §5.1: the operator's ceiling bounds every grant's budget.
func TestAppGrant_BudgetAboveOperatorCeilingIsRefused(t *testing.T) {
	check := func(c *Config, tokens int64) error {
		w := &AgentWorkspace{Open: true, App: &AgentWorkspaceApp{Tools: map[string][]string{"Decision": {"call"}}, ModelBudget: &AppModelBudget{Tokens: tokens}}}
		return c.CheckAgentWorkspaceApp(w, []string{"Decision"}, nil, nil)
	}
	def := &Config{}
	if err := check(def, DefaultWorkspaceAppMaxModelTokens); err != nil {
		t.Errorf("the default ceiling itself: %v", err)
	}
	if err := check(def, DefaultWorkspaceAppMaxModelTokens+1); err == nil || !strings.Contains(err.Error(), "app_budget_above_ceiling") {
		t.Errorf("err = %v, want app_budget_above_ceiling", err)
	}
	low := &Config{Workspace: WorkspaceConfig{App: WorkspaceAppConfig{MaxModelTokensPerBinding: 1000}}}
	if err := check(low, 1001); err == nil || !strings.Contains(err.Error(), "app_budget_above_ceiling") {
		t.Errorf("an operator ceiling of 1000: err = %v, want app_budget_above_ceiling", err)
	}
}

// Config load runs every check above on operator yaml.
func TestLoad_AppGrantIsCheckedAgainstTheAgent(t *testing.T) {
	for _, tc := range []struct{ app, want string }{
		{"        tools: {Git: [status]}\n", "app_op_forbidden"},
		{"        tools: {HTTP: [call]}\n", "app_op_forbidden"},
		{"        tools: {Recall: [call]}\n", "app_tool_not_granted"},
		{"        tools: {Path: [ls]}\n        scopes: [agent]\n", "app_scope_not_granted"},
		{"        tools: {Decision: [call]}\n        model_budget: {tokens: 6000000}\n", "app_budget_above_ceiling"},
	} {
		_, err := loadYAMLString(t, appAgentYAML+"      app:\n"+tc.app)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), `agent "builder"`) {
			t.Errorf("%q: err = %v, want %s on agent builder", tc.app, err, tc.want)
		}
	}
	if _, err := loadYAMLString(t, appAgentYAML+"      app:\n        tools: {Document: [search], Decision: [call]}\n        scopes: [tenant]\n        model_budget: {tokens: 1000}\n"); err != nil {
		t.Errorf("a grant within the agent: %v", err)
	}
}

// RFC IO §4.5, Q3: workspace.app is off by default with a 5,000,000 token
// ceiling, and its bounds are checked.
func TestWorkspaceAppConfig_DefaultsAndBounds(t *testing.T) {
	r := WorkspaceConfig{}.Resolved().App
	if r.Enabled || r.AllowHostEngine || r.AllowShared || r.MaxModelTokensPerBinding != DefaultWorkspaceAppMaxModelTokens {
		t.Errorf("resolved defaults = %+v", r)
	}
	for _, tc := range []struct {
		a    WorkspaceAppConfig
		want string
	}{
		{WorkspaceAppConfig{MaxModelTokensPerBinding: -1}, "max_model_tokens_per_binding"},
		{WorkspaceAppConfig{MaxModelTokensPerBinding: MaxWorkspaceAppMaxModelTokens + 1}, "max_model_tokens_per_binding"},
		{WorkspaceAppConfig{AllowHostEngine: true}, "allow_host_engine: set, but workspace.app.enabled is off"},
		{WorkspaceAppConfig{AllowShared: true}, "allow_shared: set, but workspace.app.enabled is off"},
	} {
		if err := validateWorkspaceApp(tc.a); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: err = %v, want %q", tc.a, err, tc.want)
		}
	}
	if _, err := loadYAMLString(t, "worker_endpoint: {listen: 127.0.0.1:7788}\nworkspace: {mode: remote, app: {enabled: true, listen: 1}}\n"); err == nil || !strings.Contains(err.Error(), "workspace.app: unknown key") {
		t.Errorf("an unknown workspace.app key: err = %v", err)
	}
}

// RFC IO §4.5: the host engine is a single-person install's choice; where
// more than one principal can sign in, allow_host_engine is refused.
func TestWorkspaceAppConfig_HostEngineRefusedOnASharedWorker(t *testing.T) {
	c := &Config{Workspace: WorkspaceConfig{Mode: WorkspaceModeRemote, App: WorkspaceAppConfig{Enabled: true, AllowHostEngine: true}}}
	if err := c.CheckWorkspaceAppHostEngine(0); err != nil {
		t.Errorf("a single-person install: %v", err)
	}
	if err := c.CheckWorkspaceAppHostEngine(2); err == nil || !strings.Contains(err.Error(), "single-person install") {
		t.Errorf("two principals: err = %v, want a refusal", err)
	}
	c.Workspace.App.AllowHostEngine = false
	if err := c.CheckWorkspaceAppHostEngine(5); err != nil {
		t.Errorf("without the opt-in: %v", err)
	}
}

// An app grant the operator's switch leaves inert is said at load, as a
// link grant with workspace.link off is.
func TestLoad_AppGrantWithTheSwitchOffWarns(t *testing.T) {
	off := strings.Replace(appAgentYAML, "app: { enabled: true }", "app: { enabled: false }", 1)
	cfg, err := loadYAMLString(t, off+"      app:\n        tools: {Path: [ls]}\n")
	if err != nil {
		t.Fatal(err)
	}
	if !anyContains(cfg.Warnings, `agent "builder": workspace.app is granted but workspace.app.enabled is off`) {
		t.Errorf("warnings = %q", cfg.Warnings)
	}
	cfg, err = loadYAMLString(t, appAgentYAML+"      app:\n        tools: {Path: [ls]}\n")
	if err != nil {
		t.Fatal(err)
	}
	if anyContains(cfg.Warnings, "workspace.app") {
		t.Errorf("a live grant warned: %q", cfg.Warnings)
	}
}

func anyContains(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// RFC IO Q8: workspace.app.allow_shared is read from yaml, and an agent
// whose grant sets shared while it is off is told at load that the opt-in
// does nothing yet.
func TestWorkspaceAppConfig_AllowSharedAndItsWarning(t *testing.T) {
	grant := "      app:\n        tools: {Path: [ls]}\n        scopes: [user]\n        shared: true\n"
	warned := func(cfg *Config) bool {
		for _, w := range cfg.Warnings {
			if strings.Contains(w, "workspace.app.allow_shared is off") {
				return true
			}
		}
		return false
	}
	cfg, err := loadYAMLString(t, appAgentYAML+grant)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Workspace.App.AllowShared || !warned(cfg) {
		t.Errorf("allow_shared off: allow_shared %v, warned %v; want off and a warning", cfg.Workspace.App.AllowShared, warned(cfg))
	}
	on := strings.Replace(appAgentYAML, "app: { enabled: true }", "app: { enabled: true, allow_shared: true }", 1)
	if on == appAgentYAML {
		t.Fatal("fixture: the operator's workspace.app line moved")
	}
	cfg, err = loadYAMLString(t, on+grant)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Workspace.App.AllowShared || warned(cfg) {
		t.Errorf("allow_shared on: allow_shared %v, warned %v; want on and no warning", cfg.Workspace.App.AllowShared, warned(cfg))
	}
}

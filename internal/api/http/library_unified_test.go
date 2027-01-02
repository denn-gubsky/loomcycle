package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// libraryUnifiedFixture is a variant of libraryFixture (library_admin_test.go)
// that allows pre-seeding cfg.Agents / cfg.MCPServers so we can exercise the
// static-side merge in the unified endpoints.
func libraryUnifiedFixture(
	t *testing.T,
	staticAgents map[string]config.AgentDef,
	staticMCP map[string]config.MCPServer,
) (*Server, store.Store, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	cfg := &config.Config{
		Env: config.Env{
			AuthToken:             "test-token",
			ChannelsLongPollCapMS: 1000,
		},
		Agents:     staticAgents,
		MCPServers: staticMCP,
	}
	hookReg := hooks.NewSet()
	srv := &Server{
		cfgHolder:      config.NewHolder(cfg),
		store:          s,
		cancelReg:      cancel.NewRegistry(),
		sessionLocks:   runner.NewSessionLockMap(),
		hookDispatcher: hooks.NewDispatcher(hookReg, nil),
		sem:            concurrency.New(8, 16, 30000),
	}
	return srv, s, func() { _ = s.Close() }
}

func decodeLibraryEntries(t *testing.T, rec *httptest.ResponseRecorder) []LibraryEntry {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var resp libraryListResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp.Entries
}

// TestUnifiedLibrary_Skills_SurfacesRetiredStatus verifies the skills library
// endpoint carries live_version_count / active_retired (added so the Web UI
// "Hide retired" filter works on the skills tab, not just agents). Seed two
// versions with v1 retired + active pointing at the retired v1.
func TestUnifiedLibrary_Skills_SurfacesRetiredStatus(t *testing.T) {
	srv, s, cleanup := libraryUnifiedFixture(t, nil, nil)
	defer cleanup()
	ctx := t.Context()

	if _, err := s.SkillDefCreate(ctx, store.SkillDefRow{
		DefID: "sk1", Name: "voice", Version: 1,
		Definition: []byte(`{"body":"v1"}`), CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SkillDefCreate(ctx, store.SkillDefRow{
		DefID: "sk2", Name: "voice", Version: 2, ParentDefID: "sk1",
		Definition: []byte(`{"body":"v2"}`), CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SkillDefSetRetired(ctx, "sk1", true); err != nil {
		t.Fatal(err)
	}
	if err := s.SkillDefSetActive(ctx, "", "voice", "sk1", "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, authedRequest("GET", "/v1/_library/skills", nil))
	entries := decodeLibraryEntries(t, rec)

	if len(entries) != 1 || entries[0].Name != "voice" {
		t.Fatalf("entries = %+v, want 1 entry 'voice'", entries)
	}
	e := entries[0]
	if e.VersionCount != 2 {
		t.Errorf("version_count = %d, want 2", e.VersionCount)
	}
	if e.LiveVersionCount != 1 {
		t.Errorf("live_version_count = %d, want 1 (retired excluded)", e.LiveVersionCount)
	}
	if !e.ActiveRetired {
		t.Errorf("active_retired = false, want true (active points at retired sk1)")
	}
}

// TestUnifiedLibrary_Agents_StaticOnly — yaml-only entry, empty store.
// Expect source=static-only, in_static=true, in_substrate=false,
// version_count=0, static_definition non-nil.
func TestUnifiedLibrary_Agents_StaticOnly(t *testing.T) {
	srv, _, cleanup := libraryUnifiedFixture(t, map[string]config.AgentDef{
		"qa": {
			Model:        "stub-model",
			SystemPrompt: "you are qa",
			Tools:        []string{"Read"},
		},
	}, nil)
	defer cleanup()

	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, authedRequest("GET", "/v1/_library/agents", nil))
	entries := decodeLibraryEntries(t, rec)

	if len(entries) != 1 || entries[0].Name != "qa" {
		t.Fatalf("entries = %+v, want 1 entry 'qa'", entries)
	}
	e := entries[0]
	if e.Source != "static-only" || !e.InStatic || e.InSubstrate {
		t.Errorf("source flags wrong: source=%q in_static=%v in_substrate=%v", e.Source, e.InStatic, e.InSubstrate)
	}
	if e.VersionCount != 0 || e.ActiveDefID != "" || e.LatestVersion != 0 {
		t.Errorf("substrate counters should be zero: %+v", e)
	}
	if len(e.StaticDefinition) == 0 {
		t.Fatalf("static_definition empty")
	}
	var def struct {
		SystemPrompt string   `json:"system_prompt"`
		Tools        []string `json:"tools"`
	}
	if err := json.Unmarshal(e.StaticDefinition, &def); err != nil {
		t.Fatal(err)
	}
	if def.SystemPrompt != "you are qa" || len(def.Tools) != 1 || def.Tools[0] != "Read" {
		t.Errorf("static_definition payload wrong: %+v", def)
	}
}

// TestUnifiedLibrary_Agents_StaticCodeBody pins that a static yaml code-js
// agent surfaces its inline code_body in static_definition, so the Web UI can
// display + fork it. Fails on the pre-fix staticAgentDefJSON, which omitted
// the field → the UI would show a code agent with no body.
func TestUnifiedLibrary_Agents_StaticCodeBody(t *testing.T) {
	srv, _, cleanup := libraryUnifiedFixture(t, map[string]config.AgentDef{
		"batch": {
			Provider: "code-js",
			Code:     `function run(input){ return {final_text:"ok"}; }`,
		},
	}, nil)
	defer cleanup()

	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, authedRequest("GET", "/v1/_library/agents", nil))
	entries := decodeLibraryEntries(t, rec)
	if len(entries) != 1 {
		t.Fatalf("entries = %+v, want 1", entries)
	}
	var def struct {
		Provider string `json:"provider"`
		CodeBody string `json:"code_body"`
	}
	if err := json.Unmarshal(entries[0].StaticDefinition, &def); err != nil {
		t.Fatal(err)
	}
	if def.Provider != "code-js" || def.CodeBody != `function run(input){ return {final_text:"ok"}; }` {
		t.Errorf("static code agent definition missing code_body: %+v", def)
	}
}

// TestUnifiedLibrary_Agents_DynamicOnly — substrate row with no yaml twin.
// Expect source=dynamic-only, in_substrate=true, no static_definition.
func TestUnifiedLibrary_Agents_DynamicOnly(t *testing.T) {
	srv, s, cleanup := libraryUnifiedFixture(t, nil, nil)
	defer cleanup()

	ctx := t.Context()
	_, err := s.AgentDefCreate(ctx, store.AgentDefRow{
		DefID: "def_evaluator_v1", Name: "evaluator", Version: 1,
		Definition: []byte(`{"system_prompt":"eval"}`), CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.AgentDefSetActive(ctx, "", "evaluator", "def_evaluator_v1", "", store.DefPromoter{})

	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, authedRequest("GET", "/v1/_library/agents", nil))
	entries := decodeLibraryEntries(t, rec)

	if len(entries) != 1 || entries[0].Name != "evaluator" {
		t.Fatalf("entries = %+v, want 1 entry 'evaluator'", entries)
	}
	e := entries[0]
	if e.Source != "dynamic-only" || e.InStatic || !e.InSubstrate {
		t.Errorf("source flags wrong: %+v", e)
	}
	if e.VersionCount != 1 || e.ActiveDefID != "def_evaluator_v1" || e.LatestVersion != 1 {
		t.Errorf("substrate counters missing: %+v", e)
	}
	if len(e.StaticDefinition) != 0 {
		t.Errorf("static_definition should be absent for dynamic-only: %s", e.StaticDefinition)
	}
}

// TestUnifiedLibrary_Agents_Both — yaml AND substrate hold the name.
// Expect source=both, both flags true, substrate counters populated,
// static_definition populated.
func TestUnifiedLibrary_Agents_Both(t *testing.T) {
	srv, s, cleanup := libraryUnifiedFixture(t, map[string]config.AgentDef{
		"researcher": {Model: "stub", SystemPrompt: "yaml-side"},
	}, nil)
	defer cleanup()

	ctx := t.Context()
	_, err := s.AgentDefCreate(ctx, store.AgentDefRow{
		DefID: "def_r_v1", Name: "researcher", Version: 1,
		Definition: []byte(`{"system_prompt":"substrate-side"}`), CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.AgentDefSetActive(ctx, "", "researcher", "def_r_v1", "", store.DefPromoter{})

	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, authedRequest("GET", "/v1/_library/agents", nil))
	entries := decodeLibraryEntries(t, rec)

	if len(entries) != 1 {
		t.Fatalf("entries = %+v, want 1 entry", entries)
	}
	e := entries[0]
	if e.Source != "both" || !e.InStatic || !e.InSubstrate {
		t.Errorf("source flags wrong: %+v", e)
	}
	if e.VersionCount != 1 || e.ActiveDefID != "def_r_v1" {
		t.Errorf("substrate counters missing: %+v", e)
	}
	if len(e.StaticDefinition) == 0 {
		t.Fatalf("static_definition missing for both-source entry")
	}
}

// TestUnifiedLibrary_Agents_SortedAlphabetically — three names, one of each
// source flavor, mixed insertion order. Output sorted by name.
func TestUnifiedLibrary_Agents_SortedAlphabetically(t *testing.T) {
	srv, s, cleanup := libraryUnifiedFixture(t, map[string]config.AgentDef{
		"zebra": {Model: "x"},
		"alpha": {Model: "x"},
	}, nil)
	defer cleanup()
	ctx := t.Context()
	_, _ = s.AgentDefCreate(ctx, store.AgentDefRow{
		DefID: "def_m_v1", Name: "middle", Version: 1,
		Definition: []byte(`{}`), CreatedAt: time.Now(),
	})

	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, authedRequest("GET", "/v1/_library/agents", nil))
	entries := decodeLibraryEntries(t, rec)

	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	want := []string{"alpha", "middle", "zebra"}
	for i, n := range want {
		if entries[i].Name != n {
			t.Errorf("entries[%d].Name = %q, want %q", i, entries[i].Name, n)
		}
	}
}

// TestUnifiedLibrary_MCP_StdioStaticOnly — cfg has a stdio server with
// Command/Args/Env; no substrate row, no pool inspector.
// Expect static_definition.transport="stdio", command/args/env populated,
// discovered_tools omitted (no inspector wired).
func TestUnifiedLibrary_MCP_StdioStaticOnly(t *testing.T) {
	srv, _, cleanup := libraryUnifiedFixture(t, nil, map[string]config.MCPServer{
		"local-tools": {
			Transport: "stdio",
			Command:   "node",
			Args:      []string{"server.js"},
			Env:       map[string]string{"MCP_VERBOSE": "1"},
			PoolSize:  2,
		},
	})
	defer cleanup()

	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, authedRequest("GET", "/v1/_library/mcp-servers", nil))
	entries := decodeLibraryEntries(t, rec)

	if len(entries) != 1 || entries[0].Name != "local-tools" {
		t.Fatalf("entries = %+v", entries)
	}
	var def struct {
		Transport       string            `json:"transport"`
		Command         string            `json:"command"`
		Args            []string          `json:"args"`
		Env             map[string]string `json:"env"`
		PoolSize        int               `json:"pool_size"`
		DiscoveredTools json.RawMessage   `json:"discovered_tools"`
	}
	if err := json.Unmarshal(entries[0].StaticDefinition, &def); err != nil {
		t.Fatal(err)
	}
	if def.Transport != "stdio" || def.Command != "node" || len(def.Args) != 1 || def.Args[0] != "server.js" {
		t.Errorf("stdio fields wrong: %+v", def)
	}
	// Env values are masked: a yaml ${NAME} reference is expanded before the
	// read sees it, so any value may be a secret.
	if def.Env["MCP_VERBOSE"] != "****" || def.PoolSize != 2 {
		t.Errorf("env/pool_size wrong: %+v", def)
	}
	if len(def.DiscoveredTools) != 0 {
		t.Errorf("discovered_tools should be absent without pool inspector: %s", def.DiscoveredTools)
	}
}

// TestUnifiedLibrary_MCP_HTTPWithPoolInspector — cfg has http server,
// pool inspector returns 2 tools. Expect discovered_tools populated.
func TestUnifiedLibrary_MCP_HTTPWithPoolInspector(t *testing.T) {
	srv, _, cleanup := libraryUnifiedFixture(t, nil, map[string]config.MCPServer{
		"remote-mcp": {
			Transport: "http",
			URL:       "https://example.invalid/api/mcp",
			Headers:   map[string]string{"Authorization": "Bearer x"},
		},
	})
	defer cleanup()

	srv.SetMCPPoolInspector(func(name string) json.RawMessage {
		if name != "remote-mcp" {
			return nil
		}
		return json.RawMessage(`[{"name":"search","description":"web search","input_schema":{"type":"object"}},{"name":"fetch","input_schema":{"type":"object"}}]`)
	})

	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, authedRequest("GET", "/v1/_library/mcp-servers", nil))
	entries := decodeLibraryEntries(t, rec)

	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	var def struct {
		Transport       string `json:"transport"`
		URL             string `json:"url"`
		DiscoveredTools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"discovered_tools"`
	}
	if err := json.Unmarshal(entries[0].StaticDefinition, &def); err != nil {
		t.Fatal(err)
	}
	if def.Transport != "http" || def.URL != "https://example.invalid/api/mcp" {
		t.Errorf("http fields wrong: %+v", def)
	}
	if len(def.DiscoveredTools) != 2 || def.DiscoveredTools[0].Name != "search" || def.DiscoveredTools[1].Name != "fetch" {
		t.Errorf("discovered_tools missing or wrong shape: %+v", def.DiscoveredTools)
	}
}

// TestUnifiedLibrary_OldEndpoints_StillWork — invoking the v1 /names
// endpoint after the new unified endpoint exists must return the
// pre-v0.9.x wire shape byte-for-byte. Backwards-compat guard for the
// TS adapter consumer.
func TestUnifiedLibrary_OldEndpoints_StillWork(t *testing.T) {
	srv, s, cleanup := libraryUnifiedFixture(t, nil, nil)
	defer cleanup()

	ctx := t.Context()
	_, _ = s.AgentDefCreate(ctx, store.AgentDefRow{
		DefID: "def_v1", Name: "x", Version: 1,
		Definition: []byte(`{}`), CreatedAt: time.Now(),
	})
	_ = s.AgentDefSetActive(ctx, "", "x", "def_v1", "", store.DefPromoter{})

	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, authedRequest("GET", "/v1/_agentdef/names", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("old endpoint broken: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Names []store.AgentDefNameSummary `json:"names"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Names) != 1 || resp.Names[0].Name != "x" {
		t.Errorf("old endpoint shape changed: %+v", resp.Names)
	}
}

// callLibraryAgents invokes the handler directly with an injected principal
// (bypassing authMiddleware, which would re-resolve from the bearer) so each
// case exercises a specific principal's tenant scope.
func callLibraryAgents(t *testing.T, srv *Server, p auth.Principal) []string {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/v1/_library/agents", nil)
	req = req.WithContext(auth.WithPrincipal(req.Context(), p))
	srv.handleListLibraryAgents(rec, req)
	es := decodeLibraryEntries(t, rec)
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Name
	}
	return out
}

// sameNameSet reports whether got and want contain the same names (order-
// independent). Library entries are sorted by name, but the tenant tests assert
// on membership, so compare as sets.
func sameNameSet(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	set := make(map[string]struct{}, len(got))
	for _, g := range got {
		set[g] = struct{}{}
	}
	for _, w := range want {
		if _, ok := set[w]; !ok {
			return false
		}
	}
	return true
}

// TestUnifiedLibrary_Agents_TenantIsolation (RFC AS Phase 1) pins that the
// library listing is tenant-scoped for SUBSTRATE rows: a substrate:tenant
// principal sees its own tenant's substrate agents PLUS the operator-global
// static cfg agents (the shared catalog floor, shown to every principal like
// the static-volume bind floor) — but NEVER another tenant's substrate rows.
// A substrate:admin principal sees all. Fail-before: the pre-RFC-AS handler
// called the tenant-blind AgentDefListNames, so any principal could enumerate
// every tenant's agent names.
func TestUnifiedLibrary_Agents_TenantIsolation(t *testing.T) {
	srv, s, cleanup := libraryUnifiedFixture(t, map[string]config.AgentDef{
		"global-static": {Model: "x", SystemPrompt: "operator-global"},
	}, nil)
	defer cleanup()

	ctx := t.Context()
	mustDef := func(defID, name, tenant string) {
		if _, err := s.AgentDefCreate(ctx, store.AgentDefRow{
			DefID: defID, Name: name, Version: 1, TenantID: tenant,
			Definition: []byte(`{}`), CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("AgentDefCreate(%s): %v", name, err)
		}
		if err := s.AgentDefSetActive(ctx, tenant, name, defID, "", store.DefPromoter{}); err != nil {
			t.Fatalf("AgentDefSetActive(%s): %v", name, err)
		}
	}
	mustDef("def_acme", "acme-agent", "acme")
	mustDef("def_globex", "globex-agent", "globex")

	// A substrate:tenant principal sees its own tenant's substrate row PLUS the
	// operator-global static — but NOT another tenant's substrate row.
	if got := callLibraryAgents(t, srv, auth.Principal{TenantID: "acme", Subject: "acme-op", Scopes: []string{auth.ScopeTenant}}); !sameNameSet(got, []string{"acme-agent", "global-static"}) {
		t.Fatalf("acme tenant sees %v, want [acme-agent global-static] (own substrate + shared static, no globex)", got)
	}
	if got := callLibraryAgents(t, srv, auth.Principal{TenantID: "globex", Subject: "globex-op", Scopes: []string{auth.ScopeTenant}}); !sameNameSet(got, []string{"globex-agent", "global-static"}) {
		t.Fatalf("globex tenant sees %v, want [globex-agent global-static] (own substrate + shared static, no acme)", got)
	}

	// A substrate:admin principal sees everything: both tenants' substrate rows
	// plus the operator-global static agent.
	got := callLibraryAgents(t, srv, auth.Principal{TenantID: "default", Subject: "ops", Scopes: []string{auth.ScopeAdmin}})
	if !sameNameSet(got, []string{"acme-agent", "globex-agent", "global-static"}) {
		t.Fatalf("admin sees %v, want all 3 (acme-agent, globex-agent, global-static)", got)
	}
}

// TestUnifiedLibrary_Agents_AdminTenantFocus (RFC AS Phase 1) pins the admin
// ?tenant= focus: a substrate:admin with ?tenant=acme sees acme's substrate
// rows + the shared operator-global static (acting as a view of that tenant,
// which now includes the shared catalog floor) — but NOT another tenant's
// substrate rows.
func TestUnifiedLibrary_Agents_AdminTenantFocus(t *testing.T) {
	srv, s, cleanup := libraryUnifiedFixture(t, map[string]config.AgentDef{
		"global-static": {Model: "x"},
	}, nil)
	defer cleanup()
	ctx := t.Context()
	for _, d := range []struct{ id, name, tenant string }{
		{"def_acme", "acme-agent", "acme"},
		{"def_globex", "globex-agent", "globex"},
	} {
		if _, err := s.AgentDefCreate(ctx, store.AgentDefRow{
			DefID: d.id, Name: d.name, Version: 1, TenantID: d.tenant,
			Definition: []byte(`{}`), CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		_ = s.AgentDefSetActive(ctx, d.tenant, d.name, d.id, "", store.DefPromoter{})
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/v1/_library/agents?tenant=acme", nil)
	req = req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
		TenantID: "default", Subject: "ops", Scopes: []string{auth.ScopeAdmin},
	}))
	srv.handleListLibraryAgents(rec, req)
	es := decodeLibraryEntries(t, rec)
	names := make([]string, len(es))
	for i, e := range es {
		names[i] = e.Name
	}
	// The focused view is "as tenant acme": acme's substrate row + the shared
	// static, but NOT globex's substrate row.
	if !sameNameSet(names, []string{"acme-agent", "global-static"}) {
		t.Fatalf("admin ?tenant=acme sees %v, want [acme-agent global-static] (focused tenant + shared static, no globex)", names)
	}
}

// TestUnifiedLibrary_Skills_InlineCfgSurfaced pins that inline top-level
// `skills:` (cfg.Skills — how RFC AQ bundles define their skills) are surfaced
// in the Library, to BOTH admin and a tenant operator. Fail-before: the handler
// read only the SkillsRoot-loaded skillSet, so a bundled inline skill (not in
// the root) was invisible to everyone (the deployed document-agent's four skills
// showed 0).
func TestUnifiedLibrary_Skills_InlineCfgSurfaced(t *testing.T) {
	srv, _, cleanup := libraryUnifiedFixture(t, nil, nil)
	defer cleanup()
	srv.cfg().Skills = map[string]config.SkillSpec{
		"semantic-chunking": {
			Description: "split prose into a chunk hierarchy",
			Tools:       []string{"Document"},
			Body:        "# Semantic chunking\n\nMethod…",
		},
	}
	call := func(p auth.Principal) []LibraryEntry {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/v1/_library/skills", nil)
		req = req.WithContext(auth.WithPrincipal(req.Context(), p))
		srv.handleListLibrarySkills(rec, req)
		return decodeLibraryEntries(t, rec)
	}
	// Admin sees the inline skill (was invisible — only the root set was read).
	admin := call(auth.Principal{TenantID: "default", Subject: "ops", Scopes: []string{auth.ScopeAdmin}})
	if len(admin) != 1 || admin[0].Name != "semantic-chunking" || !admin[0].InStatic {
		t.Fatalf("admin sees %+v, want 1 in_static [semantic-chunking]", admin)
	}
	if len(admin[0].StaticDefinition) == 0 {
		t.Errorf("inline skill should carry static_definition (body/description)")
	}
	// A tenant operator sees it too (shared catalog floor, #580).
	tenant := call(auth.Principal{TenantID: "acme", Subject: "op", Scopes: []string{auth.ScopeTenant}})
	if len(tenant) != 1 || tenant[0].Name != "semantic-chunking" {
		t.Fatalf("tenant sees %+v, want [semantic-chunking]", tenant)
	}
}

// TestUnifiedLibrary_Agents_StaticShowsEveryCapabilityGate is the operator's
// question: "what is this agent allowed to do?" The Library is where that gets
// answered, and for a static agent it was answering with half the truth — the
// wire shape carried 19 of the substrate shape's 46 fields.
//
// `sql_scopes` is the one that cost real time: it gates every tenant-scoped
// write, so an operator checking why placement was not working saw no
// sql_scopes at all and read that as the grant being absent, when the grant was
// present and only the field was missing.
func TestUnifiedLibrary_Agents_StaticShowsEveryCapabilityGate(t *testing.T) {
	srv, _, cleanup := libraryUnifiedFixture(t, map[string]config.AgentDef{
		"consolidator": {
			Provider:            "code-js",
			Code:                `function run(){ return {}; }`,
			Tools:               []string{"Memory", "Document"},
			MemoryScopes:        []string{"agent", "user", "tenant"},
			SqlScopes:           []string{"tenant"},
			SqlQuotaBytes:       4096,
			HistoryScope:        []string{"user"},
			MemoryConsolidation: true,
			Internal:            true,
			EvaluationScopes:    []string{"user"},
			AgentDefScopes:      []string{"any"},
			MaxContextTokens:    131072,
		},
	}, nil)
	defer cleanup()

	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, authedRequest("GET", "/v1/_library/agents", nil))
	entries := decodeLibraryEntries(t, rec)
	if len(entries) != 1 {
		t.Fatalf("entries = %+v, want 1", entries)
	}

	var got map[string]any
	if err := json.Unmarshal(entries[0].StaticDefinition, &got); err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{
		"sql_scopes", "sql_quota_bytes", "history_scope", "memory_consolidation",
		"internal", "evaluation_scopes", "agent_def_scopes", "max_context_tokens",
	} {
		if _, ok := got[tag]; !ok {
			t.Errorf("static_definition omits %q — an operator cannot see this capability in the Library: %v",
				tag, keysOf(got))
		}
	}
	if s, _ := got["sql_scopes"].([]any); len(s) != 1 || s[0] != "tenant" {
		t.Errorf("sql_scopes = %v, want [tenant]", got["sql_scopes"])
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

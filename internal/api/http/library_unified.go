// library_unified.go — v0.9.x Library v2: bearer-authed read-only
// enumeration that merges static cfg-defined entries with substrate
// rows into one envelope per entry. The shipping /v1/_*def/names
// endpoints (library_admin.go) enumerate ONLY substrate rows; this
// file's three endpoints enumerate every name the runtime knows
// about — yaml + dynamic + bootstrapped — and tag each with its
// source.
//
// Wire shape (per row):
//
//	{
//	  "name":              "researcher",
//	  "source":            "static-only" | "dynamic-only" | "both",
//	  "in_static":         true,
//	  "in_substrate":      true,
//	  "version_count":     3,
//	  "active_def_id":     "def_abc",
//	  "latest_version":    3,
//	  "last_updated":      "2026-05-20T12:00:00Z",
//	  "static_definition": { ... }    // omitempty
//	}
//
// in_static / in_substrate are the canonical booleans the UI consults
// for chip rendering; `source` is a derived convenience string.
//
// Read-only + bearer-authed via the same authMiddleware that wraps
// every /v1/_* endpoint.
package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/redact"
	"github.com/denn-gubsky/loomcycle/internal/skills"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// LibraryEntry is one row of the unified library envelope.
// StaticDefinition is omitted when the entry has no static (yaml /
// skills-root / cfg.MCPServers) source. Substrate counters are zero
// for static-only entries.
type LibraryEntry struct {
	Name             string          `json:"name"`
	Source           string          `json:"source"` // "static-only" | "dynamic-only" | "both"
	InStatic         bool            `json:"in_static"`
	InSubstrate      bool            `json:"in_substrate"`
	VersionCount     int             `json:"version_count"`
	ActiveDefID      string          `json:"active_def_id,omitempty"`
	LatestVersion    int             `json:"latest_version,omitempty"`
	LastUpdated      time.Time       `json:"last_updated,omitempty"`
	StaticDefinition json.RawMessage `json:"static_definition,omitempty"`
	// LiveVersionCount / ActiveRetired — the soft-reclaim status the UI badges
	// on and the Library "Hide retired" filter reads. Populated for agents,
	// skills, AND mcp-servers by their *ListNames summary queries.
	LiveVersionCount int  `json:"live_version_count,omitempty"`
	ActiveRetired    bool `json:"active_retired,omitempty"`
	// ContextWindow is the context window, in tokens, a run of this agent
	// starts with: the resolved provider's window, lowered by the agent's own
	// max_context_tokens. Agents only; omitted when the window is unknown or
	// the agent does not resolve to a provider right now.
	ContextWindow int `json:"context_window,omitempty"`
	// EffectiveTools is the tools a run of this agent resolves to, in the
	// caller's view of it: the definition's list with the default tools the
	// runtime adds (Context, Calc) unless the list removes them. The static
	// definition and the stored versions keep the list as written; this shows
	// a default they do not name. Agents only; omitted when it does not resolve.
	EffectiveTools []string `json:"effective_tools,omitempty"`
}

// libraryListResponse is the envelope returned by all three handlers.
type libraryListResponse struct {
	Entries []LibraryEntry `json:"entries"`
}

// handleListLibraryAgents serves GET /v1/_library/agents.
func (s *Server) handleListLibraryAgents(w http.ResponseWriter, r *http.Request) {
	// Substrate side — keyed by name for the merge below. Nil-safe:
	// when store is unset (tests), the substrate map stays empty and
	// only static cfg entries surface.
	// RFC AS: tenant-scope the listing by the authenticated principal. Admin /
	// legacy / open see all (with the optional ?tenant= focus); a
	// substrate:tenant principal sees ONLY its tenant's substrate rows. The
	// list store methods are tenant-blind, so this filter is the gate that
	// closes the cross-tenant name leak.
	tenantID, all := s.principalTenantScope(r.Context(), r.URL.Query().Get("tenant"))

	subRows := map[string]store.AgentDefNameSummary{}
	if s.store != nil {
		rows, err := s.store.AgentDefListNames(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
			return
		}
		for _, row := range rows {
			if !all && row.TenantID != tenantID {
				continue
			}
			subRows[row.Name] = row
		}
	}

	entries := make([]LibraryEntry, 0, len(s.cfg().Agents)+len(subRows))
	seen := map[string]struct{}{}

	// Operator-global static cfg agents are the shared agent catalog (no tenant
	// axis) — surfaced to EVERY principal, including a substrate:tenant operator.
	// This mirrors the static-volume "bind floor" (volumes_read.go shows static
	// volumes to all tenants): a static def is operator-global, not another
	// tenant's private substrate row, so showing it read-only to a tenant
	// operator is not a cross-tenant leak — it lets the tenant see (and run/fork)
	// the bundled/preset agents. Only the substrate rows above are tenant-scoped.
	for name, def := range s.cfg().Agents {
		entry := LibraryEntry{
			Name:             name,
			InStatic:         true,
			StaticDefinition: marshalStaticAgentDef(def),
		}
		windowTenant := tenantID
		if sub, ok := subRows[name]; ok {
			entry.InSubstrate = true
			entry.VersionCount = sub.VersionCount
			entry.ActiveDefID = sub.ActiveDefID
			entry.LatestVersion = sub.LatestVersion
			entry.LastUpdated = sub.LastUpdated
			entry.LiveVersionCount = sub.LiveVersionCount
			entry.ActiveRetired = sub.ActiveRetired
			windowTenant = sub.TenantID
		}
		entry.Source = deriveSource(entry.InStatic, entry.InSubstrate)
		entry.ContextWindow, entry.EffectiveTools = s.libraryAgentView(r.Context(), windowTenant, name)
		entries = append(entries, entry)
		seen[name] = struct{}{}
	}
	for name, sub := range subRows {
		if _, ok := seen[name]; ok {
			continue
		}
		entry := LibraryEntry{
			Name:             name,
			Source:           deriveSource(false, true),
			InSubstrate:      true,
			VersionCount:     sub.VersionCount,
			ActiveDefID:      sub.ActiveDefID,
			LatestVersion:    sub.LatestVersion,
			LastUpdated:      sub.LastUpdated,
			LiveVersionCount: sub.LiveVersionCount,
			ActiveRetired:    sub.ActiveRetired,
		}
		entry.ContextWindow, entry.EffectiveTools = s.libraryAgentView(r.Context(), sub.TenantID, name)
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	writeJSONOK(w, libraryListResponse{Entries: entries})
}

// agentContextWindow is the context window a run of the named agent would
// start with, resolved in tenantID — the definition the tenant's runs resolve
// to, the provider that definition routes to now, and that provider's window
// lowered by the agent's own max_context_tokens (loop.StartWindow, the rule
// the run itself seeds its gauge and distillation gate with). 0 = unknown: the
// agent does not resolve, its provider is not registered, or neither reports a
// window.
//
// tenantID is always the caller's own tenant or, for an admin's unfocused
// view, the tenant that owns the listed row, so a tenant operator learns one
// number about its own agents and the shared catalog and nothing about
// another tenant's definitions. It resolves as a run under the default user
// tier with no operator-key restriction would — the same read-only projection
// ResolveAgentProvider makes; a run started under another user tier or a
// per-run max_context_tokens can get a different window.
func (s *Server) agentContextWindow(ctx context.Context, tenantID, name string, def config.AgentDef) int {
	if s.providers == nil {
		return 0
	}
	providerID, _, _, err := s.resolveAgentDef(withReportOnlyResolution(ctx), def, tenantID, "", name, "", false)
	if err != nil {
		return 0
	}
	p, err := s.providerFor(ctx, tenantID, providerID)
	if err != nil || p == nil {
		return 0
	}
	return loop.StartWindow(p, def.MaxContextTokens)
}

// libraryAgentView is what the Library shows of the named agent as tenantID
// resolves it: its context window (agentContextWindow) and its effective tools
// (the resolved definition's tools with the resolution-time defaults). Both
// zero when the agent does not resolve. One lookup serves both.
func (s *Server) libraryAgentView(ctx context.Context, tenantID, name string) (int, []string) {
	def, ok := s.lookupAgent(ctx, tenantID, name)
	if !ok {
		return 0, nil
	}
	return s.agentContextWindow(ctx, tenantID, name, def), config.EffectiveTools(def.Tools)
}

// handleListLibrarySkills serves GET /v1/_library/skills.
func (s *Server) handleListLibrarySkills(w http.ResponseWriter, r *http.Request) {
	tenantID, all := s.principalTenantScope(r.Context(), r.URL.Query().Get("tenant"))

	subRows := map[string]store.SkillDefNameSummary{}
	if s.store != nil {
		rows, err := s.store.SkillDefListNames(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
			return
		}
		for _, row := range rows {
			if !all && row.TenantID != tenantID {
				continue
			}
			subRows[row.Name] = row
		}
	}

	// Static skills come from TWO sources, merged (inline OVERLAYS root on a name
	// collision, matching resolveSkills): the SkillsRoot-loaded skillSet AND the
	// inline top-level `skills:` map (cfg.Skills). RFC AQ bundles define their
	// skills inline via cfg.Skills — resolveSkills bakes those bodies into agent
	// prompts but they never enter the root-loaded skillSet, so without this
	// merge a bundled skill was invisible in the Library for EVERY principal
	// (the agents handler reads cfg.Agents; this one only read the root set).
	// Operator-global catalog floor — shown to every principal incl. a tenant
	// operator (see handleListLibraryAgents).
	staticSkills := map[string]*skills.Skill{}
	for _, name := range s.skillSet.Names() { // nil-safe — Set.Names handles nil receiver
		if sk, ok := s.skillSet.Get(name); ok {
			staticSkills[name] = sk
		}
	}
	for name, spec := range s.cfg().Skills {
		staticSkills[name] = &skills.Skill{
			Name:        name,
			Description: spec.Description,
			Tools:       spec.Tools,
			Body:        spec.Body,
		}
	}

	entries := make([]LibraryEntry, 0, len(staticSkills)+len(subRows))
	seen := map[string]struct{}{}
	for name, sk := range staticSkills {
		entry := LibraryEntry{
			Name:             name,
			InStatic:         true,
			StaticDefinition: marshalStaticSkill(sk),
		}
		if sub, ok := subRows[name]; ok {
			entry.InSubstrate = true
			entry.VersionCount = sub.VersionCount
			entry.ActiveDefID = sub.ActiveDefID
			entry.LatestVersion = sub.LatestVersion
			entry.LastUpdated = sub.LastUpdated
			entry.LiveVersionCount = sub.LiveVersionCount
			entry.ActiveRetired = sub.ActiveRetired
		}
		entry.Source = deriveSource(entry.InStatic, entry.InSubstrate)
		entries = append(entries, entry)
		seen[name] = struct{}{}
	}
	for name, sub := range subRows {
		if _, ok := seen[name]; ok {
			continue
		}
		entries = append(entries, LibraryEntry{
			Name:             name,
			Source:           deriveSource(false, true),
			InSubstrate:      true,
			VersionCount:     sub.VersionCount,
			ActiveDefID:      sub.ActiveDefID,
			LatestVersion:    sub.LatestVersion,
			LastUpdated:      sub.LastUpdated,
			LiveVersionCount: sub.LiveVersionCount,
			ActiveRetired:    sub.ActiveRetired,
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	writeJSONOK(w, libraryListResponse{Entries: entries})
}

// handleListLibraryMcpServers serves GET /v1/_library/mcp-servers.
//
// Static MCP servers get their cached discovered_tools attached when
// the pool inspector is wired AND the pool has a ready entry for the
// server. When the inspector returns nil (init pending or failed),
// the entry omits `discovered_tools` — the operator can re-check
// after the pool finishes init.
func (s *Server) handleListLibraryMcpServers(w http.ResponseWriter, r *http.Request) {
	tenantID, all := s.principalTenantScope(r.Context(), r.URL.Query().Get("tenant"))

	subRows := map[string]store.MCPServerDefNameSummary{}
	if s.store != nil {
		rows, err := s.store.MCPServerDefListNames(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
			return
		}
		for _, row := range rows {
			if !all && row.TenantID != tenantID {
				continue
			}
			subRows[row.Name] = row
		}
	}

	entries := make([]LibraryEntry, 0, len(s.cfg().MCPServers)+len(subRows))
	seen := map[string]struct{}{}

	// Operator-global static MCP servers — the shared catalog floor, shown to
	// every principal incl. a tenant operator (see handleListLibraryAgents).
	for name, srv := range s.cfg().MCPServers {
		var discoveredTools json.RawMessage
		if s.mcpPoolInspector != nil {
			discoveredTools = s.mcpPoolInspector(name)
		}
		entry := LibraryEntry{
			Name:             name,
			InStatic:         true,
			StaticDefinition: marshalStaticMCPServer(srv, discoveredTools, s.redactor),
		}
		if sub, ok := subRows[name]; ok {
			entry.InSubstrate = true
			entry.VersionCount = sub.VersionCount
			entry.ActiveDefID = sub.ActiveDefID
			entry.LatestVersion = sub.LatestVersion
			entry.LastUpdated = sub.LastUpdated
			entry.LiveVersionCount = sub.LiveVersionCount
			entry.ActiveRetired = sub.ActiveRetired
		}
		entry.Source = deriveSource(entry.InStatic, entry.InSubstrate)
		entries = append(entries, entry)
		seen[name] = struct{}{}
	}
	for name, sub := range subRows {
		if _, ok := seen[name]; ok {
			continue
		}
		entries = append(entries, LibraryEntry{
			Name:             name,
			Source:           deriveSource(false, true),
			InSubstrate:      true,
			VersionCount:     sub.VersionCount,
			ActiveDefID:      sub.ActiveDefID,
			LatestVersion:    sub.LatestVersion,
			LastUpdated:      sub.LastUpdated,
			LiveVersionCount: sub.LiveVersionCount,
			ActiveRetired:    sub.ActiveRetired,
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	writeJSONOK(w, libraryListResponse{Entries: entries})
}

func deriveSource(inStatic, inSubstrate bool) string {
	switch {
	case inStatic && inSubstrate:
		return "both"
	case inStatic:
		return "static-only"
	default:
		return "dynamic-only"
	}
}

// marshalStaticAgentDef renders an operator's static `agents:` entry in the
// SAME wire shape as a runtime-authored one, so the UI has one renderer and
// one contract for both.
//
// It used to marshal a hand-maintained shadow struct that had drifted to 19 of
// the substrate shape's 46 fields: `sql_scopes`, `history_scope`,
// `memory_consolidation`, `internal` and the rest were absent from the wire,
// so the Library showed an operator half of what an agent was allowed to do —
// and showed nothing at all for the grant that gates tenant-scoped writes.
// Converting through lookup leaves no third shape to fall behind.
func marshalStaticAgentDef(def config.AgentDef) json.RawMessage {
	b, err := json.Marshal(lookup.SubstrateAgentDefFromConfig(def))
	if err != nil {
		return nil
	}
	return b
}

type staticSkillJSON struct {
	Body        string   `json:"body,omitempty"`
	Description string   `json:"description,omitempty"`
	Tools       []string `json:"tools,omitempty"`
}

// marshalStaticSkill projects the loader's Skill struct (which carries
// no json tags) onto the substrate-mirror shape so the UI renderer
// is source-agnostic.
func marshalStaticSkill(sk *skills.Skill) json.RawMessage {
	if sk == nil {
		return nil
	}
	b, err := json.Marshal(staticSkillJSON{
		Body:        sk.Body,
		Description: sk.Description,
		Tools:       sk.Tools,
	})
	if err != nil {
		return nil
	}
	return b
}

// marshalStaticMCPServer projects cfg.MCPServer onto a wire shape
// that mirrors the substrate's mcp_server_defs.definition JSON
// (transport / url / headers / discovered_tools) plus the stdio-only
// fields the substrate refuses (command / args / env / pool_size).
// Tools is the operator's narrowing filter on tool exposure.
//
// discoveredTools is the marshaled JSON from PeekTools; nil = absent
// (init pending or failed). When non-nil it's already in the
// substrate-mirror shape, so we embed it via json.RawMessage.
//
// The yaml's ${NAME} references are expanded on the raw text before it is
// parsed, so srv holds the secret VALUES, not the references: a header like
// `Bearer ${LOOMCYCLE_MS365_MCP_TOKEN}` arrives here as the live token. The
// fields that carry credentials by convention (header and env values, URL
// userinfo, query and fragment) are therefore masked whatever the env var is
// called, and the result then passes through the secret redactor, which masks
// a secret-named env var's value wherever else it sits (args, command, path).
func marshalStaticMCPServer(srv config.MCPServer, discoveredTools json.RawMessage, r *redact.Redactor) json.RawMessage {
	type staticMCPJSON struct {
		Transport       string            `json:"transport,omitempty"`
		URL             string            `json:"url,omitempty"`
		Headers         map[string]string `json:"headers,omitempty"`
		Command         string            `json:"command,omitempty"`
		Args            []string          `json:"args,omitempty"`
		Env             map[string]string `json:"env,omitempty"`
		PoolSize        int               `json:"pool_size,omitempty"`
		Tools           []string          `json:"tools,omitempty"`
		DiscoveredTools json.RawMessage   `json:"discovered_tools,omitempty"`
	}
	b, err := json.Marshal(staticMCPJSON{
		Transport:       srv.Transport,
		URL:             maskURLSecrets(srv.URL),
		Headers:         maskValues(srv.Headers, maskHeaderValue),
		Command:         srv.Command,
		Args:            srv.Args,
		Env:             maskValues(srv.Env, func(string) string { return maskedValue }),
		PoolSize:        srv.PoolSize,
		Tools:           srv.Tools,
		DiscoveredTools: discoveredTools,
	})
	if err != nil {
		return nil
	}
	return r.Bytes(b)
}

// maskedValue replaces a configuration value a read must not disclose.
const maskedValue = "****"

func maskValues(m map[string]string, mask func(string) string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = mask(v)
	}
	return out
}

// maskHeaderValue keeps a leading auth scheme ("Bearer", "Basic", "Token") so
// the reader can still tell what kind of credential is configured.
func maskHeaderValue(v string) string {
	if v == "" {
		return v
	}
	if scheme, rest, ok := strings.Cut(v, " "); ok && rest != "" && isAuthScheme(scheme) {
		return scheme + " " + maskedValue
	}
	return maskedValue
}

func isAuthScheme(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && c != '-' {
			return false
		}
	}
	return true
}

// maskURLSecrets masks the userinfo, every query value and the fragment, and
// keeps the scheme, host, path and query keys. A URL that does not parse is
// masked whole: what part of it is a secret cannot be told.
func maskURLSecrets(raw string) string {
	if raw == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return maskedValue
	}
	hadUser := u.User != nil
	u.User = nil
	if u.RawQuery != "" {
		q := u.Query()
		keys := make([]string, 0, len(q))
		for k := range q {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			for range q[k] {
				// Built by hand: url.Values.Encode would escape the mask to %2A%2A%2A%2A.
				parts = append(parts, url.QueryEscape(k)+"="+maskedValue)
			}
		}
		u.RawQuery = strings.Join(parts, "&")
	}
	if u.Fragment != "" {
		u.Fragment, u.RawFragment = maskedValue, ""
	}
	out := u.String()
	if hadUser {
		// Spliced in: url.User would escape the mask to %2A%2A%2A%2A.
		out = strings.Replace(out, "//", "//"+maskedValue+"@", 1)
	}
	return out
}

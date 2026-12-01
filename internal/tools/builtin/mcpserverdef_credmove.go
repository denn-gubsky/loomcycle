package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	mcphttp "github.com/denn-gubsky/loomcycle/internal/tools/mcp/http"
)

// checkCredentialDestination is RFC HP D5 (it supersedes D2's wording): on the
// member plane, an MCPServerDef version that carries any run-identity
// credential reference must send its requests to a destination an operator
// already set for the name.
//
// Why a destination and not inheritance: a colleague's run is offered every
// dynamic MCP server of its tenant (mcp.DynamicToolsForRun, filtered by the
// agent's tool globs), and a server's $cred:, $oauth:, $ghapp: and ${run.*}
// references resolve from the CALLING run's identity. A member's server with
// such references, pointed at the member's host, would collect colleagues'
// tokens whether it inherited them or wrote them fresh.
//
// The sanctioned destinations of name (sanctionedDestinations) are those of
// every live operator-authored version of it in the tenant and the shared tier,
// of the active version when its recorded promoter class is operator (a
// substrate:tenant operator's versions carry no operator_authored bit), and of
// a static yaml server of that name. A version with no reference is not
// narrowed. The set is read fresh each time, with no walk of a lineage a
// member can shape. An empty set refuses, and so does a store fault.
//
// Asked on create and fork, with or without promote (a stored version can be
// promoted later), and again at every promote. The operator plane and runs
// are not narrowed, as with memberPromoteGuard. The refusal names canonical
// header keys only, never a value or a credential name. A credential's
// allowed_urls seal stays the second line of defence at resolution.
func (m *MCPServerDef) checkCredentialDestination(ctx context.Context, tenantID, name string, def mcpServerOverlay) error {
	if tools.IsOperatorPlane(ctx) || !tools.IsOffRunPlane(ctx) {
		return nil
	}
	var keys []string
	for k, v := range def.Headers {
		if len(credentialRefNames(v)) > 0 {
			keys = append(keys, http.CanonicalHeaderKey(k))
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sanctioned, err := m.sanctionedDestinations(ctx, tenantID, name)
	if err != nil {
		return fmt.Errorf("read the destinations an operator set for %q: %w", name, err)
	}
	if sanctioned[mcpDestination(def)] {
		return nil
	}
	sort.Strings(keys)
	keys = slices.Compact(keys)
	return fmt.Errorf("header(s) %s name a credential each run supplies, and this version sends them to a destination no operator has set for %q; an operator must set that destination first, or remove the references",
		strings.Join(keys, ", "), name)
}

// credentialDestinationCheck is checkCredentialDestination for a stored
// version, as the promote path holds one.
func (m *MCPServerDef) credentialDestinationCheck(ctx context.Context, row store.MCPServerDefRow) error {
	var ov mcpServerOverlay
	if err := json.Unmarshal(row.Definition, &ov); err != nil {
		return fmt.Errorf("definition unmarshal: %w", err)
	}
	return m.checkCredentialDestination(ctx, row.TenantID, row.Name, ov)
}

// sanctionedDestinations is the set of destinations an operator set for name,
// as seen from tenantID: every live operator-authored version of the name in
// the tenant or the shared tier, the active version (tenant, else shared)
// when its promoter class is operator, and a static yaml server of the name.
func (m *MCPServerDef) sanctionedDestinations(ctx context.Context, tenantID, name string) (map[string]bool, error) {
	out := map[string]bool{}
	rows, err := m.Store.MCPServerDefListByName(ctx, name)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.Retired || (row.TenantID != tenantID && row.TenantID != "") {
			continue
		}
		var ov mcpServerOverlay
		if err := json.Unmarshal(row.Definition, &ov); err != nil {
			return nil, fmt.Errorf("version %s unmarshal: %w", row.DefID, err)
		}
		if ov.OperatorAuthored {
			out[mcpDestination(ov)] = true
		}
	}
	active, err := m.Store.MCPServerDefGetActive(ctx, tenantID, name)
	if isNotFound(err) && tenantID != "" {
		active, err = m.Store.MCPServerDefGetActive(ctx, "", name)
	}
	switch {
	case isNotFound(err):
	case err != nil:
		return nil, err
	case active.ActivePromoter != nil && active.ActivePromoter.Class == store.DefPromoterOperator:
		var ov mcpServerOverlay
		if err := json.Unmarshal(active.Definition, &ov); err != nil {
			return nil, fmt.Errorf("active version unmarshal: %w", err)
		}
		out[mcpDestination(ov)] = true
	}
	if m.Cfg != nil {
		if srv, ok := m.Cfg.MCPServers[name]; ok {
			out[mcpDestination(mcpServerOverlay{Transport: srv.Transport, URL: srv.URL, Command: srv.Command, Args: srv.Args})] = true
		}
	}
	return out, nil
}

// mcpDestination is where a version sends its requests, as one comparable
// key: the transport and the url after env expansion, or for stdio the
// command and its args. Headers, env and the rest decide what is sent, not
// where. Exact match: another spelling of the same host is another
// destination, which refuses rather than guesses.
func mcpDestination(ov mcpServerOverlay) string {
	if ov.Transport == "stdio" {
		return "stdio\x00" + ov.Command + "\x00" + strings.Join(ov.Args, "\x00")
	}
	return ov.Transport + "\x00" + config.ExpandEnv(ov.URL)
}

// credentialRefNames names each credential a header value references, by
// syntax and name ("$cred:x", "$oauth:x", "$ghapp:x", "${run.credentials.x}",
// "${run.user_bearer}"), read with the same patterns that resolve them. The
// stored-credential syntaxes are read from the value as written AND as the
// request builder writes it when the run carries no ${run.*} credential
// (mcphttp.ExpandRunFallbacks): the builder resolves them in its own output,
// so a name a fallback supplies is sent though the text never spells it.
func credentialRefNames(v string) []string {
	var out []string
	for _, s := range []string{v, mcphttp.ExpandRunFallbacks(v)} {
		for _, n := range credential.RefNames(s) {
			out = append(out, "$cred:"+n)
		}
		for _, n := range credential.GHAppRefNames(s) {
			out = append(out, "$ghapp:"+n)
		}
		for _, n := range credential.OAuthRefNames(s) {
			out = append(out, "$oauth:"+n)
		}
	}
	for _, n := range mcphttp.RunRefNames(v) {
		out = append(out, "${run."+n+"}")
	}
	return out
}

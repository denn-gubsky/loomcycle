package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/egress"
)

// egress.go — the core's gate on a workspace's requests out (RFC GW §6.3, P4).
// The dispatcher hands Egress the workspace's row, read from the store, and
// the request the worker described. The grant is built here, from that row
// and the operator's routes, never from anything the worker sent.

// OperatorRoutes turns the operator's workspace.egress.routes into the
// proxy's routes, sorted by name. A credential is "$cred:<name>" in config
// and the bare name in a route.
func OperatorRoutes(routes map[string]config.EgressRoute) []egress.Route {
	out := make([]egress.Route, 0, len(routes))
	for name, r := range routes {
		r = r.Resolved()
		rt := egress.Route{Name: name, URL: r.URL, Methods: r.Methods, Auth: r.Auth, Header: r.Header}
		if r.Credential != "" {
			cred, ok := credential.ParseRef(r.Credential)
			if !ok {
				// Load refuses such a route; were one to get here, a name
				// that no credential has makes the proxy refuse the route.
				cred = r.Credential
			}
			rt.Credential = cred
		}
		out = append(out, rt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// SetEgress gives the manager the proxy its workspaces send through and the
// operator's routes. Called once at boot, before any run; without it every
// request out is refused.
func (m *Manager) SetEgress(p *egress.Proxy, routes []egress.Route) {
	m.proxy = p
	m.routes = make(map[string]egress.Route, len(routes))
	for _, r := range routes {
		m.routes[r.Name] = r
	}
}

// SetPrincipalEgress sets workspace.mcp.egress, the operator routes a
// workspace opened over the MCP server may use.
func (m *Manager) SetPrincipalEgress(routes []string) {
	m.principalEgress = slices.Clone(routes)
}

// TenantRouteStore reads the routes a tenant wrote (EgressRouteDef).
// store.Store satisfies it.
type TenantRouteStore interface {
	EgressRouteDefList(ctx context.Context, tenantID string) ([]store.EgressRouteDefRow, error)
}

// SetTenantRoutes turns tenant routes on (workspace.egress.tenant_routes),
// bounded by hosts (workspace.egress.tenant_hosts; empty for any public
// host). Called at boot, after SetEgress; without it a tenant's route is
// not one any workspace holds.
func (m *Manager) SetTenantRoutes(st TenantRouteStore, hosts []string) {
	m.tenantRoutes = st
	m.tenantHosts = slices.Clone(hosts)
}

// Egress answers one request a ready workspace's session sent out: the
// dispatcher's EgressFunc. The grant is the workspace's own: its tenant,
// user and owner run for the credential, and the routes named on its row as
// routesFor resolves them now. A name on the row that reaches no route is
// refused with routesFor's reason, which says whether no route of that name
// exists or the route may not be used (G43); a name not on the row is left
// to the proxy, which refuses it as a route the workspace does not hold.
func (m *Manager) Egress(ctx context.Context, row store.WorkspaceRow, req egress.Request) (*egress.Response, error) {
	if m.proxy == nil {
		return nil, &egress.Refusal{Status: http.StatusForbidden, Reason: "this runtime sends no workspace request out (no egress is configured)"}
	}
	g := egress.Grant{TenantID: row.TenantID, UserID: row.UserID, RunID: row.OwnerRunID, WorkspaceID: row.ID}
	principal := row.OwnerKind == store.WorkspaceOwnerPrincipal
	routes, missing, err := m.routesFor(ctx, row.TenantID, principal, row.Egress)
	if err != nil {
		// A store fault refuses the request: nothing goes out on a guess.
		return nil, &egress.Refusal{Status: http.StatusForbidden, Reason: "the tenant's egress routes cannot be read; try again"}
	}
	if reason, ok := missing[req.Route]; ok {
		return nil, &egress.Refusal{Status: http.StatusForbidden, Reason: reason}
	}
	g.Routes = routes
	credentialed := false
	for _, rt := range g.Routes {
		credentialed = credentialed || rt.Credential != ""
	}
	// A principal has no run and no agent: its credential resolves for its
	// tenant and subject, and an agent-scope credential never applies.
	if credentialed && !principal {
		// An agent-scoped credential is the agent's: the owner run's agent
		// name decides it. One that cannot be read refuses the request
		// rather than resolving without it, which could fall back to
		// another scope's credential of the same name.
		run, err := m.store.GetRun(ctx, row.OwnerRunID)
		if err != nil || run.TenantID != row.TenantID {
			return nil, &egress.Refusal{Status: http.StatusForbidden, Reason: "the workspace's run cannot be read to resolve a route's credential; try again"}
		}
		g.AgentName = run.Agent
	}
	if row.Engine == workspace.EngineHost {
		// The host engine's session reaches its routes at a loopback port
		// and secret of its worker's making (engine.Host), which the core
		// does not know: links it rewrites and redirects it relays point at
		// the route relative to the page the session asked.
		g.RelativeBase = true
	}
	return m.proxy.Do(ctx, g, req)
}

// UnresolvedRoutes says, for each of names that reaches no route for a
// workspace of tenantID now, why: the reason a request through it would be
// refused with (G43). principal is a workspace opened over the MCP server.
// It is routesFor, the resolution Egress makes at each request, so what an
// open, a feed declaration or an AgentDef answer is told cannot drift from
// what a request meets. A store fault is an error: the caller refuses
// rather than guess.
func (m *Manager) UnresolvedRoutes(ctx context.Context, tenantID string, principal bool, names []string) (map[string]string, error) {
	_, missing, err := m.routesFor(ctx, tenantID, principal, names)
	return missing, err
}

// errTenantRoutesUnreadable: the store could not list the tenant's routes.
var errTenantRoutesUnreadable = errors.New("the tenant's egress routes cannot be read; try again")

// routesFor resolves names as a workspace of tenantID holds them now: the
// routes they reach (the operator's first, in names' order), and for each
// name that reaches none, why. A name is the operator's route when there is
// one (plan O14: it wins a name a tenant also took), else, with tenant
// routes on, the tenant's own route of that name, held again to the rules
// its creation checked (tenant_hosts as the operator has it now, port 443, a
// credential reference). Only tenantID's rows are read, so another tenant's
// route of that name reads exactly as no route at all. A workspace opened
// over the MCP server (RFC GW D35) uses only the operator's routes on
// workspace.mcp.egress as the operator has it now (P4 plan O28), never a
// tenant's.
func (m *Manager) routesFor(ctx context.Context, tenantID string, principal bool, names []string) ([]egress.Route, map[string]string, error) {
	var routes []egress.Route
	missing := map[string]string{}
	var tenantNames []string
	for _, name := range names {
		rt, operator := m.routes[name]
		switch {
		case principal && !slices.Contains(m.principalEgress, name):
			missing[name] = fmt.Sprintf("route %q is not on the operator's workspace.mcp.egress, the only routes a workspace opened over the MCP server may use", name)
		case operator:
			routes = append(routes, rt)
		case principal:
			missing[name] = fmt.Sprintf("no route named %q exists: it is no operator route (workspace.egress.routes), and a workspace opened over the MCP server uses operator routes only", name)
		case m.tenantRoutes == nil:
			missing[name] = fmt.Sprintf("no route named %q exists: it is no operator route (workspace.egress.routes), and tenant routes are off (workspace.egress.tenant_routes); the operator adds the route, or turns tenant routes on so the tenant can create it", name)
		default:
			tenantNames = append(tenantNames, name)
		}
	}
	if len(tenantNames) == 0 {
		return routes, missing, nil
	}
	rows, err := m.tenantRoutes.EgressRouteDefList(ctx, tenantID)
	if err != nil {
		m.log.Warn("cannot read the tenant's egress routes", "tenant", tenantID, "err", err)
		return nil, nil, errTenantRoutesUnreadable
	}
	found := map[string]bool{}
	for _, r := range rows {
		if r.TenantID != tenantID || !slices.Contains(tenantNames, r.Name) {
			continue
		}
		found[r.Name] = true
		rt, reason := m.tenantRoute(r)
		if reason != "" {
			// Left out of the grant, so a redirect to it is refused too.
			missing[r.Name] = fmt.Sprintf("route %q: %s", r.Name, reason)
			continue
		}
		routes = append(routes, rt)
	}
	for _, name := range tenantNames {
		if !found[name] {
			missing[name] = fmt.Sprintf("no route named %q exists: it is no operator route (workspace.egress.routes), and this tenant has no route of that name; a tenant operator creates it with EgressRouteDef, or the operator adds it", name)
		}
	}
	return routes, missing, nil
}

// tenantRoute is a stored tenant route as the proxy takes it, or the reason
// it may not be used.
func (m *Manager) tenantRoute(r store.EgressRouteDefRow) (egress.Route, string) {
	u, err := url.Parse(r.URL)
	if err != nil || u.Hostname() == "" {
		return egress.Route{}, "the stored URL is not valid"
	}
	if p := u.Port(); p != "" && p != "443" && p != m.tenantTestPort {
		return egress.Route{}, fmt.Sprintf("port %s is not allowed; a tenant route uses https on port 443 only", p)
	}
	if len(m.tenantHosts) > 0 && !slices.Contains(m.tenantHosts, strings.ToLower(u.Hostname())) {
		return egress.Route{}, fmt.Sprintf("host %q is not on the operator's workspace.egress.tenant_hosts", strings.ToLower(u.Hostname()))
	}
	rt := egress.Route{Name: r.Name, URL: r.URL, Methods: slices.Clone(r.Methods), Auth: r.Auth, Header: r.Header, Tenant: true}
	if r.Credential != "" {
		name, ok := credential.ParseRef(r.Credential)
		if !ok {
			return egress.Route{}, "the stored credential is not a $cred: reference"
		}
		rt.Credential = name
	}
	return rt, ""
}

// RecordEgress writes the audit line of one request through a credentialed
// or tenant-written route: the proxy's Audit. It reads the sink SetAudit set.
func (m *Manager) RecordEgress(l egress.Line) {
	if m.audit == nil {
		return
	}
	_ = m.audit.Record(audit.Event{
		Action: "workspace_egress", TargetTenant: l.TenantID,
		WorkspaceID: l.WorkspaceID, WorkspaceOwnerRunID: l.RunID,
		EgressRoute: l.Route, EgressMethod: l.Method, EgressPath: l.Path,
		EgressStatus: l.Status, EgressBytes: l.Bytes, EgressRefused: l.Refused,
	}) // best effort, as for shares: a sink that fails does not refuse the request
}

// forgetEgress drops what the proxy counts for a released workspace.
func (m *Manager) forgetEgress(id string) {
	if m.proxy != nil {
		m.proxy.Forget(id)
	}
}

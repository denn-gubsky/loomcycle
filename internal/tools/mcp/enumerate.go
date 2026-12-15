package mcp

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// discoveryCtx is the ctx for a run-start discovery handshake. It stamps tenant
// onto ctx as the RunIdentity tenant so the pool — which keys its cache and its
// build callback off tools.RunIdentity(ctx) — dials THIS run's tenant. The
// enumerator runs at run-creation time, BEFORE the entry site stamps the full
// RunIdentity, so a bare ctx would otherwise carry tenant "" and the handshake
// would dial the wrong (shared) server. Preserves any other identity fields
// already present.
//
// It also marks the handshake as discovery: a stored credential resolves at
// tenant scope only, whether ctx is a new run's or a sub-agent's parent's, and
// one that does not resolve is left out rather than refused, as at boot. The
// tool call itself still needs it, as the run.
//
// A run being created hands its own credentials over
// (tools.WithMCPDiscoveryCredentials): a top-level run discovers before its
// identity is stamped, so its handshake would otherwise go unauthenticated to
// a server that authenticates tools/list. They fill only an identity that has
// none — a sub-agent discovers on its parent's ctx, whose identity already
// holds the same credentials it inherits. The handshake still never refuses.
func discoveryCtx(ctx context.Context, tenant string) context.Context {
	ctx = tools.WithMCPDiscovery(ctx)
	ident := tools.RunIdentity(ctx)
	changed := false
	if ident.TenantID != tenant {
		ident.TenantID = tenant
		changed = true
	}
	if dc, ok := tools.MCPDiscoveryCredentialsFrom(ctx); ok && ident.UserBearer == "" && len(ident.UserCredentials) == 0 {
		ident.UserBearer = dc.UserBearer
		ident.UserCredentials = dc.UserCredentials
		changed = true
	}
	if !changed {
		return ctx
	}
	return tools.WithRunIdentity(ctx, ident)
}

// ActiveDefReader returns the active definition JSON for a dynamic MCP server,
// scoped to (tenant, name). Implemented by an adapter over the store in
// cmd/loomcycle; modelled as a narrow interface so this low-level package need
// not import internal/store. ok=false means "no active row for (tenant, name)".
type ActiveDefReader interface {
	ActiveMCPServerDef(ctx context.Context, tenant, name string) (def json.RawMessage, ok bool)
}

// DynamicToolsForRun enumerates the ADVERTISABLE tools for the dynamic
// (substrate-authored) MCP servers visible to a run in `tenant`. It is the
// run-start counterpart to the boot-time static-MCP registration loop, and the
// fix for F33.
//
// Per server (reg.NamesForTenant: the tenant's own names + shared "" names):
//   - If the active def carries cached discovered_tools → advertise them
//     directly. No handshake — this is the fast path and stays the common case.
//   - Else if the server is REFERENCED by this run's tools (wantServers)
//     → handshake ONCE (bounded by handshakeTimeout) via the pool to fetch
//     tools/list, advertise the result, and leave the pool entry warm for the
//     subsequent Execute. This is F33: a dynamic server whose discovery was
//     best-effort-skipped or failed at registration (an unreachable peer, a
//     `discover:false` create, or a def that exceeded the size cap) otherwise
//     advertises ZERO tools, so an agent whose tools is only that
//     server's wildcard never enters tool-calling mode and emits its call as
//     inert text.
//   - Else (empty cache AND not referenced) → skip. We never handshake a server
//     the run does not use, so a single down peer can't slow every run.
//
// wantServers holds the SANITISED server names the run references (see
// sanitiseServerName) so it lines up with the advertised tool-name segment.
// A nil/empty wantServers disables the F33 handshake path (cache-only) — the
// exact pre-fix behaviour, which keeps cache-only callers unchanged.
//
// Best-effort throughout: a store miss, an unmarshal error, or a failed
// handshake drops that one server and continues; the run still gets every other
// server's tools. A failed handshake is also returned, for the run to report;
// the error itself goes to logger only. logger may be nil (silent); pass
// slog.Default() for production.
func DynamicToolsForRun(
	ctx context.Context,
	pool *Pool,
	reg *DynamicRegistry,
	reader ActiveDefReader,
	tenant string,
	wantServers map[string]bool,
	handshakeTimeout time.Duration,
	logger *slog.Logger,
) ([]tools.Tool, []tools.MCPDiscoveryFailure) {
	if pool == nil || reg == nil || reader == nil {
		return nil, nil
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var out []tools.Tool
	var failed []tools.MCPDiscoveryFailure
	for _, name := range reg.NamesForTenant(tenant) {
		// Resolve the active def with the same precedence as lookup.MCPServer:
		// the run's tenant first, then the shared "" base.
		raw, ok := reader.ActiveMCPServerDef(ctx, tenant, name)
		if !ok && tenant != "" {
			raw, ok = reader.ActiveMCPServerDef(ctx, "", name)
		}
		if !ok {
			continue
		}
		var def lookup.SubstrateMCPServer
		if err := json.Unmarshal(raw, &def); err != nil {
			continue
		}
		if len(def.DiscoveredTools) > 0 {
			for _, dt := range def.DiscoveredTools {
				out = append(out, NewTool(pool, name, ToolDescriptor{
					Name:        dt.Name,
					Description: dt.Description,
					InputSchema: dt.InputSchema,
				}))
			}
			continue
		}
		// F33: empty cache. Only pay the handshake cost for a server this run
		// actually references.
		if !wantServers[sanitiseServerName(name)] {
			continue
		}
		hsCtx, cancel := context.WithTimeout(discoveryCtx(ctx, tenant), handshakeTimeout)
		_, descs, err := pool.Get(hsCtx, name)
		cancel()
		if err != nil {
			logger.Warn("mcp: run-start discovery failed — agent references it but no tools advertised this run (lazy first-call fallback still applies)",
				"server", name, "tenant", tenant, "reason", DiscoveryReason(err), "err", err)
			failed = append(failed, discoveryFailure(name, err, def.Discovery == config.MCPDiscoveryAnonymous, true))
			continue
		}
		for _, d := range descs {
			out = append(out, NewTool(pool, name, d))
		}
		logger.Info("mcp: run-start discovery advertised tools (F33: referenced server had no cached tools)",
			"server", name, "tenant", tenant, "tools", len(descs))
	}
	return out, failed
}

// StaticToolsForRun recovers the tools of STATIC (yaml `mcp_servers:`) servers that
// were SKIPPED at boot — the run-start counterpart to the boot handshake loop, and
// the static-server sibling of DynamicToolsForRun.
//
// Why it exists. A static server's tools enter the tool catalog ONLY via the boot
// handshake loop (cmd/loomcycle/main.go). If the peer is unreachable during
// loomcycle's boot window it is skipped and its tools never register — invisible to
// every run until a loomcycle restart. The lazy resolver (lazy.go) does NOT close
// this: it recovers an actual tool CALL but never ADVERTISES a tool to a fresh
// model, so an agent whose only access is that server never enters tool-calling
// mode and can't trigger the lazy path. This advertises + wires the tools at run
// start instead, so a sidecar that comes up AFTER loomcycle self-heals on the next
// run that references it.
//
// skipped is the set of static server names that failed the boot handshake (in
// `loomcycle mcp` mode, where eager init is skipped entirely, it is EVERY static
// server). Only those are considered — a boot-registered server is already in the
// candidateTools floor, so re-advertising it here would be wasted work + a needless
// per-tenant handshake.
//
// Per skipped server THIS run references (wantServers, from the agent's declared
// tools):
//   - one bounded discovery handshake under the run's tenant, which the pool
//     answers from its discovery connection when a prior run already re-probed.
//     On success advertise + leave the entry warm; on failure drop it, return it
//     for the run to report, and continue (the lazy resolver still backstops the
//     actual call).
//
// A server the run does NOT reference is never handshaked, so a single down peer
// can't slow every run. The operator's per-server tools filter (srv.Tools) is
// applied exactly as the boot loop does. Best-effort throughout; logger may be
// nil (silent).
func StaticToolsForRun(
	ctx context.Context,
	pool *Pool,
	servers map[string]config.MCPServer,
	skipped map[string]bool,
	tenant string,
	wantServers map[string]bool,
	handshakeTimeout time.Duration,
	logger *slog.Logger,
) ([]tools.Tool, []tools.MCPDiscoveryFailure) {
	if pool == nil || len(skipped) == 0 {
		return nil, nil
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var out []tools.Tool
	var failed []tools.MCPDiscoveryFailure
	for name := range skipped {
		// Only pay for a server this run actually uses (mirror the F33 gate).
		if !wantServers[sanitiseServerName(name)] {
			continue
		}
		srv, ok := servers[name]
		if !ok {
			continue // config no longer declares it (defensive)
		}
		// Under the run's tenant, so pool.Get dials the tenant's spec, mirroring
		// DynamicToolsForRun. Not pool.PeekTools first: it may hold the list of a
		// run's own connection, which is that person's, not the tenant's.
		hsCtx, cancel := context.WithTimeout(discoveryCtx(ctx, tenant), handshakeTimeout)
		_, descs, err := pool.Get(hsCtx, name)
		cancel()
		if err != nil {
			logger.Warn("mcp: run-start re-probe failed (skipped at boot) — lazy first-call fallback still applies",
				"server", name, "tenant", tenant, "reason", DiscoveryReason(err), "err", err)
			failed = append(failed, discoveryFailure(name, err, srv.Discovery == config.MCPDiscoveryAnonymous, false))
			continue
		}
		for _, d := range ApplyToolsFilter(descs, srv.Tools) {
			out = append(out, NewStaticTool(pool, name, d))
		}
		logger.Info("mcp: run-start re-probe advertised tools (recovered a server skipped at boot)",
			"server", name, "tenant", tenant, "tools", len(descs))
	}
	return out, failed
}

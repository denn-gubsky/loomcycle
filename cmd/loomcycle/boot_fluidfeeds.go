package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluidfeed"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// feedRunCtx is the identity an mcp feed's call carries: the surface's
// tenant and user, and the agent that declared the feed. It carries no
// bearer and no per-run credential, so only stored ones resolve (RFC HR
// D20).
func feedRunCtx(ctx context.Context, exp store.WorkspaceExposure, f fluid.StoredFeed) context.Context {
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: exp.TenantID, UserID: exp.UserID})
	return tools.WithAgentName(ctx, f.Source.Agent)
}

// startFluidFeeds starts the runner of FluidUI surfaces' feeds (RFC HR
// §3.2), channel feeds (P2), route feeds (P3) and mcp feeds (P4), when
// surfaces are on.
// Every replica runs one; a surface's lease on its exposure row decides
// which runs its feeds, so no advisory lock is needed.
func (b *boot) startFluidFeeds() {
	ws := b.cfg.Workspace.Resolved()
	if b.storeIface == nil || b.workspaces == nil || !ws.Surface.Enabled {
		return
	}
	holder := b.cfg.Env.ReplicaID
	if holder == "" {
		// One process: any value no other process holds will do.
		var buf [8]byte
		_, _ = rand.Read(buf[:])
		holder = "proc-" + hex.EncodeToString(buf[:])
	}
	r := &fluidfeed.Runner{
		Store:        b.storeIface,
		Bus:          b.channelBus,
		Holder:       holder,
		MaxDataBytes: ws.Surface.MaxDataBytes,
		MaxCalls:     ws.Surface.MaxFeedCalls,
		Logger:       slog.Default(),
	}
	if b.sysPublisher != nil {
		r.Note = fluidfeed.InputNoter(b.sysPublisher)
	}
	// Route feeds (RFC HR P3) go out through the workspace's own egress
	// gate, as its session's requests do.
	mgr := b.workspaces
	r.Fetch = func(ctx context.Context, exp store.WorkspaceExposure, route, path string) ([]byte, error) {
		return mgr.FeedFetch(ctx, exp.TenantID, exp.WorkspaceID, route, path)
	}
	// MCP feeds (RFC HR P4) call their tool as the surface's run: its
	// tenant, its user and the agent that declared the feed, so stored
	// credentials resolve; the run's own bearer is never lent (D20).
	// Before each call the caller's access-control rules are read again, so
	// a tool denied since the feed was declared is no longer called.
	var resolve fluidfeed.RulesResolver
	if b.aclResolver != nil {
		resolve = b.aclResolver.ResolveSubject
	}
	// The mode is the surface's tenant's, read for each call: acl_modes may
	// hold a tenant to a stricter one than the deployment's.
	modeFor := func(tenant string) authz.Mode {
		if b.srv == nil {
			return b.aclMode
		}
		return b.srv.ACLModeFor(tenant)
	}
	if ft := b.mcpFeedTools; ft != nil {
		r.Call = func(ctx context.Context, exp store.WorkspaceExposure, f fluid.StoredFeed) ([]byte, error) {
			if err := fluidfeed.MayCall(ctx, resolve, fluidfeed.ModeOf(modeFor, exp.TenantID, f), f); err != nil {
				return nil, err
			}
			return ft.Call(feedRunCtx(ctx, exp, f), f.MCP.Server, f.MCP.Tool, f.MCP.Args)
		}
	}
	// Document and sql feeds (RFC IR P5) read the store as the surface's run,
	// its caller's rules read again before each.
	if st := b.surfaceTool; st != nil {
		r.Read = func(ctx context.Context, exp store.WorkspaceExposure, f fluid.StoredFeed) ([]byte, error) {
			ctx, eff, err := fluidfeed.Authority(ctx, resolve, fluidfeed.ModeOf(modeFor, exp.TenantID, f), f)
			if err != nil {
				return nil, err
			}
			return st.ReadFeed(ctx, exp, f, eff)
		}
	}
	goSupervised(b.bgCtx, "fluidfeed.runner", r.Run)
	slog.Info("fluid feeds: runner started", "holder", holder)
}

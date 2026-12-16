package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// A surface that outlives its run (RFC IH §6.13): op=open with persist and
// op=persist keep it past the run, op=adopt takes over the one a run of the
// same agent and user left parked on the durable workspace this run opened.

// persistGrantMissing names what of surface_persist's grant the run lacks:
// the grant itself, and durable, since only a durable workspace outlives
// its run.
func persistGrantMissing(pol tools.WorkspacePolicyValue) []string {
	var missing []string
	if !pol.SurfacePersist {
		missing = append(missing, "surface_persist")
	}
	if !pol.Durable {
		missing = append(missing, "durable")
	}
	return missing
}

// persistRefusal answers a lifecycle refusal of persist or adopt.
func persistRefusal(err error, name string) tools.Result {
	switch {
	case errors.Is(err, lifecycle.ErrPersistOff):
		return workspaceRefusal("persist_off", err.Error())
	case errors.Is(err, lifecycle.ErrPersistNotDurable):
		return workspaceRefusal("not_durable", err.Error())
	case errors.Is(err, lifecycle.ErrPersistLimit):
		return workspaceRefusal("limit", err.Error())
	case errors.Is(err, lifecycle.ErrPersistArgument):
		return workspaceRefusal("invalid_argument", err.Error())
	case errors.Is(err, lifecycle.ErrSurfaceParked):
		return workspaceRefusal("parked", err.Error())
	case errors.Is(err, lifecycle.ErrNoParkedSurface):
		return workspaceRefusal("not_found", fmt.Sprintf("workspace %q keeps no parked surface: %v", name, err))
	case errors.Is(err, lifecycle.ErrOwnerGone):
		return workspaceRefusal("owner_gone", err.Error())
	case errors.Is(err, lifecycle.ErrAdoptAgent):
		return workspaceRefusal("not_granted", err.Error())
	case errors.Is(err, lifecycle.ErrExposureNotFound):
		return workspaceRefusal("not_found", fmt.Sprintf("workspace %q shows no surface of this run", name))
	}
	return workspaceError(err, name)
}

// checkPersistOpen refuses, before anything opens, an open that asks for
// persist where it would be refused after: the grant, the operator's
// switch, a durable workspace and the MCP server.
func (s *Surface) checkPersistOpen(owner lifecycle.Owner, pol tools.WorkspacePolicyValue, row store.WorkspaceRow, in surfaceInput) (tools.Result, bool) {
	if !in.Persist {
		if in.OnEvent != "" {
			return workspaceRefusal("invalid_argument", "on_event is for a persistent surface: pass persist true"), false
		}
		return tools.Result{}, true
	}
	if missing := persistGrantMissing(pol); len(missing) > 0 {
		return workspaceRefusal("not_granted", "keeping a surface past the run needs this agent's workspace grant to hold "+strings.Join(missing, ", ")), false
	}
	if !s.Workspace.Manager.PersistLimits().Enabled {
		return persistRefusal(lifecycle.ErrPersistOff, row.Name), false
	}
	if owner.IsPrincipal() {
		return persistRefusal(lifecycle.ErrDurableOverMCP, row.Name), false
	}
	if row.Lifetime != store.WorkspaceLifetimeDurable {
		return persistRefusal(lifecycle.ErrPersistNotDurable, row.Name), false
	}
	if err := lifecycle.CheckOnEvent(in.OnEvent); err != nil {
		return persistRefusal(err, row.Name), false
	}
	return tools.Result{}, true
}

// persist is op=persist: the surface kept past the run, its on_event
// changed, or with off taken back (it then closes with the run).
func (s *Surface) persist(ctx context.Context, owner lifecycle.Owner, pol tools.WorkspacePolicyValue, row store.WorkspaceRow, exp store.WorkspaceExposure, in surfaceInput) tools.Result {
	if in.Off && in.OnEvent != "" {
		return workspaceRefusal("invalid_argument", "persist takes on_event or off, not both")
	}
	if missing := persistGrantMissing(pol); len(missing) > 0 {
		return workspaceRefusal("not_granted", "keeping a surface past the run needs this agent's workspace grant to hold "+strings.Join(missing, ", "))
	}
	e, err := s.Workspace.Manager.PersistSurface(ctx, owner, row, exp, tools.AgentName(ctx), in.OnEvent, in.Off)
	if err != nil {
		return persistRefusal(err, row.Name)
	}
	out := map[string]any{"workspace": row.Name, "exposure_id": e.ID, "persist": e.IsPersistent()}
	if rec, ok := store.ParsePersist(e.Persist); ok {
		out["on_event"] = rec.OnEvent
	}
	return workspaceOK(out)
}

// adopt is op=adopt (RFC IH §6.13.3, D25): the parked surface of the
// durable workspace this run opened becomes this run's again. The run's
// grants are read from its definition as it is now: surface (checked by
// the caller), surface_persist, link, expose and durable; the lifecycle
// checks the user and the agent's name. The surface's channels are
// declared for this run, which goes on reading them where the last run
// stopped, so what members posted while parked arrives as its next turn.
// Each feed is checked again against this run (D30), the share's opt-in
// included (D11): one it can no longer run is dropped and named.
func (s *Surface) adopt(ctx context.Context, owner lifecycle.Owner, pol tools.WorkspacePolicyValue, row store.WorkspaceRow) tools.Result {
	missing := persistGrantMissing(pol)
	if !pol.Link {
		missing = append(missing, "link")
	}
	if !pol.Expose {
		missing = append(missing, "expose")
	}
	if len(missing) > 0 {
		return workspaceRefusal("not_granted", "adopting a parked surface needs this agent's workspace grant to hold "+strings.Join(missing, ", "))
	}
	if !s.Workspace.Link.Enabled {
		return workspaceRefusal("link_off", "a surface talks to you through workspace channels, and workspace.link.enabled is off")
	}
	if !s.Workspace.Manager.ExposeEnabled() {
		return workspaceRefusal("expose_off", "a surface is a page shown to your user, and workspace.expose.enabled is off")
	}
	if refusal, ok := surfaceConflict(row); !ok {
		return refusal
	}
	parked, ok, err := s.Workspace.Manager.ParkedSurfaceOf(ctx, row)
	if err != nil {
		return workspaceError(err, row.Name)
	}
	if !ok {
		return persistRefusal(lifecycle.ErrNoParkedSurface, row.Name)
	}
	a, err := s.Workspace.Manager.AdoptSurface(ctx, owner, row, tools.AgentName(ctx))
	if err != nil {
		return persistRefusal(err, row.Name)
	}
	e := a.Exposure
	kept, dropped := s.recheckFeeds(ctx, row, e, a.Feeds)
	next, refusal, ok := s.declare(ctx, row)
	if !ok {
		class, detail := refusalParts(refusal)
		return workspaceRefusal(class, detail+" (the surface was adopted, but its channels were not declared: declare them with Workspace op=channels)")
	}
	tree, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil {
		return workspaceRefusal("internal", "the surface's stored tree is unreadable: "+err.Error())
	}
	ev := surfaceOpened(next.Name, e.ID, e.Title, e.Kind, s.Workspace.Manager.ExposureIdleTimeout(e))
	ev.Surface.Fluid = fluid.Version
	tools.EventEmitter(ctx)(ev)
	out := map[string]any{"workspace": next.Name, "exposure_id": e.ID, "base_path": lifecycle.ExposurePrefix(e.ID), "rev": tree.Rev,
		"adopted": true, "queued_events": parked.QueuedEvents, "members": parked.Members}
	if parked.Exposure.ParkedAt != nil {
		out["parked_since"] = parked.Exposure.ParkedAt
	}
	if len(kept) > 0 {
		out["feeds"] = kept
		s.wakeFeeds(e.ID)
	}
	if len(dropped) > 0 {
		out["feeds_dropped"] = dropped
	}
	s.Workspace.declared(ctx, next, out)
	return workspaceOK(out)
}

// recheckFeeds checks each of adopted surface e's feeds against this run,
// as op=feeds would declare it now, and stores those that pass: its
// channel readable by this run, its route held by the workspace, its tool
// one this agent lists and holds. On a shared surface none passes unless
// the share opted in and the operator allows it (D11). It returns the
// names kept and dropped, sorted. The stale marks the park wrote go with
// the kept feeds' next write; a dropped feed's status leaves the data.
func (s *Surface) recheckFeeds(ctx context.Context, row store.WorkspaceRow, e store.WorkspaceExposure, parked *string) (kept, dropped []string) {
	if parked == nil {
		return nil, nil
	}
	stored, err := fluid.ParseStoredFeeds([]byte(*parked))
	if err != nil {
		return nil, nil
	}
	sharedBlock := e.Shared && !(e.SharedWithFeeds && s.Workspace.Manager.SharingLimits().AllowWithFeeds)
	next := map[string]fluid.StoredFeed{}
	for name, f := range stored.Feeds {
		if sharedBlock {
			dropped = append(dropped, name)
			continue
		}
		raw, err := json.Marshal(map[string]fluid.Feed{name: f.Feed})
		if err != nil {
			dropped = append(dropped, name)
			continue
		}
		ok, _, passed := s.prepareFeeds(ctx, row, raw)
		if !passed {
			dropped = append(dropped, name)
			continue
		}
		next[name] = ok[name]
		kept = append(kept, name)
	}
	sort.Strings(kept)
	sort.Strings(dropped)
	// The adoption cleared the stored feeds (lifecycle.AdoptSurface): only
	// those that passed are written back, each source resolved for this
	// run now. A write that fails leaves none, and all are reported
	// dropped.
	exp, _, ok := s.writeFeeds(ctx, row, e, next)
	if !ok {
		return nil, append(kept, dropped...)
	}
	_, _ = s.pruneFeedStatus(ctx, row, exp, next)
	_, _, _ = s.writeData(ctx, row, exp, func(cur fluid.Data) (fluid.Data, tools.Result, bool) {
		d, _, err := fluid.ClearFeedsStale(cur, fluid.DataOptions{MaxBytes: s.Config.MaxDataBytes})
		if err != nil {
			return fluid.Data{}, dataRefusal(err), false
		}
		return d, tools.Result{}, true
	})
	return kept, dropped
}

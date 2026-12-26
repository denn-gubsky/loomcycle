// connector_impl_n8n.go — Connector method bodies for the v0.9.x
// n8n RFC Phase 0 additions (ListChannels + StreamUserRunStates).
// Same canonical-business-logic pattern as the rest of
// connector_impl*.go: the HTTP handlers are thin REST wrappers; the
// real work lives here so MCP / gRPC dispatch the same code.
package http

import (
	"context"
	"errors"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/runstate"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamspec"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// ListChannels returns the operator-declared channels joined with
// runtime stats (count + oldest/newest visible_at). Mirrors what
// handleListChannels writes to the HTTP wire — same code path
// minus the JSON-encoder framing.
// formatVisibleAt renders a message's visible_at for the channel listing,
// returning "" for anything that is not a real delivery time.
//
// A HELD message carries the reserved sentinel instant (RFC CY), and printing
// "2200-01-01" in an operator's channel list reads as a bug rather than as
// "this channel is holding". The `hold` flag on the descriptor is what says
// that; the timestamp says nothing, which is the truth — a held message has no
// scheduled arrival.
func formatVisibleAt(t time.Time) string {
	if t.IsZero() || store.IsChannelReservedVisibleAt(t) {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (s *Server) ListChannels(ctx context.Context) (connector.ListChannelsResponse, error) {
	stats, err := s.store.ChannelStats(ctx)
	if err != nil {
		return connector.ListChannelsResponse{}, err
	}
	ix := newStatsIndex(stats)

	// An operator's yaml hooks are the operator's: a tenant operator sees that
	// a channel is hooked and by which hooks, never an inline webhook's URL
	// or headers (a URL may carry a token; a header may hold an expanded
	// ${LOOMCYCLE_*} secret).
	tenantID, all := s.principalTenantScope(ctx, "")
	out := make([]connector.ChannelDescriptor, 0, len(s.cfg().Channels))
	for name, ch := range s.cfg().Channels {
		yamlHooks := ch.Hooks
		yamlWebhooks := ch.Webhooks
		if !all {
			yamlHooks = hooks.WithoutEndpoints(ch.Hooks)
			yamlWebhooks = channelWebhooksWithoutParams(ch.Webhooks)
		}
		desc := connector.ChannelDescriptor{
			Name:        name,
			Description: ch.Description,
			Scope:       ch.Scope,
			Semantic:    ch.Semantic,
			Publisher:   ch.Publisher,
			Period:      ch.Period,
			DefaultTTL:  ch.DefaultTTL,
			MaxMessages: ch.MaxMessages,
			Hold:        ch.Hold,
			Hooks:       yamlHooks,
			Webhooks:    yamlWebhooks,
			Source:      "yaml",
		}
		// A yaml channel's messages are keyed by the writer's tenant (and a
		// global one's also by the operator layer every tenant reads): a
		// tenant sees what it reads, an admin every tenant's summed.
		st, ok := ix.forReader(name, tenantID, store.MemoryScope(ch.Scope))
		if all {
			st, ok = ix.acrossTenants(name)
		}
		if ok {
			attachStats(&desc, st)
		}
		out = append(out, desc)
	}
	// Merge runtime-substrate channels (v0.11.5). yaml-declared names
	// take precedence — a runtime row sharing a name with yaml is a
	// no-op here because the CRUD layer refuses to create one in the
	// first place; defensively skip on read anyway.
	runtimeRows, runtimeErr := s.store.ChannelsList(ctx)
	if runtimeErr != nil {
		return connector.ListChannelsResponse{}, runtimeErr
	}
	// ChannelsList returns every tenant's rows; tenant operators see only
	// their own channels, admin sees all.
	for _, r := range runtimeRows {
		if !all && r.TenantID != tenantID {
			continue
		}
		if _, yaml := s.cfg().Channels[r.Name]; yaml {
			continue
		}
		desc := rowToBareDescriptor(r)
		if st, ok := ix.runtimeStats(r, all); ok {
			attachStats(&desc, st)
		}
		out = append(out, desc)
	}
	// Surface orphaned message rows for channels NOT in the
	// declared yaml OR runtime substrate — same forensic shape as the
	// HTTP handler.
	runtimeNames := map[string]bool{}
	for _, r := range runtimeRows {
		runtimeNames[r.Name] = true
	}
	// A tenant sees only its own keyspace's orphans: another tenant's channel
	// names are not its to read.
	orphans := map[string]bool{}
	for _, st := range stats {
		name := st.Channel
		if _, declared := s.cfg().Channels[name]; declared || runtimeNames[name] || orphans[name] {
			continue
		}
		// A team's own channel has messages and no declaration by design: it is
		// the team's, listed by nobody — for every caller, admin included.
		if teamspec.IsChannelName(name) {
			continue
		}
		// So is a workspace's own (RFC HL §2): declared on the workspace's
		// row, never in a channel definition.
		if wsspec.IsReservedChannelName(name) {
			continue
		}
		if !all && st.TenantID != tenantID {
			continue
		}
		orphans[name] = true
		// A document's change feed is the Document tool's own record, not an
		// orphan: one per document ever edited, never declared. Tagged so a
		// listing can leave hundreds of them out of its default view.
		source := "orphan"
		if builtin.IsDocumentFeedChannel(name) {
			source = connector.ChannelSourceDocument
		}
		desc := connector.ChannelDescriptor{Name: name, Source: source}
		if all {
			st, _ = ix.acrossTenants(name)
		}
		attachStats(&desc, st)
		out = append(out, desc)
	}
	wsChannels, err := s.workspaceChannelDescriptors(ctx, ix, tenantID, all)
	if err != nil {
		return connector.ListChannelsResponse{}, err
	}
	out = append(out, wsChannels...)
	// Deterministic order — easier on transports that snapshot the
	// response for caching or comparison.
	sortChannelDescriptors(out)
	return connector.ListChannelsResponse{Channels: out}, nil
}

// workspaceChannelDescriptors lists the workspaces' own channels (RFC HL §2)
// for the Channels page: each declared channel of every workspace that
// declares any, and its _runtime, with the messages its tenant holds. A
// tenant operator sees its own tenant's workspaces, a member only its own,
// a caller who sees every tenant all of them. The orphan pass above never lists a _ws/ name, so a
// channel whose workspace is gone (the sweeper's to drop) is listed nowhere.
func (s *Server) workspaceChannelDescriptors(ctx context.Context, ix statsIndex, tenantID string, all bool) ([]connector.ChannelDescriptor, error) {
	rows, err := s.store.WorkspaceListDeclaringChannels(ctx)
	if err != nil {
		return nil, err
	}
	// A member token sees only its own workspaces, as it sees only its own
	// runs: the rows name the owner run, its channels and their activity.
	p, pok := auth.PrincipalFromContext(ctx)
	var out []connector.ChannelDescriptor
	for _, row := range rows {
		if !all && row.TenantID != tenantID {
			continue
		}
		if !auth.OwnedRowVisible(p, pok, row.TenantID, row.UserID) {
			continue
		}
		add := func(name string, ch store.WorkspaceChannel, from string) {
			ws := &connector.ChannelWorkspace{
				ID: row.ID, Name: row.Name, State: string(row.State), OwnerRunID: row.OwnerRunID,
				Channel: name, From: from, Wake: ch.Wake,
				MaxPerMinute: ch.MaxPerMinute, MaxBytes: ch.MaxBytes, Schema: ch.Schema,
			}
			if all {
				ws.TenantID = row.TenantID
			}
			if from != store.WorkspaceChannelFromAgent {
				listen := ch.Listen == nil || *ch.Listen
				ws.Listen = &listen
			}
			desc := connector.ChannelDescriptor{
				Name: wsspec.StoredName(row.ID, name), Scope: string(store.MemoryScopeTenant),
				MaxMessages: ch.MaxMessages, DefaultTTL: ch.TTLSeconds,
				Source: connector.ChannelSourceWorkspace, Workspace: ws,
			}
			// Stored in the workspace's tenant, tenant scope: its keyspace is
			// that tenant's, whoever reads the listing.
			if st, ok := ix.forReader(desc.Name, row.TenantID, store.MemoryScopeTenant); ok {
				attachStats(&desc, st)
			}
			out = append(out, desc)
		}
		for name, ch := range *row.Channels {
			add(name, ch, ch.From)
		}
		// Every declaring workspace has _runtime, the runtime's notices: read
		// like a from-app channel that wakes (list_channels says the same).
		add(wsspec.RuntimeChannel, store.WorkspaceChannel{Wake: true}, "runtime")
	}
	return out, nil
}

func sortChannelDescriptors(out []connector.ChannelDescriptor) {
	// In-place insertion sort by Name. Channel counts are typically
	// small (~10s); avoiding the sort package keeps the call free of
	// heap allocations on a hot listing path.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].Name > out[j].Name; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
}

// StreamUserRunStates subscribes to the runstate.Bus and calls visit
// for every event matching the filter. Exits cleanly when ctx
// cancels (returning nil) or when visit returns ErrStopStreaming.
// Non-sentinel visit errors propagate.
//
// Each call holds one bus subscription for its lifetime — slow
// visitors that don't drain in time cause drops on the subscription's
// buffer (logged as DroppedEvents at unsubscribe).
func (s *Server) StreamUserRunStates(ctx context.Context, req connector.StreamUserRunStatesRequest, visit connector.RunStateVisitor) error {
	if s.runStateBus == nil {
		return connector.ErrRunStateStreamUnavailable
	}

	if err := connector.ValidateWalkLabels(req.Labels); err != nil {
		return err
	}

	statusSet := make(map[string]bool, len(req.Statuses))
	for _, st := range req.Statuses {
		if st != "" {
			statusSet[st] = true
		}
	}

	sub := s.runStateBus.Subscribe(req.UserID)
	defer sub.Close()
	// A token limited to certain agents is passed only the transitions of runs
	// in trees it could have started. The run's row decides, not the event's
	// own fields; the tree remembers each run, so a run's later transitions
	// cost no read.
	tree := s.runTree(ctx)

	for {
		select {
		case <-ctx.Done():
			return nil
		case evt, ok := <-sub.C:
			if !ok {
				return nil
			}
			// RFC L/N tenant isolation: a tenant principal sees only its own
			// tenant's run transitions. Filtered here (after the bus read, where
			// the runstate event still carries TenantID) so it also covers the
			// cluster-backplane path. Each transport sets TenantScoped from its
			// principal; it is off only for open mode, legacy and admin.
			if req.TenantScoped && evt.TenantID != req.TenantID {
				continue
			}
			if req.Agent != "" && evt.Agent != req.Agent {
				continue
			}
			// The walk's own run and the runs it stamped belong to the walk;
			// anything else is filtered out rather than passed through — a walk
			// view that also showed unrelated runs would not be a walk view.
			if !walkIDMatches(req.WalkID, evt.RunID, evt.ParentContext) {
				continue
			}
			if !labelsMatch(req.Labels, evt.ParentContext) {
				continue
			}
			// One run's direct children. A top-level run has no parent run
			// and never matches a non-empty filter.
			if req.ParentRunID != "" && evt.ParentRunID != req.ParentRunID {
				continue
			}
			if len(statusSet) > 0 && !statusSet[evt.Status] {
				continue
			}
			if !tree.Reaches(evt.RunID) {
				continue
			}
			if err := visit(runStateEventToConnector(evt)); err != nil {
				if errors.Is(err, connector.ErrStopStreaming) {
					return nil
				}
				return err
			}
		}
	}
}

// walkIDMatches reports whether an event belongs to the filtered walk.
//
// An empty filter matches everything — the whole-user stream is unchanged for
// every caller that does not ask for a walk. A walk's id IS its own run's id,
// and that run carries no parent context of its own, so it matches on runID:
// without it the walk's start, its pauses and its end never reached a stream
// filtered by the one handle a caller holds, though listing the walk shows
// that run. Any other run with NO parent context cannot belong to a walk, so it
// is EXCLUDED rather than passed through: a walk view that also showed
// unrelated runs would not be a walk view.
func walkIDMatches(want, runID string, pc *store.ParentContext) bool {
	if want == "" {
		return true
	}
	return runID == want || (pc != nil && pc.WalkID == want)
}

func runStateEventToConnector(e runstate.RunStateEvent) connector.RunStateEvent {
	ts := ""
	if !e.TS.IsZero() {
		ts = e.TS.UTC().Format(time.RFC3339)
	}
	return connector.RunStateEvent{
		RunID:         e.RunID,
		AgentID:       e.AgentID,
		Agent:         e.Agent,
		UserID:        e.UserID,
		ParentAgentID: e.ParentAgentID,
		ParentRunID:   e.ParentRunID,
		Status:        e.Status,
		StopReason:    e.StopReason,
		Error:         e.Error,
		TS:            ts,
		ParentContext: e.ParentContext,
		AwaitedState:  e.AwaitedState,
		AwaitedOn:     e.AwaitedOn,
		HoldExpiresAt: e.HoldExpiresAt,
	}
}

// statsIndex is ChannelStats by (message keyspace, channel). Stats are
// aggregated per tenant keyspace; joining them by channel name alone gave
// one tenant another tenant's counts for a channel of the same name.
type statsIndex map[string]store.ChannelStats

func newStatsIndex(stats []store.ChannelStats) statsIndex {
	ix := make(statsIndex, len(stats))
	for _, st := range stats {
		ix[st.TenantID+"\x00"+st.Channel] = st
	}
	return ix
}

// forKeyspace is one channel's stats in one keyspace.
func (ix statsIndex) forKeyspace(name, keyspace string) (store.ChannelStats, bool) {
	st, ok := ix[keyspace+"\x00"+name]
	return st, ok
}

// forReader is one channel's stats as a reader in tenant sees them: its own
// keyspace, and for a global channel the operator layer every tenant reads.
func (ix statsIndex) forReader(name, tenant string, scope store.MemoryScope) (store.ChannelStats, bool) {
	own, shared := store.ChannelReadTenants(tenant, scope)
	var parts []store.ChannelStats
	for _, k := range []string{own, shared} {
		if st, ok := ix.forKeyspace(name, k); ok {
			parts = append(parts, st)
		}
		if shared == own {
			break
		}
	}
	return sumStats(parts)
}

// acrossTenants is one channel's stats summed over every keyspace, for a
// caller who sees them all.
func (ix statsIndex) acrossTenants(name string) (store.ChannelStats, bool) {
	var parts []store.ChannelStats
	for _, st := range ix {
		if st.Channel == name {
			parts = append(parts, st)
		}
	}
	return sumStats(parts)
}

// sumStats folds several keyspaces' stats for one channel into one.
func sumStats(parts []store.ChannelStats) (store.ChannelStats, bool) {
	if len(parts) == 0 {
		return store.ChannelStats{}, false
	}
	out := parts[0]
	out.TenantID = ""
	for _, st := range parts[1:] {
		out.MessageCount += st.MessageCount
		out.Held += st.Held
		out.AwaitingHooks += st.AwaitingHooks
		if !st.OldestVisibleAt.IsZero() && (out.OldestVisibleAt.IsZero() || st.OldestVisibleAt.Before(out.OldestVisibleAt)) {
			out.OldestVisibleAt = st.OldestVisibleAt
		}
		if st.NewestVisibleAt.After(out.NewestVisibleAt) {
			out.NewestVisibleAt = st.NewestVisibleAt
		}
	}
	return out, true
}

// runtimeStats is a runtime channel's stats for the lister: an admin sees a
// global channel's every layer, anyone else what its owner's readers see.
func (ix statsIndex) runtimeStats(r store.ChannelRow, all bool) (store.ChannelStats, bool) {
	if all && store.MemoryScope(r.Scope) == store.MemoryScopeGlobal {
		return ix.acrossTenants(r.Name)
	}
	return ix.forReader(r.Name, r.TenantID, store.MemoryScope(r.Scope))
}

// channelWebhooksWithoutParams is an operator yaml channel's webhooks as a
// tenant operator sees them: which webhooks it delivers to, never the values
// the operator bound. A param fills a URL's path or query, the part of an
// endpoint a tenant operator is not shown for a yaml hook either (it may
// carry an expanded ${LOOMCYCLE_*} value).
func channelWebhooksWithoutParams(ws []config.ChannelWebhook) []config.ChannelWebhook {
	if len(ws) == 0 {
		return nil
	}
	out := make([]config.ChannelWebhook, len(ws))
	for i, w := range ws {
		out[i] = config.ChannelWebhook{Name: w.Name}
	}
	return out
}

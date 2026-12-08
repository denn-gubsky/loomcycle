package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluidfeed"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// SurfaceFeedChannels resolves a channel a surface's feed reads, with the
// calling run's authority (Channel.ResolveReadable).
type SurfaceFeedChannels interface {
	ResolveReadable(ctx context.Context, name string) (string, store.MemoryScope, string, error)
}

// SurfaceWaker wakes the feed runner when a surface's feeds change.
type SurfaceWaker interface {
	Notify(channel string)
}

// prepareFeeds checks a feed set the agent sent and resolves each feed's
// source: a channel as the run may read it (RFC HR §3.4, Authority), a
// route only when row's workspace holds it (§3.3), so a route feed reaches
// no host its workspace could not. Nothing is stored: open checks the feeds
// before it starts anything.
func (s *Surface) prepareFeeds(ctx context.Context, row store.WorkspaceRow, raw json.RawMessage) (map[string]fluid.StoredFeed, tools.Result, bool) {
	if s.Channels == nil {
		return nil, workspaceRefusal("feeds_off", "this runtime runs no surface feeds"), false
	}
	feeds, err := fluid.ParseFeeds(raw, fluid.FeedOptions{MaxFeeds: s.Config.MaxFeeds, MinIntervalS: s.Config.FeedMinIntervalS})
	if err != nil {
		return nil, dataRefusal(err), false
	}
	missing, refusal, ok := s.unresolvedFeedRoutes(ctx, row, feeds)
	if !ok {
		return nil, refusal, false
	}
	out := make(map[string]fluid.StoredFeed, len(feeds))
	for name, f := range feeds {
		if f.Polls() {
			if !slices.Contains(row.Egress, f.Route) {
				return nil, workspaceRefusal("no_route", fmt.Sprintf("feed %s: workspace %q holds no route %q; a route feed uses only the routes its workspace was opened with", name, row.Name, f.Route)), false
			}
			if reason, ok := missing[f.Route]; ok {
				return nil, workspaceRefusal("no_route", fmt.Sprintf("feed %s: %s", name, reason)), false
			}
			out[name] = fluid.StoredFeed{Feed: f, Source: fluid.FeedSource{Route: f.Route}}
			continue
		}
		stored, scope, scopeID, err := s.Channels.ResolveReadable(ctx, f.Channel)
		if err != nil {
			return nil, workspaceRefusal("not_granted", fmt.Sprintf("feed %s: channel %q: %v", name, f.Channel, err)), false
		}
		out[name] = fluid.StoredFeed{Feed: f, Source: fluid.FeedSource{Channel: stored, Scope: string(scope), ScopeID: scopeID}}
	}
	return out, tools.Result{}, true
}

// unresolvedFeedRoutes is, for the routes feeds poll that row holds, why
// each that reaches no route now does not (G43): a feed on a name that
// reaches nothing is refused at declaration, with the reason its every
// fetch would fail with, rather than stored to fail later. It asks the
// resolution the feed's requests go through (Manager.UnresolvedRoutes).
func (s *Surface) unresolvedFeedRoutes(ctx context.Context, row store.WorkspaceRow, feeds map[string]fluid.Feed) (map[string]string, tools.Result, bool) {
	var names []string
	for _, f := range feeds {
		if f.Polls() && slices.Contains(row.Egress, f.Route) && !slices.Contains(names, f.Route) {
			names = append(names, f.Route)
		}
	}
	if len(names) == 0 || s.Workspace == nil || s.Workspace.Manager == nil {
		return nil, tools.Result{}, true
	}
	missing, err := s.Workspace.Manager.UnresolvedRoutes(ctx, row.TenantID, row.OwnerKind == store.WorkspaceOwnerPrincipal, names)
	if err != nil {
		return nil, workspaceRefusal("failed", "the feeds' routes could not be checked: "+err.Error()), false
	}
	return missing, tools.Result{}, true
}

// mergeFeeds is the stored set next makes of cur: a feed declared again as
// it was, on the same channel, keeps where it has read to, so declaring the
// same set twice replays nothing and loses no failure count.
func mergeFeeds(cur fluid.StoredFeeds, next map[string]fluid.StoredFeed) fluid.StoredFeeds {
	out := fluid.StoredFeeds{Rev: cur.Rev + 1, Feeds: make(map[string]fluid.StoredFeed, len(next))}
	for name, f := range next {
		if old, ok := cur.Feeds[name]; ok && old.Source == f.Source && reflect.DeepEqual(feedAsJSON(old.Feed), feedAsJSON(f.Feed)) {
			f.Cursor, f.Started, f.Fails, f.Noted = old.Cursor, old.Started, old.Fails, old.Noted
		}
		out.Feeds[name] = f
	}
	return out
}

// feedAsJSON is a feed as JSON values, so two declarations compare by what
// they say rather than by how their pick was spelled.
func feedAsJSON(f fluid.Feed) any {
	b, _ := json.Marshal(f)
	var v any
	_ = json.Unmarshal(b, &v)
	return v
}

// writeFeeds stores next as the surface's feeds by compare-and-set,
// re-reading the surface after a loss (the feed runner moves cursors in the
// same column). An empty set clears the column, which ends the feeds.
func (s *Surface) writeFeeds(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, next map[string]fluid.StoredFeed) (store.WorkspaceExposure, tools.Result, bool) {
	for attempt := 1; ; attempt++ {
		var raw []byte
		if exp.FluidFeeds != nil {
			raw = []byte(*exp.FluidFeeds)
		}
		cur, err := fluid.ParseStoredFeeds(raw)
		if err != nil {
			return exp, workspaceRefusal("internal", "the surface's stored feeds are unreadable: "+err.Error()), false
		}
		var to *string
		if len(next) > 0 {
			b, err := json.Marshal(mergeFeeds(cur, next))
			if err != nil {
				return exp, workspaceRefusal("internal", err.Error()), false
			}
			text := string(b)
			to = &text
		}
		won, err := s.Store.WorkspaceExposureSetFeeds(ctx, row.TenantID, exp.ID, exp.FluidFeeds, to)
		if err != nil {
			return exp, workspaceError(err, row.Name), false
		}
		if won {
			exp.FluidFeeds = to
			return exp, tools.Result{}, true
		}
		if attempt >= surfaceDataAttempts {
			return exp, workspaceRefusal("conflict", "the surface's feeds kept changing while this write was made: retry"), false
		}
		again, live, err := s.liveSurface(ctx, row)
		if err != nil {
			return exp, workspaceError(err, row.Name), false
		}
		if !live || again.ID != exp.ID {
			return exp, workspaceRefusal("not_found", fmt.Sprintf("workspace %q no longer shows the surface this write was made for", row.Name)), false
		}
		exp = again
	}
}

// wakeFeeds tells the feed runner, on whichever replica holds the
// surface's lease, that its feeds changed.
func (s *Surface) wakeFeeds(id string) {
	if s.Bus == nil {
		return
	}
	s.Bus.Notify(fluidfeed.ScanKey)
	s.Bus.Notify(fluidfeed.ChangedKey(id))
}

// feeds is op=feeds: the surface's feeds replaced as a whole (RFC HR D14),
// {} removing them. The status of a feed no longer declared leaves the data
// model with it; the values it wrote stay until the agent changes them.
func (s *Surface) feeds(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, raw json.RawMessage) tools.Result {
	if len(raw) == 0 {
		return workspaceRefusal("invalid_argument", "feeds needs feeds: an object of names to feeds, {} to remove them")
	}
	next, refusal, ok := s.prepareFeeds(ctx, row, raw)
	if !ok {
		return refusal
	}
	exp, refusal, ok = s.writeFeeds(ctx, row, exp, next)
	if !ok {
		return refusal
	}
	s.wakeFeeds(exp.ID)
	if refusal, ok := s.pruneFeedStatus(ctx, row, exp, next); !ok {
		class, detail := refusalParts(refusal)
		return workspaceRefusal(class, detail+" (the feeds were set; a removed feed's status may stay in the data)")
	}
	return workspaceOK(map[string]any{"workspace": row.Name, "feeds": feedNames(next)})
}

// pruneFeedStatus removes from the data model the status of every feed not
// in keep. It writes only when there is one to remove.
func (s *Surface) pruneFeedStatus(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, keep map[string]fluid.StoredFeed) (tools.Result, bool) {
	names := make(map[string]bool, len(keep))
	for name := range keep {
		names[name] = true
	}
	opt := fluid.DataOptions{MaxBytes: s.Config.MaxDataBytes}
	cur, refusal, ok := readData(exp)
	if !ok {
		return refusal, false
	}
	if _, changed, err := fluid.PruneFeedStatus(cur, names, opt); err != nil || !changed {
		return tools.Result{}, true
	}
	_, refusal, ok = s.writeData(ctx, row, exp, func(cur fluid.Data) (fluid.Data, tools.Result, bool) {
		next, _, err := fluid.PruneFeedStatus(cur, names, opt)
		if err != nil {
			return fluid.Data{}, dataRefusal(err), false
		}
		return next, tools.Result{}, true
	})
	return refusal, ok
}

func feedNames(feeds map[string]fluid.StoredFeed) []string {
	names := make([]string, 0, len(feeds))
	for name := range feeds {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

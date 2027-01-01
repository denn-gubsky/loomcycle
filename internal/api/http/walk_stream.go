package http

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/runstate"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/walkaccess"
)

const (
	// walkStreamBuffer is how many events a stream of walks may fall behind
	// before it loses some. An operator's carries a whole tenant, where a
	// user's stream (64) carries one person's runs.
	walkStreamBuffer = 1024

	// A change in a walk is followed by two looks at who it needs. The first
	// waits so that a burst costs one read. A run's question is announced
	// before its row exists, so a look can come too early; the second is for
	// that.
	walkNeedsFirstLook  = 200 * time.Millisecond
	walkNeedsSecondLook = 2 * time.Second
	// walkNeedsBatch bounds the walks one look reads, so that one crowded
	// batch does not make many walks' answers partial.
	walkNeedsBatch = 10

	// walkStreamAccessTTL is how long a stream trusts the rules it was opened
	// with: a colleague's walk stops within this, and the rule cache's few
	// seconds, of the rule or the group membership being taken away (RFC JQ).
	walkStreamAccessTTL = 30 * time.Second
)

// StreamWalks is the run-state stream of many team walks: every transition of
// a matching walk's own run and of the runs in it. The one implementation
// behind GET /v1/walks/stream, the gRPC StreamWalks and MCP stream_walks, so
// who sees what is decided here, by the listing's rule (listWalks): one's own
// walks, and the labelled ones a rule grants, without their content.
func (s *Server) StreamWalks(ctx context.Context, req connector.WalkStreamRequest, visit connector.WalkStreamVisitor) error {
	return s.streamWalks(ctx, req, visit, walkStreamAccessTTL, s.currentRules)
}

// currentRules is p with the access rules as they stand now.
func (s *Server) currentRules(ctx context.Context, p auth.Principal) (auth.Principal, error) {
	if s.aclResolver == nil {
		return p, nil
	}
	return s.aclResolver.Resolve(ctx, p)
}

// streamWalks is StreamWalks with its re-check's interval and source, which a
// test sets.
func (s *Server) streamWalks(ctx context.Context, req connector.WalkStreamRequest, visit connector.WalkStreamVisitor,
	accessTTL time.Duration, rules func(context.Context, auth.Principal) (auth.Principal, error)) error {
	if s.runStateBus == nil {
		return connector.ErrRunStateStreamUnavailable
	}
	if err := connector.ValidateWalkLabels(req.Labels); err != nil {
		return err
	}
	tenant, all := s.principalTenantScope(ctx, req.Tenant)
	p, ok := auth.PrincipalFromContext(ctx)
	w := &walkStream{s: s, req: req, visit: visit, tree: s.runTree(ctx), teams: map[string]string{}, looks: map[string][]time.Time{}, told: map[string]string{},
		own: auth.OwnRowsOnly(p, ok), userID: p.Subject, accessTTL: accessTTL, rules: rules}
	w.allow(p)
	// Judged before an event takes a place in the buffer, so a busy tenant's
	// other runs cannot push a walk's out of it. A colleague's run is judged by
	// its labels alone here, under the bus's lock; event asks the rules.
	sub := s.runStateBus.SubscribeMatching("", walkStreamBuffer, func(e runstate.RunStateEvent) bool {
		switch {
		case !all && e.TenantID != tenant, w.own && !w.maybeShown(e):
			return false
		case !labelsMatch(req.Labels, e.ParentContext):
			return false
		case store.WalkTeam(e.AgentID) != "":
			return true
		}
		return e.ParentContext != nil && e.ParentContext.WalkID != ""
	})
	defer sub.Close()

	err := w.run(ctx, sub)
	if errors.Is(err, connector.ErrStopStreaming) {
		return nil
	}
	return err
}

// labelsMatch reports whether a run carries every one of want. Every run in a
// walk carries the walk's labels, so this needs no read.
func labelsMatch(want map[string]string, pc *store.ParentContext) bool {
	for name, value := range want {
		if pc == nil {
			return false
		}
		if got, ok := pc.Labels[name]; !ok || got != value {
			return false
		}
	}
	return true
}

// walkStream is one open StreamWalks. Used by its own goroutine only.
type walkStream struct {
	s     *Server
	req   connector.WalkStreamRequest
	visit connector.WalkStreamVisitor
	tree  *auth.RunTree

	teams map[string]string      // walk run id -> its team
	looks map[string][]time.Time // walk run id -> when to look at who it needs
	told  map[string]string      // walk run id -> the needs_person last sent

	// own: the caller reads only its own walks (userID's), and the labelled
	// ones its rules grant. caller holds the rules as last read, every
	// accessTTL. own, userID and orLabels, what the rules name, are read on the
	// publishers' goroutines too.
	own       bool
	userID    string
	caller    auth.Principal
	accessTTL time.Duration
	rules     func(context.Context, auth.Principal) (auth.Principal, error)
	orLabels  atomic.Pointer[[]store.WalkLabelMatch]
}

// allow makes p, with the rules it holds, the caller the stream serves.
func (w *walkStream) allow(p auth.Principal) {
	w.caller = p
	f := store.WalkFilter{UserID: p.Subject}
	walkaccess.Widen(auth.WithPrincipal(context.Background(), p), &f)
	w.orLabels.Store(&f.OrLabels)
}

// maybeShown reports whether the caller may see the run of e: its own, or one
// with a label its rules name. Wider than the rules, never narrower.
func (w *walkStream) maybeShown(e runstate.RunStateEvent) bool {
	if w.userID == "" {
		return false
	}
	if e.UserID == w.userID {
		return true
	}
	if e.ParentContext == nil {
		return false
	}
	for _, l := range *w.orLabels.Load() {
		if v, ok := e.ParentContext.Labels[l.Name]; ok && (l.Value == "" || l.Value == v) || l.Name == "" && len(e.ParentContext.Labels) > 0 {
			return true
		}
	}
	return false
}

// view says what the caller may see of run under the rules last read.
func (w *walkStream) view(ctx context.Context, run store.Run) walkaccess.View {
	if !w.own {
		return walkaccess.Full
	}
	return walkaccess.Of(auth.WithPrincipal(ctx, w.caller), run)
}

// recheck reads the caller's rules again. When they cannot be read it keeps
// none, so only the caller's own walks are sent until a later re-check reads
// them.
func (w *walkStream) recheck(ctx context.Context) {
	p, err := w.rules(ctx, w.caller)
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "walk stream: the caller's access rules could not be read again; only its own walks are sent", "err", err)
		}
		p = w.caller
		p.Effective = nil
	}
	w.allow(p)
}

func (w *walkStream) run(ctx context.Context, sub *runstate.Subscription) error {
	// Subscribed already: a client that lists after this frame misses nothing.
	if err := w.visit(connector.WalkStreamFrame{Open: true}); err != nil {
		return err
	}
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	var recheck <-chan time.Time
	if w.own {
		t := time.NewTicker(w.accessTTL)
		defer t.Stop()
		recheck = t.C
	}
	for {
		if next, ok := w.nextLook(); ok {
			timer.Reset(max(0, time.Until(next)))
		} else {
			timer.Stop()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-recheck:
			w.recheck(ctx)
		case <-timer.C:
			if err := w.look(ctx); err != nil {
				return err
			}
		case evt, ok := <-sub.C:
			if !ok {
				return nil
			}
			if evt.Lost > 0 {
				if err := w.gap(evt.Lost); err != nil {
					return err
				}
				continue
			}
			if err := w.event(ctx, evt); err != nil {
				return err
			}
			if lost := sub.TakeLost(); lost > 0 {
				if err := w.gap(lost); err != nil {
					return err
				}
			}
		}
	}
}

// gap tells the client to list again. What it was told of who is needed no
// longer counts, since the change that made it wrong may be among the lost.
func (w *walkStream) gap(lost int64) error {
	clear(w.told)
	return w.visit(connector.WalkStreamFrame{Lost: lost})
}

func (w *walkStream) event(ctx context.Context, evt runstate.RunStateEvent) error {
	// The walk the run is, and the walk it is in.
	ownTeam, inWalk := store.WalkTeam(evt.AgentID), ""
	if evt.ParentContext != nil {
		inWalk = evt.ParentContext.WalkID
	}
	isWalk := ownTeam != ""
	if isWalk && !w.teamMatches(ownTeam) {
		ownTeam = ""
	}
	if inWalk != "" && !w.teamMatches(w.teamOf(ctx, inWalk)) {
		inWalk = ""
	}
	if ownTeam == "" && inWalk == "" {
		return nil
	}
	view := w.view(ctx, store.Run{ID: evt.RunID, AgentID: evt.AgentID, UserID: evt.UserID, TenantID: evt.TenantID, ParentContext: evt.ParentContext})
	if view == walkaccess.Hidden || !w.tree.Reaches(evt.RunID) {
		return nil
	}
	if ownTeam != "" {
		if evt.Status == string(store.RunRunning) {
			w.lookAt(evt.RunID)
		} else { // its end says that nobody is needed
			delete(w.looks, evt.RunID)
			delete(w.told, evt.RunID)
		}
	}
	if inWalk != "" {
		w.lookAt(inWalk)
	}
	if w.req.WalksOnly && ownTeam == "" {
		return nil
	}
	out := runStateEventToConnector(evt)
	if view != walkaccess.Full {
		out.Withhold()
	}
	return w.visit(connector.WalkStreamFrame{Event: &out})
}

func (w *walkStream) teamMatches(team string) bool { return w.req.Team == "" || team == w.req.Team }

// teamOf is the team of the walk with this run id, "" when it cannot be read.
// Read once per walk, and only for a stream narrowed to a team.
func (w *walkStream) teamOf(ctx context.Context, walkID string) string {
	if w.req.Team == "" {
		return ""
	}
	team, ok := w.teams[walkID]
	if !ok && w.s.store != nil {
		run, err := w.s.store.GetRun(ctx, walkID)
		if err != nil {
			slog.WarnContext(ctx, "walk stream: reading a run's walk failed; its events are left out", "walk_id", walkID, "err", err)
			return ""
		}
		team = store.WalkTeam(run.AgentID)
		w.teams[walkID] = team
	}
	return team
}

// lookAt plans the looks that follow a change. A look already planned stays:
// a walk that never goes quiet is still looked at.
func (w *walkStream) lookAt(walkID string) {
	now := time.Now()
	first := now.Add(walkNeedsFirstLook)
	if l := w.looks[walkID]; len(l) == 2 {
		first = l[0]
	}
	w.looks[walkID] = []time.Time{first, now.Add(walkNeedsSecondLook)}
}

func (w *walkStream) nextLook() (time.Time, bool) {
	var next time.Time
	for _, l := range w.looks {
		if next.IsZero() || l[0].Before(next) {
			next = l[0]
		}
	}
	return next, !next.IsZero()
}

// look reads who the due walks need and sends the row of each walk whose
// answer changed.
func (w *walkStream) look(ctx context.Context) error {
	now := time.Now()
	var due []string
	for id, l := range w.looks {
		if l[0].After(now) {
			continue
		}
		due = append(due, id)
		if len(l) > 1 {
			w.looks[id] = l[1:]
		} else {
			delete(w.looks, id)
		}
	}
	if w.s.store == nil {
		return nil
	}
	slices.Sort(due)
	for batch := range slices.Chunk(due, walkNeedsBatch) {
		var walks []store.Run
		for _, id := range batch {
			run, err := w.s.store.GetRun(ctx, id)
			if err != nil {
				slog.WarnContext(ctx, "walk stream: reading a walk failed", "walk_id", id, "err", err)
				continue
			}
			// An ended walk's own event says so, and that nobody is needed.
			if run.Status == store.RunRunning && w.view(ctx, run) != walkaccess.Hidden && w.tree.ReachesKnown(runLink(run)) {
				walks = append(walks, run)
			}
		}
		needs := awaited.PersonNeededBy(ctx, w.s.store, walks...)
		for _, run := range walks {
			n := needs[run.ID]
			if n == nil {
				n = &awaited.PersonNeeded{} // said, where absent would say nothing
			}
			key, _ := json.Marshal(n)
			if w.told[run.ID] == string(key) {
				continue
			}
			w.told[run.ID] = string(key)
			evt := runStateEventToConnector(runstate.RunStateEvent{
				RunID: run.ID, AgentID: run.AgentID, Agent: run.Agent, UserID: run.UserID, ParentAgentID: run.ParentAgentID, ParentRunID: run.ParentRunID,
				Status: string(run.Status), TS: time.Now().UTC(), ParentContext: run.ParentContext,
			})
			// A "running" event with no wait says the run's wait is over.
			evt.AwaitedState, evt.AwaitedOn = awaited.ForRun(ctx, w.s.store, run.ID)
			evt.NeedsPerson = n
			if w.view(ctx, run) != walkaccess.Full {
				evt.Withhold()
			}
			if err := w.visit(connector.WalkStreamFrame{Event: &evt}); err != nil {
				return err
			}
		}
	}
	return nil
}

// handleStreamWalks serves GET /v1/walks/stream, server-sent events:
//
//   - ?label=name:value (repeated, all must match), ?team=, ?tenant= (admin
//     only), as the listing takes them.
//   - ?walks_only=true: the walks' own rows only.
//
// `stream_open` comes first, then `run_state` per transition. `stream_gap`
// says events were lost: list the walks again.
func (s *Server) handleStreamWalks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	labels, err := connector.ParseWalkLabels(q["label"])
	if err == nil {
		err = connector.ValidateWalkLabels(labels)
	}
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_filter", err.Error())
		return
	}
	req := connector.WalkStreamRequest{Labels: labels, Team: strings.TrimSpace(q.Get("team")), Tenant: q.Get("tenant")}
	switch v := q.Get("walks_only"); v {
	case "", "false":
	case "true":
		req.WalksOnly = true
	default:
		writeJSONError(w, http.StatusBadRequest, "invalid_filter", "walks_only must be true or false")
		return
	}
	if s.runStateBus == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "stream_unavailable", "run-state bus not configured")
		return
	}
	stream, ok := newSSE(w)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "sse_not_supported", "response writer does not support streaming")
		return
	}
	stream.start()
	ctx, cancel := context.WithTimeout(r.Context(), streamMaxLifetime)
	defer cancel()
	stream.startKeepalive(ctx, streamKeepaliveInterval)
	defer stream.end()

	_ = s.StreamWalks(ctx, req, func(f connector.WalkStreamFrame) error {
		switch {
		case f.Open:
			stream.sendRaw("stream_open", map[string]any{
				// Echoed so a client can tell a filter that matches nothing
				// from one the server did not understand.
				"filter_labels": req.Labels, "filter_team": req.Team, "walks_only": req.WalksOnly,
				"keepalive_interval": int(streamKeepaliveInterval.Seconds()),
			})
		case f.Event != nil:
			stream.sendRaw("run_state", f.Event)
		default:
			stream.sendRaw("stream_gap", map[string]any{"lost": f.Lost})
		}
		return nil
	})
}

package http

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/walkaccess"
)

// listWalks reads one page of team walks for the principal on ctx: walks' own
// runs, newest first. Shared by GET /v1/walks and the connector's ListWalks
// (MCP list_walks), so both apply one gate.
//
// Who sees a walk is the single-run read's rule: a tenant operator sees every
// walk of its tenant, any other person the walks they started, and a token
// limited to certain agents those in trees it could have started. A rule that
// grants `read walk:<label>/<value>` adds the walks that carry the label, as
// rows without their content (walkaccess). A label alone never widens it:
// whoever starts a walk may write any label.
func (s *Server) listWalks(ctx context.Context, f connector.WalkFilter) ([]store.Run, string, error) {
	sf, limit, err := f.ForStore()
	if err != nil {
		return nil, "", err
	}
	tenant, all := s.principalTenantScope(ctx, f.Tenant)
	if !all {
		sf.TenantID = tenant
	}
	if p, ok := auth.PrincipalFromContext(ctx); auth.OwnRowsOnly(p, ok) {
		if p.Subject == "" {
			return nil, "", nil // it started nothing it could be told by
		}
		sf.UserID = p.Subject
		walkaccess.Widen(ctx, &sf)
	}
	tree := s.runTree(ctx)
	// Asked of every row: the store reads tenant "" as every tenant.
	return store.CollectWalks(ctx, s.store, sf, func(r store.Run) bool {
		return walkaccess.Of(ctx, r) != walkaccess.Hidden && tree.ReachesKnown(runLink(r))
	}, limit, f.Cursor)
}

// handleListWalks serves GET /v1/walks: team walks, newest first, a page at a
// time.
//
//   - ?label=name:value, repeated: a walk that has every one of them.
//   - ?board_chunk_id=: the walks started on that Document chunk, with
//     ?board_scope= (agent, user or tenant) to name the chunk's scope too.
//   - ?team=, ?status= (repeated, any of them), ?tenant= (admin only).
//   - ?limit= (1..100, default 50), ?cursor= (the previous page's next_cursor).
//
// A row is any run listing's, with the walk's `team`, the `terminal` it
// reached, and its `team_progress`; its labels are in parent_context. The final
// text is left out: read the run for it.
func (s *Server) handleListWalks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	labels, err := connector.ParseWalkLabels(q["label"])
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_filter", err.Error())
		return
	}
	f := connector.WalkFilter{Team: q.Get("team"), Labels: labels, Statuses: splitQueryList(q["status"]),
		BoardChunkID: q.Get("board_chunk_id"), BoardScope: q.Get("board_scope"), Tenant: q.Get("tenant"), Cursor: q.Get("cursor")}
	if v := q.Get("limit"); v != "" {
		if f.Limit, err = strconv.Atoi(v); err != nil || f.Limit == 0 {
			f.Limit = -1 // refused below, with the bounds
		}
	}
	if s.store == nil {
		writeJSONError(w, http.StatusNotFound, "no_store", "listing walks requires persistence (no store configured)")
		return
	}
	runs, next, err := s.listWalks(r.Context(), f)
	switch {
	case errors.Is(err, connector.ErrInvalidWalkFilter):
		writeJSONError(w, http.StatusBadRequest, "invalid_filter", err.Error())
		return
	case errors.Is(err, store.ErrInvalidRunCursor):
		writeJSONError(w, http.StatusBadRequest, "invalid_cursor", "cursor must be a next_cursor this endpoint returned")
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]agentResponse, 0, len(runs))
	needs, pos := awaited.PersonNeededBy(r.Context(), s.store, runs...), s.walkQueuePositions(r.Context(), runs)
	for _, run := range runs {
		a := runToAgentResponse(run, s.RunLive(run.AgentID, run.ID))
		a.Team, a.Terminal = store.WalkTeam(run.AgentID), connector.WalkTerminal(run.Result)
		a.TeamProgress, a.NeedsPerson = s.TeamProgress(r.Context(), run), needs[run.ID]
		if pos[run.ID] > 0 {
			a.QueuePosition, a.QueueReason = pos[run.ID], connector.QueueReasonWalkLimit
		}
		if walkaccess.Of(r.Context(), run) != walkaccess.Full {
			a.withhold()
		}
		out = append(out, a)
	}
	fillAwaitedStateForRunning(r.Context(), s.store, out)
	writeJSON(w, http.StatusOK, map[string]any{"walks": out, "next_cursor": next})
}

// ListWalks is the connector side of GET /v1/walks, through the same gate and
// with the same rows.
func (s *Server) ListWalks(ctx context.Context, f connector.WalkFilter) (connector.WalkRuns, error) {
	if s.store == nil {
		return connector.WalkRuns{}, errors.New("list_walks requires persistence (no Store configured)")
	}
	runs, next, err := s.listWalks(ctx, f)
	if err != nil {
		return connector.WalkRuns{}, err
	}
	out := make([]connector.Run, 0, len(runs))
	needs, pos := awaited.PersonNeededBy(ctx, s.store, runs...), s.walkQueuePositions(ctx, runs)
	for _, r := range runs {
		c := storeRunToConnector(r)
		c.Team, c.Terminal = store.WalkTeam(r.AgentID), connector.WalkTerminal(r.Result)
		c.TeamProgress, c.NeedsPerson = s.TeamProgress(ctx, r), needs[r.ID]
		if r.Status == store.RunRunning {
			c.AwaitedState, c.AwaitedOn = awaited.ForRun(ctx, s.store, r.ID)
		}
		if pos[r.ID] > 0 {
			c.QueuePosition, c.QueueReason = pos[r.ID], connector.QueueReasonWalkLimit
		}
		if walkaccess.Of(ctx, r) != walkaccess.Full {
			c.Withhold()
		}
		out = append(out, c)
	}
	return connector.WalkRuns{Runs: out, NextCursor: next}, nil
}

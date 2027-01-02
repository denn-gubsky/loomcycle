package http

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// listEventsResponse is the wire shape of GET /v1/_events.
//
// The next page starts at next_cursor, which is absent on the last one. A page
// asked for with a cursor is not counted and has no total and no offset. On the
// others total stops at 10,000, and total_capped says that it did.
type listEventsResponse struct {
	Events      []wireEvent `json:"events"`
	Total       *int64      `json:"total,omitempty"`
	TotalCapped bool        `json:"total_capped,omitempty"`
	Limit       int         `json:"limit"`
	Offset      *int        `json:"offset,omitempty"`
	NextCursor  string      `json:"next_cursor,omitempty"`
}

// wireEvent decouples the on-the-wire shape from the store row. We
// keep payload as raw json.RawMessage so the UI can re-decode it the
// same way the transcript endpoint does, without server-side
// re-marshalling.
type wireEvent struct {
	Seq       int64           `json:"seq"`
	SessionID string          `json:"session_id"`
	RunID     string          `json:"run_id"`
	Timestamp time.Time       `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// handleListEvents serves GET /v1/_events?type=X&from=Y&to=Z&limit=N&cursor=C
// — paginated cross-session event log for the v0.8.21 Audit view.
// Bearer-authed admin surface.
//
// Filter params (all optional):
//
//	type=tool_call      exact match on event.type
//	from=RFC3339        ts >= from
//	to=RFC3339          ts <= to
//	limit=50            page size (clamped to 1..500, default 50)
//	cursor=C            the next_cursor of an earlier page, with the same filters
//	offset=0            rows to skip; the older paging, not with cursor
//
// Returns 503 when the server boots without a store.
func (s *Server) handleListEvents(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable",
			"store not configured; event audit requires a persistent store")
		return
	}
	q := r.URL.Query()

	var filter store.EventFilter
	filter.Type = q.Get("type")

	if v := q.Get("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request",
				"from must be RFC3339: "+err.Error())
			return
		}
		filter.From = t
	}
	if v := q.Get("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request",
				"to must be RFC3339: "+err.Error())
			return
		}
		filter.To = t
	}

	limit := 50
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeJSONError(w, http.StatusBadRequest, "bad_request",
				"limit must be a positive integer")
			return
		}
		limit = min(n, store.MaxListLimit)
	}
	filter.Cursor, filter.MaxTotal = q.Get("cursor"), store.ListTotalCap
	offset := 0
	if v := q.Get("offset"); v != "" {
		if filter.Cursor != "" {
			writeJSONError(w, http.StatusBadRequest, "bad_request",
				"cursor and offset cannot be combined")
			return
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeJSONError(w, http.StatusBadRequest, "bad_request",
				"offset must be a non-negative integer")
			return
		}
		offset = n
	}

	// RFC AS: tenant-scope the audit. admin / legacy / open see all (honoring an
	// optional ?tenant= focus); a substrate:tenant principal sees only its own
	// tenant's events (ListEvents filters via the owning session's tenant).
	if tenantID, all := s.principalTenantScope(r.Context(), q.Get("tenant")); !all {
		filter.TenantID = tenantID
	}
	// Every event is part of some run's transcript, and a member (the member
	// path admits it here) reads only its own conversations: its view holds
	// only its own sessions' events. A member with no subject has none.
	if p, ok := auth.PrincipalFromContext(r.Context()); auth.OwnRowsOnly(p, ok) {
		if p.Subject == "" {
			writeJSON(w, http.StatusOK, listEventsResponse{Events: []wireEvent{}, Total: new(int64), Limit: limit, Offset: &offset})
			return
		}
		filter.UserID = p.Subject
	}

	// One more than the page shows that another follows.
	events, total, err := s.store.ListEvents(r.Context(), filter, limit+1, offset)
	if errors.Is(err, store.ErrInvalidListCursor) {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	resp := listEventsResponse{Limit: limit}
	if len(events) > limit {
		events = events[:limit]
		resp.NextCursor = store.EncodeEventCursor(events[limit-1])
	}
	resp.Events = make([]wireEvent, 0, len(events))
	if filter.Cursor == "" {
		shown, capped := store.CapTotal(total)
		resp.Total, resp.TotalCapped, resp.Offset = &shown, capped, &offset
	}
	for _, ev := range events {
		resp.Events = append(resp.Events, wireEvent{
			Seq:       ev.Seq,
			SessionID: ev.SessionID,
			RunID:     ev.RunID,
			Timestamp: ev.Timestamp,
			Type:      ev.Type,
			Payload:   json.RawMessage(ev.Payload),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

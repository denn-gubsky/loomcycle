package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// workspacechannels_view.go — a workspace's own channel's messages, for the
// person who sees the workspace on the Channels page.
//
// A workspace's channel n is stored as "_ws/<id>/n", and every channel
// surface refuses that name: only the run that opened the workspace and the
// workspace's application read and write it. This route is the read-only way
// in from outside, as teamchannels_view.go is for a team's own channels. It
// never takes the stored name: the channel is addressed by its workspace's id
// and its name in the workspace, and the workspace is read from its row, under
// the same rule the channel listing applies to the row (auth.OwnedRowVisible).
// It peeks: nothing here acks, consumes or moves a cursor.

// errWorkspaceChannelNotFound answers every channel this route will not show:
// no such workspace, one the caller may not see, one in another tenant, a
// workspace that declares no channels or not this one. One answer for all, so
// the route is no oracle for another user's workspaces.
var errWorkspaceChannelNotFound = errors.New("no such workspace channel")

// Bounds of a page, as the channel peek routes have them.
const (
	workspaceChannelPeekDefault = 20
	workspaceChannelPeekMax     = 100
)

// PeekWorkspaceChannel reads up to limit messages of workspace id's channel
// name, oldest first after fromCursor ("" or cur_0: the oldest kept), and the
// cursor of the next page ("" when this page is the last).
func (s *Server) PeekWorkspaceChannel(ctx context.Context, id, name, fromCursor string, limit int) (connector.WorkspaceChannelPeekResult, error) {
	if s.store == nil {
		return connector.WorkspaceChannelPeekResult{}, fmt.Errorf("a workspace's channels need a store to be read from")
	}
	if id == "" || !(name == wsspec.RuntimeChannel || wsspec.ValidChannelName(name)) {
		return connector.WorkspaceChannelPeekResult{}, errWorkspaceChannelNotFound
	}
	row, err := s.workspaceRowForChannels(ctx, id)
	if err != nil {
		return connector.WorkspaceChannelPeekResult{}, err
	}
	p, pok := auth.PrincipalFromContext(ctx)
	if !auth.OwnedRowVisible(p, pok, row.TenantID, row.UserID) || row.Channels == nil || len(*row.Channels) == 0 {
		return connector.WorkspaceChannelPeekResult{}, errWorkspaceChannelNotFound
	}
	if _, declared := (*row.Channels)[name]; !declared && name != wsspec.RuntimeChannel {
		return connector.WorkspaceChannelPeekResult{}, errWorkspaceChannelNotFound
	}
	if limit <= 0 {
		limit = workspaceChannelPeekDefault
	}
	if limit > workspaceChannelPeekMax {
		limit = workspaceChannelPeekMax
	}
	// The workspace's own tenant, tenant scope, no scope id: where the link
	// and the Channel tool write it. ChannelPeek moves no cursor.
	msgs, err := s.store.ChannelPeek(ctx, row.TenantID, wsspec.StoredName(row.ID, name), store.MemoryScopeTenant, "", fromCursor, limit)
	if err != nil {
		return connector.WorkspaceChannelPeekResult{}, fmt.Errorf("peek: %w", err)
	}
	out := connector.WorkspaceChannelPeekResult{
		WorkspaceID: row.ID, Workspace: row.Name, Channel: name,
		Messages: make([]connector.WorkspaceChannelMessage, 0, len(msgs)),
	}
	for _, m := range msgs {
		out.Messages = append(out.Messages, connector.WorkspaceChannelMessage{
			ID: m.ID, Value: m.Payload, PublishedAt: m.PublishedAt.UTC().Format(time.RFC3339Nano),
			PublishedBy: m.PublishedByUserID,
		})
	}
	// A full page may have more after it; its last message is where the next
	// page starts, in the cursor format a peek takes.
	if n := len(msgs); n == limit {
		out.NextCursor = store.EncodeChannelCursor(msgs[n-1].VisibleAt, msgs[n-1].ID)
	}
	return out, nil
}

// workspaceRowForChannels reads workspace id's row as the listing found it:
// in the caller's own tenant, or, for a caller who sees every tenant, among
// the declaring rows of every tenant (the listing names the workspace by id,
// and the shared tenant "" cannot be named by a query). Not found when there
// is none.
func (s *Server) workspaceRowForChannels(ctx context.Context, id string) (store.WorkspaceRow, error) {
	own, all := tenantScopeFromCtx(ctx)
	if !all {
		row, err := s.store.WorkspaceGet(ctx, own, id)
		switch {
		case isNotFound(err):
			return store.WorkspaceRow{}, errWorkspaceChannelNotFound
		case err != nil:
			return store.WorkspaceRow{}, fmt.Errorf("workspace %q: %w", id, err)
		}
		return row, nil
	}
	rows, err := s.store.WorkspaceListDeclaringChannels(ctx)
	if err != nil {
		return store.WorkspaceRow{}, fmt.Errorf("workspace %q: %w", id, err)
	}
	for _, row := range rows {
		if row.ID == id {
			return row, nil
		}
	}
	return store.WorkspaceRow{}, errWorkspaceChannelNotFound
}

// handleWorkspaceChannelPeek serves
// GET /v1/_channels/_workspace/{id}/{name}/peek. Query: max_messages,
// from_cursor.
func (s *Server) handleWorkspaceChannelPeek(w http.ResponseWriter, r *http.Request) {
	// A channel read, whatever admitted the caller to the route: a token
	// granted only runs:read reads no channel's messages anywhere else.
	if p, ok := auth.PrincipalFromContext(r.Context()); ok && !auth.HasScope(p.Scopes, auth.ScopeChannelRead) {
		writeScopeError(w, auth.ScopeChannelRead, "insufficient scope: a workspace's channels require "+auth.ScopeChannelRead)
		return
	}
	q := r.URL.Query()
	limit := 0
	if v := q.Get("max_messages"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "max_messages must be a non-negative integer")
			return
		}
		limit = n
	}
	from := q.Get("from_cursor")
	if _, _, _, err := store.DecodeChannelCursor(from); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "from_cursor must be a cursor a page answered, or cur_0")
		return
	}
	out, err := s.PeekWorkspaceChannel(r.Context(), r.PathValue("id"), r.PathValue("name"), from, limit)
	if err != nil {
		if errors.Is(err, errWorkspaceChannelNotFound) {
			writeJSONError(w, http.StatusNotFound, "workspace_channel_not_found", errWorkspaceChannelNotFound.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "workspace_channel_op_failed", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// channelPeekRoutes registers the read-only peeks: a declared channel's by
// its name, and a workspace's own channel by workspace id and name (RFC HL
// §2). The stored _ws/ name stays refused by the first.
func (s *Server) channelPeekRoutes(mux *http.ServeMux) {
	mux.Handle("GET /v1/_channels/{name}/peek", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleAdminChannelPeek))))
	mux.Handle("GET /v1/_channels/_workspace/{id}/{name}/peek", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleWorkspaceChannelPeek))))
}

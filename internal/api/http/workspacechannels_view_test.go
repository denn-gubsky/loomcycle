package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

func wsMemberCtx(tenant, user string, scopes ...string) context.Context {
	return auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: tenant, Subject: user, Scopes: scopes})
}

// Who reads alice's workspace channel: alice (a member, its owner), acme's
// tenant operator and a caller who sees every tenant read
// its messages; bob (another member of acme) and globex's operator get the
// same not-found as a workspace that does not exist.
func TestPeekWorkspaceChannel_ShowsTheWorkspaceToWhoTheListingShowsIt(t *testing.T) {
	srv, st := channelHooksFixture(t)
	declareWorkspace(t, st, "acme", "ws_a", 3) // alice's, 3 messages on done

	for who, c := range map[string]struct {
		ctx context.Context
		see bool
	}{
		"alice (owner)":      {wsMemberCtx("acme", "alice", auth.ScopeChannelRead), true},
		"acme operator":      {tenantCtx("acme"), true},
		"every tenant":       {context.Background(), true},
		"bob (other member)": {wsMemberCtx("acme", "bob", auth.ScopeChannelRead), false},
		"globex operator":    {tenantCtx("globex"), false},
	} {
		res, err := srv.PeekWorkspaceChannel(c.ctx, "ws_a", "done", "", 0)
		if !c.see {
			if !errors.Is(err, errWorkspaceChannelNotFound) {
				t.Errorf("%s: err %v, want not found", who, err)
			}
			continue
		}
		if err != nil || len(res.Messages) != 3 || res.WorkspaceID != "ws_a" || res.Workspace != "sim" || res.Channel != "done" {
			t.Errorf("%s: %+v, %v; want 3 messages of sim/done", who, res, err)
		}
	}
}

// An undeclared channel, a workspace with no row (released: its leftovers
// still stored) and a malformed name all answer not found; _runtime is
// readable on a declaring workspace.
func TestPeekWorkspaceChannel_RefusesWhatTheWorkspaceDoesNotDeclare(t *testing.T) {
	srv, st := channelHooksFixture(t)
	declareWorkspace(t, st, "acme", "ws_a", 1)
	if _, _, err := st.ChannelPublish(context.Background(), store.ChannelMessage{
		Channel: wsspec.StoredName("ws_gone", "done"), Scope: store.MemoryScopeTenant, TenantID: "acme", Payload: []byte(`{}`),
	}, 100); err != nil {
		t.Fatal(err)
	}
	ctx := tenantCtx("acme")
	for _, c := range []struct{ id, name string }{
		{"ws_a", "nope"}, {"ws_gone", "done"}, {"ws_a", "../done"}, {"ws_a", "_other"}, {"", "done"},
	} {
		if _, err := srv.PeekWorkspaceChannel(ctx, c.id, c.name, "", 0); !errors.Is(err, errWorkspaceChannelNotFound) {
			t.Errorf("%s/%s: err %v, want not found", c.id, c.name, err)
		}
	}
	if res, err := srv.PeekWorkspaceChannel(ctx, "ws_a", wsspec.RuntimeChannel, "", 0); err != nil || res.Messages == nil {
		t.Errorf("_runtime: %+v, %v; want an empty page", res, err)
	}
}

// Reading pages through the channel oldest first and moves no cursor: the
// shared cursor and the link's own (ws:<id>), each committed at the first
// message, are where they were after reading every page.
func TestPeekWorkspaceChannel_PagesWithoutMovingACursor(t *testing.T) {
	srv, st := channelHooksFixture(t)
	declareWorkspace(t, st, "acme", "ws_a", 5)
	ctx := tenantCtx("acme")
	bg := context.Background()
	stored := wsspec.StoredName("ws_a", "done")
	first, _, err := st.ChannelSubscribe(bg, "acme", stored, store.MemoryScopeTenant, "", "", 1)
	if err != nil || len(first) != 1 {
		t.Fatalf("first message: %v %v", first, err)
	}
	at := store.EncodeChannelCursor(first[0].VisibleAt, first[0].ID)
	if err := st.ChannelAck(bg, "acme", stored, store.MemoryScopeTenant, "", at); err != nil {
		t.Fatal(err)
	}
	if err := st.ChannelAckAs(bg, store.ChannelCursorKey{TenantID: "acme", Channel: stored, Scope: store.MemoryScopeTenant,
		Subscriber: wsspec.LinkSubscriber("ws_a")}, at); err != nil {
		t.Fatal(err)
	}
	before, err := st.SnapshotReadChannelCursors(bg)
	if err != nil || len(before) != 2 {
		t.Fatalf("cursors before: %+v, %v; want the two committed", before, err)
	}

	var ids []string
	cursor := ""
	for page := 0; page < 4; page++ {
		res, err := srv.PeekWorkspaceChannel(ctx, "ws_a", "done", cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range res.Messages {
			ids = append(ids, m.ID)
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	if len(ids) != 5 {
		t.Fatalf("paged %d messages, want 5: %v", len(ids), ids)
	}
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			t.Fatalf("pages are not oldest first: %v", ids)
		}
	}
	after, err := st.SnapshotReadChannelCursors(bg)
	if err != nil || len(after) != len(before) {
		t.Fatalf("cursors after: %+v, %v; want %+v", after, err, before)
	}
	for i := range before {
		if before[i].Cursor != after[i].Cursor || before[i].Channel != after[i].Channel {
			t.Errorf("cursor %d moved: %+v → %+v", i, before[i], after[i])
		}
	}
}

// The route: reachable by workspace id and name, a token without channel:read
// is refused, a bad cursor is a 400, a not-found is a 404 with one code — and
// the ordinary peek still refuses the stored _ws/ name.
func TestWorkspaceChannelPeekRoute_ReadsByIDAndNameOnly(t *testing.T) {
	srv, st := channelHooksFixture(t)
	declareWorkspace(t, st, "", "ws_a", 2)

	get := func(path string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		srv.Mux().ServeHTTP(rec, authedRequest("GET", path, nil))
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
	code, body := get("/v1/_channels/_workspace/ws_a/done/peek?max_messages=1")
	if code != http.StatusOK || len(body["messages"].([]any)) != 1 || body["next_cursor"] == nil {
		t.Fatalf("peek = %d %v, want one message and a next cursor", code, body)
	}
	if code, body := get("/v1/_channels/_workspace/ws_a/nope/peek"); code != http.StatusNotFound || body["code"] != "workspace_channel_not_found" {
		t.Errorf("undeclared = %d %v, want 404 workspace_channel_not_found", code, body)
	}
	if code, _ := get("/v1/_channels/_workspace/ws_a/done/peek?from_cursor=junk"); code != http.StatusBadRequest {
		t.Errorf("bad cursor = %d, want 400", code)
	}
	if code, body := get("/v1/_channels/" + url.PathEscape(wsspec.StoredName("ws_a", "done")) + "/peek"); code != http.StatusNotFound || body["code"] != "channel_not_declared" {
		t.Errorf("the ordinary peek of the stored name = %d %v, want 404 channel_not_declared", code, body)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/v1/_channels/_workspace/ws_a/done/peek", nil)
	req = req.WithContext(wsMemberCtx("", "alice", auth.ScopeRunsRead))
	srv.handleWorkspaceChannelPeek(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("a token without channel:read = %d, want 403", rec.Code)
	}
}

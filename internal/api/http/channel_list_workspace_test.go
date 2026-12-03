package http

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// declareWorkspace stores a ready workspace of tenant that declares a from-app
// "done" (wake) and a from-agent "control", and publishes n messages on done.
func declareWorkspace(t *testing.T, st store.Store, tenant, id string, n int) {
	t.Helper()
	ctx := context.Background()
	no := false
	if _, err := st.WorkspaceCreate(ctx, store.WorkspaceRow{
		ID: id, TenantID: tenant, UserID: "alice", Name: "sim", WorkerID: "w1", Engine: "host",
		OwnerRunID: "run-" + id, OwnerAgentID: "ag-" + id, RootRunID: "run-" + id, State: store.WorkspaceReady,
		Channels: &store.WorkspaceChannels{
			"done":    {From: store.WorkspaceChannelFromApp, Wake: true, MaxMessages: 16, TTLSeconds: 600, MaxPerMinute: 60, MaxBytes: 1024},
			"control": {From: store.WorkspaceChannelFromAgent, MaxMessages: 8},
			"quiet":   {From: store.WorkspaceChannelFromApp, Listen: &no},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, _, err := st.ChannelPublish(ctx, store.ChannelMessage{
			Channel: wsspec.StoredName(id, "done"), Scope: store.MemoryScopeTenant, TenantID: tenant, Payload: []byte(`{}`),
		}, 100); err != nil {
			t.Fatal(err)
		}
	}
}

// The Channels page lists each declaring workspace's channels and its
// _runtime as source "workspace", with the declaration and the messages its
// tenant holds. A tenant operator sees only its own tenant's workspaces and
// no tenant id; a caller who sees every tenant sees both, each with its
// tenant. A _ws/ channel whose workspace is gone is listed nowhere.
func TestListChannels_ListsEachWorkspacesChannelsToItsTenant(t *testing.T) {
	srv, st := channelHooksFixture(t)
	declareWorkspace(t, st, "acme", "ws_a", 2)
	declareWorkspace(t, st, "globex", "ws_g", 3)
	// Messages left by a released workspace: no row declares them.
	if _, _, err := st.ChannelPublish(context.Background(), store.ChannelMessage{
		Channel: wsspec.StoredName("ws_gone", "done"), Scope: store.MemoryScopeTenant, TenantID: "acme", Payload: []byte(`{}`),
	}, 100); err != nil {
		t.Fatal(err)
	}

	resp, err := srv.ListChannels(tenantCtx("acme"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, ch := range resp.Channels {
		if ch.Source == connector.ChannelSourceWorkspace {
			names = append(names, ch.Name)
		}
	}
	want := []string{"_ws/ws_a/_runtime", "_ws/ws_a/control", "_ws/ws_a/done", "_ws/ws_a/quiet"}
	if len(names) != len(want) {
		t.Fatalf("acme lists workspace channels %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("acme lists workspace channels %v, want %v", names, want)
		}
	}
	for _, gone := range []string{wsspec.StoredName("ws_gone", "done"), wsspec.StoredName("ws_g", "done")} {
		if _, ok := findChannel(t, resp, gone); ok {
			t.Errorf("acme lists %s", gone)
		}
	}

	done, _ := findChannel(t, resp, "_ws/ws_a/done")
	w := done.Workspace
	if w == nil || w.ID != "ws_a" || w.Name != "sim" || w.Channel != "done" || w.From != "app" || !w.Wake ||
		w.Listen == nil || !*w.Listen || w.State != "ready" || w.OwnerRunID != "run-ws_a" || w.TenantID != "" ||
		w.MaxPerMinute != 60 || w.MaxBytes != 1024 {
		t.Errorf("done's workspace = %+v", w)
	}
	if done.MessageCount != 2 || done.MaxMessages != 16 || done.DefaultTTL != 600 || done.Scope != "tenant" {
		t.Errorf("done = %+v, want 2 messages, max 16, ttl 600, scope tenant", done)
	}
	if c, _ := findChannel(t, resp, "_ws/ws_a/control"); c.Workspace == nil || c.Workspace.From != "agent" || c.Workspace.Listen != nil {
		t.Errorf("control's workspace = %+v, want from agent and no listen", c.Workspace)
	}
	if q, _ := findChannel(t, resp, "_ws/ws_a/quiet"); q.Workspace == nil || q.Workspace.Listen == nil || *q.Workspace.Listen {
		t.Errorf("quiet's workspace = %+v, want listen false", q.Workspace)
	}
	if r, _ := findChannel(t, resp, "_ws/ws_a/_runtime"); r.Workspace == nil || r.Workspace.From != "runtime" || !r.Workspace.Wake {
		t.Errorf("_runtime's workspace = %+v, want from runtime, wake", r.Workspace)
	}

	all, err := srv.ListChannels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for id, tenant := range map[string]string{"ws_a": "acme", "ws_g": "globex"} {
		ch, ok := findChannel(t, all, wsspec.StoredName(id, "done"))
		if !ok || ch.Workspace == nil || ch.Workspace.TenantID != tenant {
			t.Errorf("the operator sees %s done as %v %+v, want tenant %s", id, ok, ch.Workspace, tenant)
		}
	}
	if g, _ := findChannel(t, all, "_ws/ws_g/done"); g.MessageCount != 3 {
		t.Errorf("the operator sees ws_g done with %d messages, want 3", g.MessageCount)
	}

	// Agents (MCP) and n8n (gRPC) cannot address one: they get none.
	for _, c := range connector.WithoutWorkspaceChannels(all.Channels) {
		if c.Source == connector.ChannelSourceWorkspace {
			t.Errorf("WithoutWorkspaceChannels kept %s", c.Name)
		}
	}
}

// A member token sees only its own workspaces' channels, as it sees only its
// own runs; the tenant operator sees every member's.
func TestListChannels_AMemberSeesOnlyItsOwnWorkspaces(t *testing.T) {
	srv, st := channelHooksFixture(t)
	declareWorkspace(t, st, "acme", "ws_a", 1) // alice's
	member := func(user string) context.Context {
		return auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: user, Scopes: []string{auth.ScopeRunsCreate}})
	}
	for user, want := range map[string]bool{"alice": true, "bob": false} {
		resp, err := srv.ListChannels(member(user))
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := findChannel(t, resp, "_ws/ws_a/done"); ok != want {
			t.Errorf("member %s lists alice's workspace channel: %v, want %v", user, ok, want)
		}
	}
	resp, err := srv.ListChannels(tenantCtx("acme"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := findChannel(t, resp, "_ws/ws_a/done"); !ok {
		t.Error("the tenant operator does not list alice's workspace channel")
	}
}

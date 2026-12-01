package http

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// newLinkServer is newListenServer with workspace.link as given.
func newLinkServer(t *testing.T, listen, link bool) *listenServer {
	t.Helper()
	h := newListenServer(t, listen)
	cfg := h.srv.cfg()
	cfg.Workspace.Link.Enabled = link
	return h
}

// listenerCtx is a run context ended before the test's store closes. The
// pump's goroutine has no handle to wait on; the pause lets it see the end
// before the store's files go, which would otherwise race TempDir's removal.
func listenerCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		time.Sleep(50 * time.Millisecond)
	})
	return ctx
}

// RFC HL P2 ruling 1: the pump runs when either switch is on. With only
// workspace.link, the run listens to its own workspace's channels and an
// ordinary channel stays listen_off; with neither, nothing listens.
func TestRunListener_EitherSwitchStartsThePump(t *testing.T) {
	ws := tools.ChannelListenRequest{Name: "@sim/done", Stored: "_ws/ws_1/done", Scope: "tenant", From: "oldest"}
	plain := tools.ChannelListenRequest{Name: "app/events", Stored: "app/events", Scope: "tenant"}
	for _, tc := range []struct {
		name                 string
		listen, link         bool
		refusal, wsRefusal   string
		plainOK, workspaceOK bool
	}{
		{"neither", false, false, tools.ChannelListenOff, tools.ChannelListenOff, false, false},
		{"only workspace.link", false, true, tools.ChannelListenOff, "", false, true},
		{"only channel_listen", true, false, "", "", true, true},
		{"both", true, true, "", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLinkServer(t, tc.listen, tc.link)
			ctx := listenerCtx(t)
			sess, _ := h.st.CreateSession(ctx, "", "router", "alice")
			run, err := h.st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a1", UserID: "alice"})
			if err != nil {
				t.Fatal(err)
			}
			l := h.srv.newRunListener(ctx, run.ID, "", "alice", false, func(providers.Event) {})
			if l.Refusal() != tc.refusal || l.WorkspaceRefusal() != tc.wsRefusal {
				t.Fatalf("refusals = %q, %q; want %q, %q", l.Refusal(), l.WorkspaceRefusal(), tc.refusal, tc.wsRefusal)
			}
			if (l.pump != nil) != (tc.listen || tc.link) {
				t.Errorf("pump running = %v", l.pump != nil)
			}
			if err := l.Listen(ctx, plain); (err == nil) != tc.plainOK {
				t.Errorf("an ordinary channel: err = %v, want ok = %v", err, tc.plainOK)
			}
			if err := l.Listen(ctx, ws); (err == nil) != tc.workspaceOK {
				t.Errorf("a workspace channel: err = %v, want ok = %v", err, tc.workspaceOK)
			}
		})
	}
}

// A stateful run listens to nothing, whichever switch is on.
func TestRunListener_AStatefulRunListensToNoWorkspaceChannel(t *testing.T) {
	l := newLinkServer(t, true, true).srv.newRunListener(context.Background(), "r1", "", "alice", true, nil)
	if l.WorkspaceRefusal() != tools.ChannelListenStateful || l.pump != nil {
		t.Fatalf("stateful: workspace refusal %q, pump %v", l.WorkspaceRefusal(), l.pump)
	}
	if err := l.Listen(context.Background(), tools.ChannelListenRequest{Name: "@sim/done", Stored: "_ws/ws_1/done", Scope: "tenant"}); err == nil || !strings.Contains(err.Error(), tools.ChannelListenStateful) {
		t.Fatalf("listen: %v", err)
	}
}

// A stateful run with both switches off keeps P1's refusal: the switch is
// named first, as before workspace.link existed. With a switch on, a
// stateful run is refused as stateful.
func TestRunListener_AStatefulRunWithBothSwitchesOffIsListenOff(t *testing.T) {
	off := newLinkServer(t, false, false).srv.newRunListener(context.Background(), "r1", "", "alice", true, nil)
	if off.Refusal() != tools.ChannelListenOff || off.WorkspaceRefusal() != tools.ChannelListenOff {
		t.Errorf("both off, stateful: refusals %q, %q; want listen_off for both", off.Refusal(), off.WorkspaceRefusal())
	}
	linkOnly := newLinkServer(t, false, true).srv.newRunListener(context.Background(), "r1", "", "alice", true, nil)
	if linkOnly.Refusal() != tools.ChannelListenOff || linkOnly.WorkspaceRefusal() != tools.ChannelListenStateful || linkOnly.pump != nil {
		t.Errorf("link only, stateful: refusals %q, %q, pump %v", linkOnly.Refusal(), linkOnly.WorkspaceRefusal(), linkOnly.pump)
	}
}

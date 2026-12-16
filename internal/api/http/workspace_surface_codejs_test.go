package http

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/codejs"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacetest"
)

// RFC IH, for a downstream app whose surfaces are owned by code-js agent
// runs: Surface op=share and op=unshare work from code-js, through the same
// tool dispatch as a model's call, and are held to the same grant.
func TestSurfaceShare_FromACodeJSRun(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "planner"), 0o755); err != nil {
		t.Fatal(err)
	}
	js := `
function run(input) {
  Workspace({op: "open", name: "plan"});
  Surface({op: "open", workspace: "plan", title: "Board", tree: {id: "s1", type: "screen", children: [{id: "h", type: "heading", text: "Plan"}]}});
  var shared = Surface({op: "share", workspace: "plan", members: [{kind: "user", id: "carol", role: "participant"}, {kind: "user", id: "nobody", role: "viewer"}]});
  var gone = Surface({op: "unshare", workspace: "plan", members: [{kind: "user", id: "carol"}]});
  return { final_text: shared + "\n" + gone };
}`
	if err := os.WriteFile(filepath.Join(root, "planner", "index.js"), []byte(js), 0o644); err != nil {
		t.Fatal(err)
	}
	grant := &config.AgentWorkspace{Ops: []string{"read", "write"}, Open: true, Link: true, Expose: true, Surface: true, SurfaceShare: true}
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "scripted", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{"planner": {Provider: "code-js", Model: "code-js", Tools: []string{"Workspace", "Surface"}, Workspace: grant}},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "ws.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := workspacetest.Start(t, st, "acme", worker.Options{Capacity: 10})
	mgr := lifecycle.New(h.D, st, lifecycle.Limits{MaxPerRun: 4}, nil)
	mgr.SetExpose(lifecycle.ExposeLimits{Enabled: true, MaxPerWorkspace: 4, IdleTimeout: 10 * time.Minute})
	all := lifecycle.MemberFacts{Exists: true, View: true, Act: true}
	mgr.SetSurfaceSharing(lifecycle.SharingLimits{Enabled: true, MaxMembers: 8, MaxMemberTTL: time.Hour}, memberDirectory{"acme/carol": all})
	ws := &builtin.Workspace{Manager: mgr, ExecDefault: 10 * time.Second, ExecMax: 30 * time.Second,
		Link: config.WorkspaceLinkConfig{Enabled: true, MaxChannels: 8}}
	surface := &builtin.Surface{Workspace: ws, Store: st, Config: config.WorkspaceSurfaceConfig{Enabled: true}}
	srv := New(cfg, &stubResolver{p: codejs.New(codejs.Config{CodeRoot: root, RunTimeout: 10 * time.Second})}, []tools.Tool{ws, surface}, concurrency.New(4, 4, time.Second), st)
	srv.SetSteerRegistry(steer.NewRegistry(8))
	srv.SetWorkspaces(mgr)
	stopDetachedOnCleanup(t, srv)
	f := &wsRunFixture{srv: srv, st: st, h: h, mgr: mgr}
	var final string
	cb := f.callbacks()
	inner := cb.OnEvent
	cb.OnEvent = func(ev providers.Event) {
		inner(ev)
		if ev.Type == providers.EventText {
			final += ev.Text
		}
	}
	if err := srv.RunOnce(authz.WithMode(context.Background(), authz.ModeCompat), f.input("planner"), cb); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"id":"carol","kind":"user","role":"participant","status":"added"`, `"error":"member_not_found"`, `"removed":[{"id":"carol","kind":"user","role":"participant"}]`} {
		if !strings.Contains(final, want) {
			t.Errorf("the code-js run's results lack %s:\n%s", want, final)
		}
	}
	for _, res := range f.results() {
		if res.IsError {
			t.Errorf("a tool call failed: %s", res.Text)
		}
	}
}

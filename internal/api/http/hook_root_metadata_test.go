package http

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/codehook"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

var projectKey = []string{"project"}

// A run started over HTTP hands its hook the listed key of its own metadata:
// it is the top of its tree.
func TestHookRootMetadata_ATopRunsHookSeesItsOwn(t *testing.T) {
	h := newLoopbackHookHarness(t)
	end := newRecordingHook(t, `{}`)
	setAgentHooks(h.srv, "writer", hooks.EventHooks{hooks.PhaseRunEnd: {{Inline: &hooks.Inline{Name: "log", URL: end.srv.URL, RootMetadataKeys: projectKey}}}}, nil)
	runID, _, frames, stop := h.start(`{"agent":"writer","metadata":{"project":"atlas","note":"private"},"segments":[{"role":"user","content":[{"type":"trusted-text","text":"write"}]}]}`)
	defer stop()
	h.waitFrame(frames, "done")
	got := end.waitBody(t, `"root_run_id":"`+runID+`"`)
	if !strings.Contains(got, `"root_metadata":{"project":"atlas"}`) || strings.Contains(got, "private") {
		t.Fatalf("payload = %s", got)
	}
}

// topRun files a run started with rec's metadata, the root of the ctx returned.
func topRun(t *testing.T, s *Server, tenant string, rec runConfigRecord) (context.Context, store.Run) {
	t.Helper()
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	sess, err := s.store.CreateSession(ctx, tenant, "writer", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.store.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_top", UserID: "alice", TenantID: tenant, RunConfig: rec.marshal()})
	if err != nil {
		t.Fatal(err)
	}
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: tenant, UserID: "alice", AgentID: "a_top", RootRunID: run.ID})
	return tools.WithRunID(ctx, run.ID), run
}

// The request this was built for: a code hook on a sub-agent's call reads the
// top run's project and refuses another one's team, and refuses when the top
// run names no project.
func TestHookRootMetadata_ACodeHookBindsASubAgentToTheTopRunsProject(t *testing.T) {
	for _, tc := range []struct {
		name, metadata, team string
		allowed              bool
	}{
		{"its own project", `{"project":"atlas"}`, "build-atlas", true},
		{"another project", `{"project":"atlas"}`, "build-orion", false},
		{"no project", ``, "build-atlas", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReviewHarness(t)
			h.srv.SetCodeHookRunner(codehook.New(nil, nil))
			ctx, top := topRun(t, h.srv, "", runConfigRecord{Metadata: json.RawMessage(tc.metadata)})
			prep, err := h.srv.prepareSubRunValues(ctx, "writer", nameFromAgentTool, "", "go", "", false, func(providers.Event) {}, nil, nil, false, false)
			if err != nil {
				t.Fatal(err)
			}
			defer prep.cleanup()
			set := hooks.NewSet()
			if _, err := set.Register(&hooks.Hook{Owner: "agent:writer", Name: "own-project", Phase: hooks.PhasePre, FailMode: hooks.FailClosed, RootMetadataKeys: projectKey,
				Code: `function hook(ev) {
					var p = ev.root_metadata.project;
					if (!p || ev.tool_call.input.name !== "build-" + p) return {decision: "deny", reason: "not this run's project: " + ev.root_run_id};
					return {decision: "allow"};
				}`}); err != nil {
				t.Fatal(err)
			}
			ident := loop.HookIdentity(prep.LoopCtx, "writer", 1)
			if ident.RootRunID != top.ID || ident.RunID == top.ID {
				t.Fatalf("identity = %+v, want root %s above the child", ident, top.ID)
			}
			out := h.srv.hookDispatcher.RunPre(hooks.WithSet(prep.LoopCtx, set), ident,
				hooks.ToolCall{ID: "c1", Name: "TeamDef", Input: json.RawMessage(`{"op":"run","name":"` + tc.team + `"}`)})
			if (out.Deny == nil) != tc.allowed {
				t.Fatalf("deny = %+v, want allowed %v (decisions %+v)", out.Deny, tc.allowed, out.Decisions)
			}
			if out.Deny != nil && !strings.Contains(out.Deny.Text, "not this run's project: "+top.ID) {
				t.Fatalf("denied by a failure, not by the hook: %s", out.Deny.Text)
			}
		})
	}
}

// Another tenant's run, and a record that does not decode, are faults, not
// runs without metadata. A run with no metadata, and a no-trace run, have none.
func TestHookRootMetadata_FaultsAreNotAbsence(t *testing.T) {
	h := newReviewHarness(t)
	_, other := topRun(t, h.srv, "globex", runConfigRecord{Metadata: json.RawMessage(`{"project":"x"}`)})
	ctx, plain := topRun(t, h.srv, "acme", runConfigRecord{})
	if m, err := h.srv.hookRootMetadata(ctx, other.ID); err == nil {
		t.Errorf("another tenant's metadata was read: %v", m)
	}
	if _, err := h.srv.hookRootMetadata(ctx, "r_gone"); err == nil {
		t.Error("a missing run read as one without metadata")
	}
	if m, err := h.srv.hookRootMetadata(ctx, plain.ID); err != nil || len(m) != 0 {
		t.Errorf("plain run: %v, %v", m, err)
	}
	if ok, err := h.st.SetRunConfigCAS(ctx, plain.ID, plain.RunConfig, noTraceRunConfig); err != nil || !ok {
		t.Fatalf("set: %v, %v", ok, err)
	}
	if m, err := h.srv.hookRootMetadata(ctx, plain.ID); err != nil || len(m) != 0 {
		t.Errorf("no-trace run: %v, %v", m, err)
	}
	if ok, err := h.st.SetRunConfigCAS(ctx, plain.ID, noTraceRunConfig, json.RawMessage(`{"metadata":[1]}`)); err != nil || !ok {
		t.Fatalf("set: %v, %v", ok, err)
	}
	if _, err := h.srv.hookRootMetadata(ctx, plain.ID); err == nil {
		t.Error("undecodable metadata read as none")
	}
}

// A resumed run's hook sees what its top run was started with.
func TestHookRootMetadata_AResumedRunsHookSeesTheSame(t *testing.T) {
	f := newPinTenantHooks(t)
	end := newRecordingHook(t, `{}`)
	row, err := f.srv.store.HookDefCreate(t.Context(), store.HookDefRow{DefID: "hdf_7e05", Name: "keyed", TenantID: "acme",
		Definition: mustJSON(t, hooks.Def{Event: hooks.PhaseRunEnd, Body: hooks.DefBody{Kind: hooks.BodyKindHTTP, URL: end.srv.URL}, RootMetadataKeys: projectKey})})
	if err != nil {
		t.Fatal(err)
	}
	rec := runConfigRecord{
		Metadata:    json.RawMessage(`{"project":"atlas","note":"private"}`),
		Hooks:       &hooks.Additions{Hooks: hooks.EventHooks{hooks.PhaseRunEnd: {{Ref: "keyed"}}}},
		PinnedHooks: workerPins(map[string]string{"acme/keyed@0": row.DefID}),
	}
	run := f.resume(t, rec, store.RunCompleted)
	got := end.waitBody(t, `"root_run_id":"`+run.ID+`"`)
	if !strings.Contains(got, `"root_metadata":{"project":"atlas"}`) || strings.Contains(got, "private") {
		t.Fatalf("payload = %s", got)
	}
}

// A walk's own run_end hook names the walk as the top run, with no metadata,
// or the run at the top of the tree it was started in, with that run's.
func TestHookRootMetadata_AWalksRunEndHook(t *testing.T) {
	h := newLoopbackHookHarness(t)
	end := newRecordingHook(t, `{}`)
	inside, top := topRun(t, h.srv, "", runConfigRecord{Metadata: json.RawMessage(`{"project":"atlas"}`)})
	for name, ctx := range map[string]context.Context{"outside": context.Background(), "inside": inside} {
		ctx = teamrun.WithWalkHooks(ctx, teamrun.WalkHooks{
			Hooks: hooks.EventHooks{hooks.PhaseRunEnd: {{Inline: &hooks.Inline{Name: "log", URL: end.srv.URL, RootMetadataKeys: projectKey}}}},
		})
		_, runID, finish, err := h.srv.openTeamWalkRun(ctx, builtin.WalkRunSpec{Name: "triage"})
		if err != nil {
			t.Fatal(err)
		}
		finish(builtin.WalkEnd{FinalText: "done"})
		root, meta := runID, `{}`
		if name == "inside" {
			root, meta = top.ID, `{"project":"atlas"}`
		}
		got := end.waitBody(t, `"run_id":"`+runID+`"`)
		if !strings.Contains(got, `"root_run_id":"`+root+`"`) || !strings.Contains(got, `"root_metadata":`+meta) {
			t.Errorf("%s: payload = %s, want root %s with %s", name, got, root, meta)
		}
	}
}

// A run request's own webhook cannot ask for the top run's metadata.
func TestHookRootMetadata_ARequestHookCannotAskForIt(t *testing.T) {
	h := newLoopbackHookHarness(t)
	end := newRecordingHook(t, `{}`)
	runID, _, _, stop := h.start(`{"agent":"writer","segments":[{"role":"user","content":[{"type":"trusted-text","text":"write"}]}],
	  "hooks":{"run_end":[{"name":"audit","url":"` + end.srv.URL + `","root_metadata_keys":["project"]}]}}`)
	defer stop()
	if run := waitRunStatus(t, h.st, runID, store.RunFailed); !strings.Contains(run.ErrorMsg, "root_metadata_keys") {
		t.Fatalf("error = %q", run.ErrorMsg)
	}
}

// A run resumed with its parent's row gone cannot tell its top run. Neither its
// hooks nor those of a sub-agent it then starts are told a run that is not.
func TestHookRootMetadata_AnUnknownTopRunIsNotGuessed(t *testing.T) {
	h := newReviewHarness(t)
	ctx, run := topRun(t, h.srv, "", runConfigRecord{Metadata: json.RawMessage(`{"project":"atlas"}`)})
	run.ParentRunID = "r_gone"
	r := &resumeAttempt{s: h.srv, run: run, ctx: ctx}
	r.openRunContext()
	defer r.cancelFn(nil)
	r.runIdentity()
	resumed := tools.WithRunID(tools.WithRunIdentity(ctx, r.rid), run.ID)
	prep, err := h.srv.prepareSubRunValues(resumed, "writer", nameFromAgentTool, "", "go", "", false, func(providers.Event) {}, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer prep.cleanup()
	for name, c := range map[string]context.Context{"the resumed run": resumed, "its sub-agent": prep.LoopCtx} {
		if tools.RunIdentity(c).RootRunID != run.ID {
			t.Errorf("%s: tree state is kept under %q, want %q", name, tools.RunIdentity(c).RootRunID, run.ID)
		}
		if got := loop.HookIdentity(c, "writer", 1).RootRunID; got != "" {
			t.Errorf("%s: a hook is told root %q", name, got)
		}
	}
}

package builtin

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func lookupWorkspace(t *testing.T, tool *AgentDef, name string) *config.AgentWorkspace {
	t.Helper()
	def, ok := lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", name)
	if !ok {
		t.Fatalf("%s not found", name)
	}
	return def.Workspace
}

// The ceiling (RFC GW): an in-run author may store only the operations and
// open its own run holds, under an engine requirement no weaker than its
// own, plus what a forked version already held. A grant of nothing is within
// every ceiling.
func TestAgentDefCreate_WorkspaceCeiling(t *testing.T) {
	tool, ctx := ceilingFixture(t) // in-run author with no workspace grant

	for name, field := range map[string]string{"sdlc/unset": ``, "sdlc/nothing": `,"workspace":{"engine":"host"}`} {
		if res := agentDefOp(t, tool, ctx, "create", name, `{"history_scope":["user"]`+field+`}`); res.IsError {
			t.Fatalf("%s: a grant of nothing was refused: %s", name, res.Text)
		}
	}
	wantRefused(t, agentDefOp(t, tool, ctx, "create", "sdlc/r0", `{"history_scope":["user"],"workspace":{"ops":["read"]}}`),
		"read by an author with no workspace", "workspace.ops", `"read"`)

	reader := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Workspace = tools.WorkspacePolicyValue{Read: true, Exec: true, Engine: "container"}
	})
	if res := agentDefOp(t, tool, reader, "create", "sdlc/r1", `{"history_scope":["user"],"workspace":{"ops":["exec"],"engine":"container"}}`); res.IsError {
		t.Fatalf("exec within the author's own grant refused: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/w1", `{"history_scope":["user"],"workspace":{"ops":["read","write"],"engine":"container"}}`),
		"write by an author that cannot write", "workspace.ops", `"write"`)
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/o1", `{"history_scope":["user"],"workspace":{"ops":["read"],"open":true,"engine":"container"}}`),
		"open by an author that cannot open", "workspace.open")
	// RFC GW P8: share is held to the author's own, as open is.
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/s1", `{"history_scope":["user"],"workspace":{"ops":["read"],"share":true,"engine":"container"}}`),
		"share by an author that cannot share", "workspace.share")
	// RFC GW P6: templates is held to the author's own, as share is.
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/t1", `{"history_scope":["user"],"workspace":{"ops":["read"],"templates":true,"engine":"container"}}`),
		"templates by an author that may not save templates", "workspace.templates")
	// RFC GW P12: durable is held to the author's own, as connect is.
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/u1", `{"history_scope":["user"],"workspace":{"ops":["read"],"durable":true,"engine":"container"}}`),
		"durable by an author that may not open durable workspaces", "workspace.durable")
	keeper := tools.UpdateRunPolicy(reader, func(rp *tools.RunPolicy) { rp.Workspace.Durable = true })
	if res := agentDefOp(t, tool, keeper, "create", "sdlc/u2", `{"history_scope":["user"],"workspace":{"ops":["read"],"durable":true,"engine":"container"}}`); res.IsError {
		t.Fatalf("durable within the author's own grant refused: %s", res.Text)
	}
	// RFC HL §6: link is held to the author's own, as expose is.
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/l1", `{"history_scope":["user"],"workspace":{"ops":["read"],"link":true,"engine":"container"}}`),
		"link by an author that may not declare workspace channels", "workspace.link")
	linker := tools.UpdateRunPolicy(reader, func(rp *tools.RunPolicy) { rp.Workspace.Link = true })
	if res := agentDefOp(t, tool, linker, "create", "sdlc/l2", `{"history_scope":["user"],"workspace":{"ops":["read"],"link":true,"engine":"container"}}`); res.IsError {
		t.Fatalf("link within the author's own grant refused: %s", res.Text)
	}
	// RFC HM §8: surface is held to the author's own, as link is.
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/s1", `{"history_scope":["user"],"workspace":{"ops":["read"],"surface":true,"engine":"container"}}`),
		"surface by an author that may not open surfaces", "workspace.surface")
	surfacer := tools.UpdateRunPolicy(reader, func(rp *tools.RunPolicy) { rp.Workspace.Surface = true })
	if res := agentDefOp(t, tool, surfacer, "create", "sdlc/s2", `{"history_scope":["user"],"workspace":{"ops":["read"],"surface":true,"engine":"container"}}`); res.IsError {
		t.Fatalf("surface within the author's own grant refused: %s", res.Text)
	}
	// RFC IH §7: surface_share is held to the author's own, so no agent
	// lets people into a page on a grant its author lacks.
	wantRefused(t, agentDefOp(t, tool, surfacer, "create", "sdlc/s3", `{"history_scope":["user"],"workspace":{"ops":["read"],"surface":true,"surface_share":true,"engine":"container"}}`),
		"surface_share by an author that may not share surfaces", "workspace.surface_share")
	surfaceSharer := tools.UpdateRunPolicy(surfacer, func(rp *tools.RunPolicy) { rp.Workspace.SurfaceShare = true })
	if res := agentDefOp(t, tool, surfaceSharer, "create", "sdlc/s4", `{"history_scope":["user"],"workspace":{"ops":["read"],"surface":true,"surface_share":true,"engine":"container"}}`); res.IsError {
		t.Fatalf("surface_share within the author's own grant refused: %s", res.Text)
	}
	// RFC IH §6.13.7: surface_persist is held to the author's own, so no
	// agent keeps a page past its run on a grant its author lacks.
	wantRefused(t, agentDefOp(t, tool, surfacer, "create", "sdlc/s5", `{"history_scope":["user"],"workspace":{"ops":["read"],"surface":true,"surface_persist":true,"engine":"container"}}`),
		"surface_persist by an author that may not keep surfaces", "workspace.surface_persist")
	surfaceKeeper := tools.UpdateRunPolicy(surfacer, func(rp *tools.RunPolicy) { rp.Workspace.SurfacePersist = true })
	if res := agentDefOp(t, tool, surfaceKeeper, "create", "sdlc/s6", `{"history_scope":["user"],"workspace":{"ops":["read"],"surface":true,"surface_persist":true,"engine":"container"}}`); res.IsError {
		t.Fatalf("surface_persist within the author's own grant refused: %s", res.Text)
	}
	// RFC IH §7: surface_join is held to the author's own even on a block
	// granting no workspace, the one key that needs none: no agent acts on
	// another's surface on a grant its author lacks.
	wantRefused(t, agentDefOp(t, tool, surfacer, "create", "sdlc/j1", `{"history_scope":["user"],"workspace":{"surface_join":true}}`),
		"surface_join alone by an author that may not join surfaces", "workspace.surface_join")
	wantRefused(t, agentDefOp(t, tool, surfacer, "create", "sdlc/j2", `{"history_scope":["user"],"workspace":{"ops":["read"],"surface_join":true,"engine":"container"}}`),
		"surface_join by an author that may not join surfaces", "workspace.surface_join")
	joiner := tools.UpdateRunPolicy(reader, func(rp *tools.RunPolicy) { rp.Workspace.SurfaceJoin = true })
	if res := agentDefOp(t, tool, joiner, "create", "sdlc/j3", `{"history_scope":["user"],"workspace":{"surface_join":true}}`); res.IsError {
		t.Fatalf("surface_join within the author's own grant refused: %s", res.Text)
	}
	// RFC GW P9: connect is held to the author's own, as share is.
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/c1", `{"history_scope":["user"],"workspace":{"ops":["read"],"connect":true,"engine":"container"}}`),
		"connect by an author that may not connect", "workspace.connect")
	connector := tools.UpdateRunPolicy(reader, func(rp *tools.RunPolicy) { rp.Workspace.Connect = true })
	if res := agentDefOp(t, tool, connector, "create", "sdlc/c2", `{"history_scope":["user"],"workspace":{"ops":["read"],"connect":true,"engine":"container"}}`); res.IsError {
		t.Fatalf("connect within the author's own grant refused: %s", res.Text)
	}
	sharer := tools.UpdateRunPolicy(reader, func(rp *tools.RunPolicy) { rp.Workspace.Share = true })
	if res := agentDefOp(t, tool, sharer, "create", "sdlc/s2", `{"history_scope":["user"],"workspace":{"ops":["read"],"share":true,"engine":"container"}}`); res.IsError {
		t.Fatalf("share within the author's own grant refused: %s", res.Text)
	}
	// RFC GW P4: egress is held to the author's own routes, a subset.
	router := tools.UpdateRunPolicy(reader, func(rp *tools.RunPolicy) { rp.Workspace.Egress = []string{"pypi", "npm"} })
	if res := agentDefOp(t, tool, router, "create", "sdlc/g1", `{"history_scope":["user"],"workspace":{"ops":["read"],"egress":["npm"],"engine":"container"}}`); res.IsError {
		t.Fatalf("a route within the author's own refused: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, router, "create", "sdlc/g2", `{"history_scope":["user"],"workspace":{"ops":["read"],"egress":["npm","crm"],"engine":"container"}}`),
		"a route the author lacks", "workspace.egress", `"crm"`)
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/g3", `{"history_scope":["user"],"workspace":{"ops":["read"],"egress":["pypi"],"engine":"container"}}`),
		"a route by an author with none", "workspace.egress", `"pypi"`)
	// Alone it grants nothing, but it is still held: a later fork adding ops
	// must not find a route its first author never held already stored.
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/g4", `{"history_scope":["user"],"workspace":{"egress":["crm"]}}`),
		"a route alone, by an author without it", "workspace.egress", `"crm"`)
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/e1", `{"history_scope":["user"],"workspace":{"ops":["read"],"engine":"host"}}`),
		"a weaker engine than the author's", "workspace.engine", `"host"`)
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/e2", `{"history_scope":["user"],"workspace":{"ops":["read"]}}`),
		"any engine under an author held to containers", "workspace.engine")

	// An operator mints an agent that may open and write on the host engine;
	// a read-only author may fork it keeping that (the forked version's), but
	// cannot fork its own read-only version into a writer.
	op := operatorPlane(authz.WithMode(context.Background(), authz.ModeCompat))
	op = tools.UpdateRunPolicy(op, func(rp *tools.RunPolicy) { rp.AgentDef = tools.AgentDefPolicyValue{Scopes: []string{"any"}} })
	if res, _ := tool.Execute(op, json.RawMessage(`{"op":"create","name":"sdlc/builder","promote":true,
		"overlay":{"history_scope":["user"],"workspace":{"ops":["read","write"],"open":true,"engine":"host"}}}`)); res.IsError {
		t.Fatalf("operator create: %s", res.Text)
	}
	if res := agentDefOp(t, tool, reader, "fork", "sdlc/builder", `{"system_prompt":"again"}`); res.IsError {
		t.Fatalf("fork keeping the base's grant: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, reader, "fork", "sdlc/r1", `{"workspace":{"ops":["exec","write"],"engine":"container"}}`),
		"fork widening to write", "workspace.ops", `"write"`)
}

// RFC HH §4: workspace.toolchains survives the overlay and a fork that does
// not send it, and a create changing only it is a new version (authority,
// outside content_sha256, so the dedup must compare it).
func TestAgentDefTool_WorkspaceToolchainsRoundTrip(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = operatorPlane(ctx)
	plain := &config.AgentWorkspace{Ops: []string{"read"}, Open: true}
	pinned := &config.AgentWorkspace{Ops: []string{"read"}, Open: true, Toolchains: []string{"cpp", "cmake"}}
	for _, step := range []struct {
		op, prompt, field string
		want              *config.AgentWorkspace
	}{
		{"create", "code", `,"workspace":{"ops":["read"],"open":true}`, plain},
		{"create", "code", `,"workspace":{"ops":["read"],"open":true,"toolchains":["cpp","cmake"]}`, pinned},
		{"fork", "code more", ``, pinned},
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"`+step.op+`","name":"ws-tc","promote":true,"overlay":{
			"system_prompt":"`+step.prompt+`","tools":["Read"]`+step.field+`}}`))
		if res.IsError {
			t.Fatalf("%s %s: %s", step.op, step.field, res.Text)
		}
		if got := lookupWorkspace(t, tool, "ws-tc"); !reflect.DeepEqual(got, step.want) {
			t.Errorf("after %s %s: workspace = %+v, want %+v", step.op, step.field, got, step.want)
		}
	}
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"ws-bad","overlay":{"system_prompt":"code","workspace":{"open":true,"toolchains":["C++"]}}}`))
	if !res.IsError {
		t.Errorf("a malformed toolchain was stored: %s", res.Text)
	}
}

// RFC HL §6: workspace.link survives the overlay and a fork that does not
// send it, a create changing only it is a new version (authority, outside
// content_sha256, so the dedup must compare it), and its content_sha256 is
// the one the same agent has without it.
func TestAgentDefTool_WorkspaceLinkRoundTrip(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = operatorPlane(ctx)
	plain := &config.AgentWorkspace{Ops: []string{"exec"}, Open: true}
	linked := &config.AgentWorkspace{Ops: []string{"exec"}, Open: true, Link: true}
	var shas []string
	for _, step := range []struct {
		op, prompt, field string
		want              *config.AgentWorkspace
	}{
		{"create", "code", `,"workspace":{"ops":["exec"],"open":true}`, plain},
		{"create", "code", `,"workspace":{"ops":["exec"],"open":true,"link":true}`, linked},
		{"fork", "code more", ``, linked},
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"`+step.op+`","name":"ws-link","promote":true,"overlay":{
			"system_prompt":"`+step.prompt+`","tools":["Read"]`+step.field+`}}`))
		if res.IsError {
			t.Fatalf("%s %s: %s", step.op, step.field, res.Text)
		}
		if got := lookupWorkspace(t, tool, "ws-link"); !reflect.DeepEqual(got, step.want) {
			t.Errorf("after %s %s: workspace = %+v, want %+v", step.op, step.field, got, step.want)
		}
		sha, _ := decodeResult(t, res.Text)["content_sha256"].(string)
		shas = append(shas, sha)
	}
	if shas[0] == "" || shas[0] != shas[1] {
		t.Errorf("content_sha256 without link %q, with it %q: want the same", shas[0], shas[1])
	}
}

// RFC HR §3.5, D16: workspace.feed_tools is held to the author's own, as
// egress is, and survives the overlay and a fork that does not send it.
func TestAgentDefCreate_FeedToolsCeilingAndRoundTrip(t *testing.T) {
	tool, ctx := ceilingFixture(t)
	reader := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Workspace = tools.WorkspacePolicyValue{Read: true, Open: true, Surface: true, Engine: "container"}
	})
	wantRefused(t, agentDefOp(t, tool, reader, "create", "sdlc/f1", `{"history_scope":["user"],"workspace":{"ops":["read"],"feed_tools":["mcp__flights__status"],"engine":"container"}}`),
		"a feed tool by an author with none", "workspace.feed_tools", `"mcp__flights__status"`)
	feeder := tools.UpdateRunPolicy(reader, func(rp *tools.RunPolicy) { rp.Workspace.FeedTools = []string{"mcp__flights__status"} })
	if res := agentDefOp(t, tool, feeder, "create", "sdlc/f2", `{"history_scope":["user"],"workspace":{"ops":["read"],"feed_tools":["mcp__flights__status"],"engine":"container"}}`); res.IsError {
		t.Fatalf("a feed tool within the author's own refused: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, feeder, "create", "sdlc/f3", `{"history_scope":["user"],"workspace":{"ops":["read"],"feed_tools":["mcp__flights__status","mcp__flights__cancel"],"engine":"container"}}`),
		"a feed tool the author lacks", "workspace.feed_tools", `"mcp__flights__cancel"`)

	tool2, opCtx, cleanup := agentDefFixture(t)
	defer cleanup()
	opCtx = operatorPlane(opCtx)
	plain := &config.AgentWorkspace{Ops: []string{"read"}, Open: true}
	want := &config.AgentWorkspace{Ops: []string{"read"}, Open: true, FeedTools: []string{"mcp__flights__status"}}
	// The second create changes only feed_tools: authority outside
	// content_sha256, so the dedup must still make it a new version.
	for _, step := range []struct {
		op, prompt, field string
		want              *config.AgentWorkspace
	}{
		{"create", "dash", `,"workspace":{"ops":["read"],"open":true}`, plain},
		{"create", "dash", `,"workspace":{"ops":["read"],"open":true,"feed_tools":["mcp__flights__status"]}`, want},
		{"fork", "dash more", ``, want},
	} {
		res, _ := tool2.Execute(opCtx, json.RawMessage(`{"op":"`+step.op+`","name":"ws-ft","promote":true,"overlay":{
			"system_prompt":"`+step.prompt+`","tools":["Read"]`+step.field+`}}`))
		if res.IsError {
			t.Fatalf("%s: %s", step.op, res.Text)
		}
		if got := lookupWorkspace(t, tool2, "ws-ft"); !reflect.DeepEqual(got, step.want) {
			t.Errorf("after %s %s: workspace = %+v, want %+v", step.op, step.field, got, step.want)
		}
	}
	res, _ := tool2.Execute(opCtx, json.RawMessage(`{"op":"create","name":"ws-ftbad","overlay":{"system_prompt":"x","workspace":{"open":true,"feed_tools":["mcp__flights__*"]}}}`))
	if !res.IsError {
		t.Errorf("a wildcard feed tool was stored: %s", res.Text)
	}
}

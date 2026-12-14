package builtin

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IC Q8: document_sync is the AgentDef grant that lets a run bind and sync
// a document with an outside copy. These tests mirror release_scopes'.

// document_sync authored over the substrate survives persist → resolve, and a
// fork that does not send it keeps its parent's.
func TestAgentDefTool_DocumentSyncRoundTrip(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = tools.WithCallerTier(tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Tools = []string{"*"} }), tools.TierOperatorPlane)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"syncer","promote":true,"overlay":{
		"system_prompt":"keep it in step","tools":["Document"],"document_sync":["pull","push"]}}`))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	def, ok := lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", "syncer")
	if !ok {
		t.Fatal("syncer not found after create+promote")
	}
	if !reflect.DeepEqual(def.DocumentSync, []string{"pull", "push"}) {
		t.Errorf("DocumentSync = %v, want [pull push]", def.DocumentSync)
	}
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"syncer","promote":true,"overlay":{"system_prompt":"again"}}`))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	def, _ = lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", "syncer")
	if !reflect.DeepEqual(def.DocumentSync, []string{"pull", "push"}) {
		t.Errorf("after a fork that did not send it, DocumentSync = %v, want [pull push]", def.DocumentSync)
	}
}

// The substrate write path refuses an unknown or repeated direction, even for
// the operator.
func TestAgentDefTool_RefusesAnUnknownDocumentSyncDirection(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = tools.WithCallerTier(tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Tools = []string{"*"} }), tools.TierOperatorPlane)
	for _, overlay := range []string{`{"document_sync":["both"]}`, `{"document_sync":["pull","pull"]}`} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"syncer","overlay":`+overlay+`}`))
		wantRefused(t, res, overlay, "document_sync")
	}
}

// An in-run author cannot grant a direction it does not hold; it may keep what
// a forked version already held.
func TestAgentDefCreate_DocumentSyncCeilingHoldsAnInRunAuthor(t *testing.T) {
	tool, ctx := ceilingFixture(t) // in-run author, no sync grant on ctx

	if res := agentDefOp(t, tool, ctx, "create", "sdlc/plain", `{"history_scope":["user"]}`); res.IsError {
		t.Fatalf("unset document_sync was judged: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, ctx, "create", "sdlc/x", `{"history_scope":["user"],"document_sync":["pull"]}`),
		"no sync grant", "document_sync:", `"pull"`, "ask an operator")

	op := operatorPlane(authz.WithMode(context.Background(), authz.ModeCompat))
	op = tools.UpdateRunPolicy(op, func(rp *tools.RunPolicy) { rp.AgentDef = tools.AgentDefPolicyValue{Scopes: []string{"any"}} })
	if res, _ := tool.Execute(op, json.RawMessage(`{"op":"create","name":"sdlc/syncer","promote":true,
		"overlay":{"history_scope":["user"],"document_sync":["push"]}}`)); res.IsError {
		t.Fatalf("operator create: %s", res.Text)
	}
	author := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.DocumentSync = tools.DocumentSyncPolicyValue{Pull: true} })
	if res := agentDefOp(t, tool, author, "fork", "sdlc/syncer", `{"document_sync":["push","pull"]}`); res.IsError {
		t.Fatalf("fork keeping the base's push and adding the author's pull: %s", res.Text)
	}
	plain := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.DocumentSync = tools.DocumentSyncPolicyValue{} })
	wantRefused(t, agentDefOp(t, tool, plain, "fork", "sdlc/plain", `{"document_sync":["push"]}`),
		"fork widening", "document_sync:", `"push"`)
}

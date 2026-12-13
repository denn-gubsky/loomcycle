package builtin

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// withDocSyncGrant gives the document fixtures' run the Document sync grant in
// both directions (RFC IC Q8), so the sync tests exercise sync and not the
// grant; the tests below take it away.
func withDocSyncGrant(ctx context.Context) context.Context {
	return withDocSync(ctx, "pull", "push")
}

// withDocSync is ctx's run holding exactly the listed sync directions.
func withDocSync(ctx context.Context, dirs ...string) context.Context {
	return tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.DocumentSync = tools.DocumentSyncFor(dirs) })
}

// wantSyncGrantRefusal asserts a permission refusal naming the grant.
func wantSyncGrantRefusal(t *testing.T, res tools.Result, what string) {
	t.Helper()
	if !res.IsError || !strings.Contains(res.Text, "document_sync grant") {
		t.Errorf("%s: want a document_sync grant refusal, got error=%v %s", what, res.IsError, res.Text)
	}
}

// RFC IC 3.8 / Q8: inside a run, set_remote, sync, diff_remote and unbind need the agent's
// document_sync to cover the binding's direction. A run without it is refused
// before the peer is reached and before anything is written; off-run, the
// grant is not asked.
func TestDocumentSyncGrant_ARunWithoutTheGrantIsRefusedBeforeThePeer(t *testing.T) {
	syncBindingBothTiers(t, func(t *testing.T, d *Document, ctx context.Context, peerCalls *atomic.Int64) {
		none := withDocSync(ctx)
		docID := syncNewDoc(t, d, ctx, "Local", "/kb/local")

		_, res := docExec(t, d, none, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/r"}`, docID))
		wantSyncGrantRefusal(t, res, "set_remote without the grant")
		if b := syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID)); b["bound"] != false {
			t.Errorf("a refused set_remote wrote a binding: %v", b)
		}

		// Off-run, the operator binds without any grant.
		syncDo(t, d, operatorCtx(none), fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/r"}`, docID))

		before := peerCalls.Load()
		_, res = docExec(t, d, none, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
		wantSyncGrantRefusal(t, res, "sync without the grant")
		_, res = docExec(t, d, none, fmt.Sprintf(`{"op":"unbind","scope":"user","id":%q}`, docID))
		wantSyncGrantRefusal(t, res, "unbind without the grant")
		if peerCalls.Load() != before {
			t.Errorf("a refused call reached the peer %d times", peerCalls.Load()-before)
		}
		if b := syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID)); b["bound"] != true || b["state"] != "never_synced" {
			t.Errorf("a refused sync or unbind changed the binding: %v", b)
		}
		// diff_remote writes nothing but reads the remote: refused too.
		_, res = docExec(t, d, none, fmt.Sprintf(`{"op":"diff_remote","scope":"user","id":%q}`, docID))
		wantSyncGrantRefusal(t, res, "diff_remote without the grant")
		if peerCalls.Load() != before {
			t.Errorf("a refused diff_remote reached the peer")
		}
		if _, res := docExec(t, d, withDocSync(ctx, "pull"), fmt.Sprintf(`{"op":"diff_remote","scope":"user","id":%q}`, docID)); res.IsError {
			t.Errorf("diff_remote of a pull binding with the pull grant: %s", res.Text)
		}
	})
}

// Each direction is granted on its own: a pull-only run binds and syncs pull,
// and is refused a push binding, an explicit push sync and a binding of both;
// a run holding both may do all three.
func TestDocumentSyncGrant_EachDirectionNeedsItsOwnGrant(t *testing.T) {
	syncBindingBothTiers(t, func(t *testing.T, d *Document, ctx context.Context, peerCalls *atomic.Int64) {
		pull := withDocSync(ctx, "pull")
		docID := syncNewDoc(t, d, ctx, "Local", "/kb/local")

		for _, dir := range []string{"push", "both"} {
			_, res := docExec(t, d, pull, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/r","direction":%q}`, docID, dir))
			wantSyncGrantRefusal(t, res, "a pull-only run binding "+dir)
		}
		syncDo(t, d, pull, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/r"}`, docID))
		before := peerCalls.Load()
		_, res := docExec(t, d, pull, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"push"}`, docID))
		wantSyncGrantRefusal(t, res, "a pull-only run syncing push")
		if peerCalls.Load() != before {
			t.Errorf("a refused push reached the peer")
		}
		if _, res := docExec(t, d, pull, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID)); res.IsError {
			t.Errorf("a pull-only run syncing its pull binding: %s", res.Text)
		}

		// A push binding (made off-run) cannot be ended by a pull-only run.
		syncDo(t, d, operatorCtx(pull), fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/r","direction":"push"}`, docID))
		_, res = docExec(t, d, pull, fmt.Sprintf(`{"op":"unbind","scope":"user","id":%q}`, docID))
		wantSyncGrantRefusal(t, res, "a pull-only run ending a push binding")

		both := withDocSync(ctx, "push", "pull")
		syncDo(t, d, both, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/r","direction":"both"}`, docID))
		if out := syncDo(t, d, both, fmt.Sprintf(`{"op":"unbind","scope":"user","id":%q}`, docID)); out["unbound"] != true {
			t.Errorf("a run holding both could not end a binding of both: %v", out)
		}
	})
}

// A sub-agent holds a direction only when its parent run holds it too.
func TestDocumentSyncPolicy_SubAgentGetsTheIntersection(t *testing.T) {
	parent := tools.RunPolicy{DocumentSync: tools.DocumentSyncFor([]string{"pull"})}
	got := parent.Inherit(tools.ChildGrant{Own: tools.RunPolicy{DocumentSync: tools.DocumentSyncFor([]string{"pull", "push"})}}).DocumentSync
	if got != (tools.DocumentSyncPolicyValue{Pull: true}) {
		t.Errorf("child of a pull-only parent holds %+v, want pull only", got)
	}
	if d := (tools.DocumentSyncPolicyValue{}).Directions(); d == nil || len(d) != 0 {
		t.Errorf("an empty grant reports %#v, want []", d)
	}
	if (tools.DocumentSyncPolicyValue{Pull: true}).AllowsDirection("both") {
		t.Error("pull alone covers a binding of both")
	}
}

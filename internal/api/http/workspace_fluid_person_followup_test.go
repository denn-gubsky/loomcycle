package http

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH P2, the re-review of #3578's fixes.

// ctxTrees refuses a write under a context that is already done, as a
// store would.
type ctxTrees struct{ n int }

func (c *ctxTrees) WorkspaceExposureSetTree(ctx context.Context, _, _ string, _, _ *string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	c.n++
	return true, nil
}

// The release of a claim whose event failed runs under a context of its
// own: a publish whose context ran out still has its claim taken back.
func TestFluidCommit_ReleaseOutlivesThePublishsContext(t *testing.T) {
	claimed, err := fluid.Claim(mustParseTree(t, claimTree), "task", "bob", time.Unix(0, 0), fluid.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	text := mustTreeText(t, claimed)
	w := &ctxTrees{}
	c := &fluidCommit{trees: w, e: store.WorkspaceExposure{ID: sharedID, TenantID: "acme", UserID: "alice"},
		msg: fluid.Message{Node: "task", Name: "take"}, by: "bob", claimed: true, wrote: text}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.release(ctx)
	if w.n != 1 || c.claimed {
		t.Fatalf("a release under a spent context: %d writes, still claimed %v", w.n, c.claimed)
	}
}

// An exclusive gesture with a prepared reaction is held to what the person
// sees: a write in the commit's window only of what is hidden from them
// neither refuses it nor skips its reaction.
func TestFluidCommit_AHiddenOnlyWriteDoesNotRefuseAnExclusiveGesture(t *testing.T) {
	from := `{"rev":2,"node_rev":{"ok":2},"root":{"id":"s","type":"screen","children":[
  {"id":"h","type":"text","text":"a","visible_to":["owner"]},
  {"id":"ok","type":"button","label":"OK","on":{"press":{"event":"ok","exclusive":true,"then":[{"op":"update","id":"ok","props":{"label":"Done"}}]}}}]}}`
	cur := strings.Replace(strings.Replace(from, `"rev":2,`, `"rev":3,`, 1), `"text":"a"`, `"text":"b"`, 1)
	e := store.WorkspaceExposure{ID: sharedID, TenantID: "acme", UserID: "alice", FluidTree: &cur}
	seen := 2
	w := &treeWriteCounter{}
	c := &fluidCommit{trees: w, rows: fixedRows{e: e}, e: e, viewer: fluid.Viewer{Subject: "bob", Role: fluid.RoleParticipant},
		msg: fluid.Message{Node: "ok", Name: "ok", SeenRev: &seen}, guards: fluid.Guards{Exclusive: true}, by: "bob", now: time.Now,
		from: from, react: true}
	if a, refused := c.apply(context.Background()); refused {
		t.Fatalf("a hidden-only write refused bob's exclusive gesture: %d %s", a.Status, a.Body)
	}
	if !c.reacted || w.n != 1 {
		t.Fatalf("the reaction was skipped: reacted %v, %d writes", c.reacted, w.n)
	}
}

func mustParseTree(t *testing.T, raw string) fluid.Tree {
	t.Helper()
	tr, err := fluid.ParseTree([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func mustTreeText(t *testing.T, tr fluid.Tree) string {
	t.Helper()
	b, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

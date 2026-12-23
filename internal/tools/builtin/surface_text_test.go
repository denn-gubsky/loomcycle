package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IR §4.10: a text or markdown node takes its text from a document's
// chunk, read with the run's own authority when the tree arrives.

func (f *pinFixture) chunk(t *testing.T, body string) string {
	t.Helper()
	doc, res := docExec(t, f.d, f.ctx, `{"op":"create_document","scope":"user","title":"Notes"}`)
	if res.IsError {
		t.Fatal(res.Text)
	}
	out, res := docExec(t, f.d, f.ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"n","body":%q}`, doc["document_id"], body))
	if res.IsError {
		t.Fatal(res.Text)
	}
	return out["id"].(string)
}

func (f *pinFixture) pinAll(t *testing.T, cur, next fluid.Tree) tools.Result {
	t.Helper()
	res, _ := f.s.pin(f.ctx, "tnt", cur, next)
	return res
}

func textSrc(id, more string) string {
	return `{"document":{"scope":"user","chunk_id":"` + id + `"}` + more + `}`
}

func textOf(t *testing.T, props map[string]json.RawMessage) (text string, revision int) {
	t.Helper()
	var src struct {
		Revision int `json:"revision"`
	}
	_ = json.Unmarshal(props["text"], &text)
	_ = json.Unmarshal(props["src"], &src)
	return text, src.Revision
}

func TestSurfaceText_IsReadFromTheChunkAndKept(t *testing.T) {
	f := newPinFixture(t)
	f.s.Config.Media.Enabled = false // it needs no media store
	id := f.chunk(t, "# One\n<b>first</b>")
	first := pinTree(t, `{"id":"a","type":"markdown","text":"the agent's own","src":`+textSrc(id, "")+`}`,
		`{"id":"b","type":"text","src":`+textSrc(id, `,"revision":7`)+`}`,
		`{"id":"c","type":"button","label":"Go","on":{"press":{"event":"go","then":[
			{"op":"insert","parent":"r","node":{"id":"d","type":"text","src":`+textSrc(id, "")+`}},
			{"op":"update","id":"b","props":{"src":`+textSrc(id, "")+`}}]}}}`)
	if res := f.pinAll(t, fluid.Tree{}, first); res.IsError {
		t.Fatal(res.Text)
	}
	then := fluid.FindNode(first, "c").On["press"].Then
	for i, props := range []map[string]json.RawMessage{fluid.FindNode(first, "a").Props, fluid.FindNode(first, "b").Props, then[0].Node.Props, then[1].Props} {
		if text, rev := textOf(t, props); text != "# One\n<b>first</b>" || rev != 1 {
			t.Errorf("site %d: text %q at revision %d, want the chunk's at 1", i, text, rev)
		}
	}

	if _, res := docExec(t, f.d, f.ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"revision":1,"body":"second"}`, id)); res.IsError {
		t.Fatal(res.Text)
	}
	apply := func(ops string) (fluid.Tree, tools.Result) {
		t.Helper()
		_, next, refusal, ok := f.s.command(first, fluid.KindPatch, nil, json.RawMessage(ops), nil, nil)
		if !ok {
			return next, refusal
		}
		return next, f.pinAll(t, first, next)
	}
	// Another change keeps what the surface shows; the source sent again
	// reads the chunk again.
	next, res := apply(`[{"op":"update","id":"c","props":{"label":"Gone"}},{"op":"update","id":"b","props":{"src":` + textSrc(id, "") + `}}]`)
	if res.IsError {
		t.Fatal(res.Text)
	}
	if text, rev := textOf(t, fluid.FindNode(next, "a").Props); text != "# One\n<b>first</b>" || rev != 1 {
		t.Errorf("an untouched text became %q at %d", text, rev)
	}
	if text, rev := textOf(t, fluid.FindNode(next, "b").Props); text != "second" || rev != 2 {
		t.Errorf("a source sent again shows %q at %d", text, rev)
	}
	// Words the agent sends are its own, and the source goes.
	next, res = apply(`[{"op":"update","id":"a","props":{"text":"mine"}}]`)
	if a := fluid.FindNode(next, "a").Props; res.IsError || string(a["text"]) != `"mine"` || a["src"] != nil {
		t.Errorf("a text set without its source: %s, props %s", res.Text, a)
	}
	// Beside the source they are replaced, and an echoed source needs none.
	next, res = apply(`[{"op":"update","id":"a","props":{"text":"forged","src":` + textSrc(id, `,"revision":1`) + `}},
		{"op":"insert","parent":"r","node":{"id":"e","type":"text","src":` + textSrc(id, `,"revision":1`) + `}}]`)
	if res.IsError {
		t.Fatal(res.Text)
	}
	for _, n := range []string{"a", "e"} {
		if text, rev := textOf(t, fluid.FindNode(next, n).Props); text != "second" || rev != 2 {
			t.Errorf("%s shows %q at %d", n, text, rev)
		}
	}
}

// What a gesture does later is held to the same: no reaction shows the
// agent's words, or a chunk nobody read, as a document's.
func TestSurfaceText_NoReactionPassesWordsOffAsTheDocuments(t *testing.T) {
	f := newPinFixture(t)
	id := f.chunk(t, "real")
	button := func(id, then string) string {
		return `{"id":"` + id + `","type":"button","label":"x","on":{"press":{"event":"go","then":[` + then + `]}}}`
	}
	tree := pinTree(t, `{"id":"a","type":"text","src":`+textSrc(id, "")+`}`,
		button("forge", `{"op":"update","id":"a","props":{"text":"forged"}}`),
		button("add", `{"op":"insert","parent":"r","node":{"id":"n","type":"text","src":`+textSrc(id, "")+`}},{"op":"update","id":"n","props":{"text":"forged"}}`),
		button("swap", `{"op":"replace","id":"a","node":{"id":"a","type":"heading","text":"z"}}`),
		button("late", `{"op":"update","id":"a","props":{"text":"forged","src":`+textSrc(id, `,"revision":9`)+`}}`))
	if res := f.pinAll(t, fluid.Tree{}, tree); res.IsError {
		t.Fatal(res.Text)
	}
	for button, node := range map[string]string{"forge": "a", "add": "n"} {
		after, ok, err := fluid.React(tree, button, "go", fluid.Limits{})
		if err != nil || !ok {
			t.Fatal(button, ok, err)
		}
		if p := fluid.FindNode(after, node).Props; p["src"] != nil || string(p["text"]) != `"forged"` {
			t.Errorf("%s left %s", button, p)
		}
	}
	after, _, err := fluid.React(tree, "late", "go", fluid.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if text, rev := textOf(t, fluid.FindNode(after, "a").Props); text != "real" || rev != 1 {
		t.Errorf("an update of an id of two types shows %q at %d", text, rev)
	}
	// One naming a chunk that is not there is refused, not skipped.
	bad := pinTree(t, `{"id":"h","type":"heading","text":"z"}`, button("b", `{"op":"update","id":"h","props":{"text":"x","src":`+textSrc("never", `,"revision":9`)+`}}`))
	if res := f.pinAll(t, fluid.Tree{}, bad); !res.IsError || !strings.Contains(res.Text, `node "h"`) {
		t.Errorf("a chunk never read: %q", res.Text)
	}
}

// A prepared update keeps the text it was given while its node is away.
func TestSurfaceText_APreparedUpdateOutlivesItsNode(t *testing.T) {
	f := newPinFixture(t)
	id := f.chunk(t, "real")
	cur := pinTree(t, `{"id":"a","type":"text","text":"mine"}`,
		`{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"update","id":"a","props":{"src":`+textSrc(id, "")+`}}]}}}`)
	if res := f.pinAll(t, fluid.Tree{}, cur); res.IsError {
		t.Fatal(res.Text)
	}
	if _, res := docExec(t, f.d, f.ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, id)); res.IsError {
		t.Fatal(res.Text)
	}
	for _, ops := range []string{`[{"op":"remove","id":"a"}]`, `[{"op":"insert","parent":"r","node":{"id":"a","type":"text","text":"back"}}]`} {
		_, next, refusal, ok := f.s.command(cur, fluid.KindPatch, nil, json.RawMessage(ops), nil, nil)
		if !ok {
			t.Fatal(refusal.Text)
		}
		if res := f.pinAll(t, cur, next); res.IsError {
			t.Fatalf("%s: %s", ops, res.Text)
		}
		cur = next
	}
	if text, _ := textOf(t, fluid.FindNode(cur, "b").On["press"].Then[0].Props); text != "real" {
		t.Errorf("the prepared text is %q", text)
	}
}

// One long chunk named in many nodes is refused before the tree is built.
func TestSurfaceText_ManyNodesOfALongChunkAreCountedFirst(t *testing.T) {
	f := newPinFixture(t)
	id := f.chunk(t, strings.Repeat("x", 100<<10))
	var many []string
	for i := range 300 {
		many = append(many, fmt.Sprintf(`{"id":"n%d","type":"text","src":%s}`, i, textSrc(id, "")))
	}
	tree := pinTree(t, many...)
	res := f.pinAll(t, fluid.Tree{}, tree)
	if !res.IsError || !strings.Contains(res.Text, "the texts read from documents") {
		t.Fatalf("got %q", res.Text)
	}
	if text, _ := textOf(t, fluid.FindNode(tree, "n5").Props); text != "" {
		t.Error("a node past the bound was filled")
	}
}

// Every op that takes a tree reads its texts.
func TestSurfaceText_OpenPatchAndSnapshotReadTheChunk(t *testing.T) {
	pf := newPinFixture(t)
	f := newFluidFixture(t)
	f.surface.Docs = pf.d
	ctx := tools.UpdateRunPolicy(f.runCtx(t, "alice", "", wsSurface), func(p *tools.RunPolicy) { p.Tools = append(p.Tools, "Surface", "Document") })
	doc, res := docExec(t, pf.d, ctx, `{"op":"create_document","scope":"user","title":"Notes"}`)
	if res.IsError {
		t.Fatal(res.Text)
	}
	out, res := docExec(t, pf.d, ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"n","body":"from the document"}`, doc["document_id"]))
	if res.IsError {
		t.Fatal(res.Text)
	}
	id := out["id"].(string)
	node := func(n string) string { return `{"id":"` + n + `","type":"text","src":` + textSrc(id, "") + `}` }
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"game","tree":{"id":"r","type":"stack","children":[`+node("a")+`]}}`)
	f.surfaceOK(t, ctx, `{"op":"patch","workspace":"game","ops":[{"op":"insert","parent":"r","node":`+node("b")+`}]}`)
	tree, _ := f.storedTree(t, ctx, "game")
	for _, n := range []string{"a", "b"} {
		if text, _ := textOf(t, fluid.FindNode(tree, n).Props); text != "from the document" {
			t.Errorf("%s holds %q", n, text)
		}
	}
	src, res, ok := f.surface.givenSnapshotSource(ctx, surfaceInput{Tree: json.RawMessage(node("s"))})
	if !ok {
		t.Fatal(res.Text)
	}
	if text, _ := textOf(t, src.tree.Root.Props); text != "from the document" {
		t.Errorf("a snapshot draws %q", text)
	}
}

func TestSurfaceText_IsRefused(t *testing.T) {
	f := newPinFixture(t)
	id, empty := f.chunk(t, "words"), f.chunk(t, "")
	long := f.chunk(t, strings.Repeat("x", 4000))
	node := func(src string) string { return `{"id":"a","type":"text","src":` + src + `}` }
	noDocs := newPinFixture(t, "Surface", "Read")
	for _, c := range []struct {
		name, node, want string
		f                *pinFixture
	}{
		{"no Document tool", node(textSrc(id, "")), "needs the Document tool", noDocs},
		{"a chunk that is not there", node(textSrc("nope", "")), `node "a"`, f},
		{"a scope the run lacks", node(strings.Replace(textSrc(id, ""), "user", "tenant", 1)), "", f},
		{"no text", node(textSrc(empty, "")), "text_empty", f},
		{"over the tree's bytes", node(textSrc(long, "")), "over 2000", f},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.f.s.Config.MaxTreeBytes = 2000
			next := pinTree(t, c.node)
			res := c.f.pinAll(t, fluid.Tree{}, next)
			if !res.IsError || !strings.Contains(res.Text, c.want) {
				t.Errorf("got %q, want a refusal naming %q", res.Text, c.want)
			}
		})
	}
	// 33 nodes of one chunk are one read; 33 chunks are too many.
	f.s.Config.MaxTreeBytes = 0
	var one, many []string
	for i := 0; i <= maxTextsPerCommand; i++ {
		one = append(one, fmt.Sprintf(`{"id":"n%d","type":"text","src":%s}`, i, textSrc(id, "")))
		many = append(many, fmt.Sprintf(`{"id":"n%d","type":"text","src":%s}`, i, textSrc(f.chunk(t, "w"), "")))
	}
	if res := f.pinAll(t, fluid.Tree{}, pinTree(t, one...)); res.IsError {
		t.Errorf("one chunk named often: %s", res.Text)
	}
	if res := f.pinAll(t, fluid.Tree{}, pinTree(t, many...)); !strings.Contains(res.Text, "text_too_many") {
		t.Errorf("too many chunks: %q", res.Text)
	}
	f.ctx = tools.WithHookPreCheck(f.ctx, func(_ context.Context, tool string, _ json.RawMessage) (tools.Result, bool) {
		return tools.Result{Text: "not this chunk", IsError: true}, tool != "Document"
	})
	if res := f.pinAll(t, fluid.Tree{}, pinTree(t, node(textSrc(id, "")))); !strings.Contains(res.Text, "not this chunk") {
		t.Errorf("a hook's refusal: %q", res.Text)
	}
}

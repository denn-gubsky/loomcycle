package builtin

import (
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
	// The agent's words never stand as the document's.
	if _, res := apply(`[{"op":"update","id":"a","props":{"text":"forged"}}]`); !strings.Contains(res.Text, "not yours to set") {
		t.Errorf("a text set over its source: %q", res.Text)
	}
	if next, res := apply(`[{"op":"update","id":"a","props":{"text":"mine","src":null}}]`); res.IsError {
		t.Errorf("its own text without the source: %s", res.Text)
	} else if text, _ := textOf(t, fluid.FindNode(next, "a").Props); text != "mine" {
		t.Errorf("text = %q", text)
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
		{"a chunk the run cannot read", node(textSrc("nope", "")), "", f},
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
	var many []string
	for i := 0; i <= maxTextsPerCommand; i++ {
		many = append(many, fmt.Sprintf(`{"id":"n%d","type":"text","src":%s}`, i, textSrc(id, "")))
	}
	if res := f.pinAll(t, fluid.Tree{}, pinTree(t, many...)); res.IsError && strings.Contains(res.Text, "text_too_many") {
		t.Errorf("one chunk named often is read once: %s", res.Text)
	}
}

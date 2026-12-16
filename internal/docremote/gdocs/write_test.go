package gdocs

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/docremote/gdocs/gdocstest"
)

func read(t *testing.T, g *gdocstest.Doc) Doc {
	t.Helper()
	d, err := Parse([]byte(g.Get()))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// write builds the requests against the doc as read and applies them as one
// batch under the revision read, as a sync does; it answers the doc read back.
func write(t *testing.T, g *gdocstest.Doc, changes []Change, inserts []Insert) Doc {
	t.Helper()
	d := read(t, g)
	reqs, err := d.Requests(changes, inserts)
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"documentId": g.ID, "requests": reqs, "writeControl": map[string]any{"requiredRevisionId": d.RevisionID}})
	if text, isErr := g.BatchUpdate(args); isErr {
		t.Fatalf("batch refused: %s\nrequests: %s", text, args)
	}
	return read(t, g)
}

// twoSections is a doc with a heading A (a paragraph and a list under it) and
// a heading B (one paragraph).
func twoSections() (*gdocstest.Doc, string, string) {
	g := gdocstest.New("doc-0000000001", "Doc")
	a := g.Heading(2, "A")
	g.Text("one")
	g.Bullet(0, false, "x")
	g.Bullet(0, false, "y")
	b := g.Heading(2, "B")
	g.Text("two")
	return g, a, b
}

// The merge hazard (measured 2026-12-16): deleting a paragraph's closing
// newline merges it into the next one, which takes the first one's style. A
// body rewrite that deleted through the last body paragraph's newline would
// swallow the next heading into the body (or the body into a heading). The
// writer keeps every newline but the body's own, and the next heading keeps
// its style and headingId.
func TestRequests_ABodyRewriteNeverMergesIntoTheNextHeading(t *testing.T) {
	g, aID, bID := twoSections()
	got := write(t, g, []Change{{Section: 0, Title: "A", Body: "new **text**\n\n- p\n- q"}}, nil)
	if len(got.Sections) != 2 {
		t.Fatalf("sections = %+v", got.Sections)
	}
	a, b := got.Sections[0], got.Sections[1]
	if a.HeadingID != aID || b.HeadingID != bID || a.Level != 2 || b.Level != 2 || b.Title != "B" || b.Body != "two" {
		t.Fatalf("headings after the write = %+v / %+v, want A %s and B %s kept", a, b, aID, bID)
	}
	if a.Body != "new **text**\n\n- p\n- q" {
		t.Fatalf("A body = %q", a.Body)
	}
	for _, p := range g.Paragraphs() {
		if p.Text != "A" && p.Text != "B" && p.Named != "NORMAL_TEXT" {
			t.Fatalf("a body paragraph took a heading's style: %+v", p)
		}
	}
}

func TestRequests_RewritesTitlesInPlaceKeepingTheHeadingID(t *testing.T) {
	g, aID, _ := twoSections()
	got := write(t, g, []Change{{Section: 0, Title: "A renamed", Body: "one\n\n- x\n- y"}}, nil)
	if got.Sections[0].HeadingID != aID || got.Sections[0].Title != "A renamed" || got.Sections[0].Body != "one\n\n- x\n- y" {
		t.Fatalf("section = %+v", got.Sections[0])
	}
}

// Many changes in one batch: the requests run from the end of the doc to its
// start, so each one's indexes are the ones read.
func TestRequests_ManyChangesInOneBatchLandWhereTheyWereRead(t *testing.T) {
	g, aID, bID := twoSections()
	got := write(t, g,
		[]Change{{Section: 0, Title: "A", Body: "first ünïcode 🦀 line"}, {Section: 1, Title: "B2", Body: "> quoted\n\n```\ncode line\n\n  indented\n```"}},
		[]Insert{{Before: 1, Parts: []Part{{Level: 2, Title: "Mid", Body: "1. one\n2. two\n    1. two-a"}}},
			{Before: 2, Parts: []Part{{Level: 3, Title: "End", Body: "the *end* with [a link](https://example.com/x)"}}}})
	want := []struct{ title, body string }{
		{"A", "first ünïcode 🦀 line"},
		{"Mid", "1. one\n2. two\n    1. two-a"},
		{"B2", "> quoted\n\n```\ncode line\n\n  indented\n```"},
		{"End", "the *end* with [a link](https://example.com/x)"},
	}
	if len(got.Sections) != len(want) {
		t.Fatalf("sections = %+v", got.Sections)
	}
	for i, w := range want {
		if got.Sections[i].Title != w.title || got.Sections[i].Body != w.body {
			t.Fatalf("section %d = %q %q, want %q %q", i, got.Sections[i].Title, got.Sections[i].Body, w.title, w.body)
		}
	}
	if got.Sections[0].HeadingID != aID || got.Sections[2].HeadingID != bID {
		t.Errorf("headingIds = %s %s, want %s %s kept", got.Sections[0].HeadingID, got.Sections[2].HeadingID, aID, bID)
	}
	if got.Sections[3].Level != 3 {
		t.Errorf("End level = %d", got.Sections[3].Level)
	}
}

func TestRequests_EmptyBodiesFillAndEmpty(t *testing.T) {
	g := gdocstest.New("doc-0000000001", "Doc")
	g.Heading(1, "Empty")
	g.Heading(1, "Full")
	g.Text("text")
	got := write(t, g, []Change{{Section: 0, Title: "Empty", Body: "now **filled**"}, {Section: 1, Title: "Full", Body: ""}}, nil)
	if got.Sections[0].Body != "now **filled**" || got.Sections[1].Body != "" || got.Sections[1].Title != "Full" {
		t.Fatalf("sections = %+v", got.Sections)
	}
}

// A doc that starts with a heading has no paragraph before it to insert
// after: opening text and new parts go in at its start, and the heading keeps
// its style.
func TestRequests_OpeningTextBeforeALeadingHeading(t *testing.T) {
	g := gdocstest.New("doc-0000000001", "Doc")
	g.Heading(1, "First")
	g.Text("body")
	got := write(t, g, []Change{{Section: -1, Body: "opening *words*"}}, []Insert{{Before: 0, Parts: []Part{{Level: 1, Title: "Zero", Body: "zero body"}}}})
	if got.PreBody != "opening *words*" || len(got.Sections) != 2 || got.Sections[0].Title != "Zero" || got.Sections[1].Title != "First" ||
		got.Sections[1].Level != 1 || got.Sections[1].Body != "body" || got.Sections[0].Body != "zero body" {
		t.Fatalf("doc = pre %q, sections %+v", got.PreBody, got.Sections)
	}
	// And then the opening text is rewritten in place.
	got = write(t, g, []Change{{Section: -1, Body: "other opening"}}, nil)
	if got.PreBody != "other opening" || len(got.Sections) != 2 {
		t.Fatalf("doc = pre %q, sections %+v", got.PreBody, got.Sections)
	}
}

// What the writer cannot render, and a section a write would lose text of,
// refuse the whole write: no request is made, and the error names each part.
func TestRequests_RefusesAPartItCannotRenderAndWritesNothing(t *testing.T) {
	g := gdocstest.New("doc-0000000001", "Doc")
	g.Heading(2, "Plain")
	g.Text("p")
	g.Heading(2, "Tabled")
	g.Table([][]string{{"a", "b"}, {"1", "2"}})
	d := read(t, g)
	if !strings.Contains(d.Sections[1].Opaque, "table") {
		t.Fatalf("opaque = %q", d.Sections[1].Opaque)
	}
	_, err := d.Requests([]Change{{Section: 0, Title: "Plain", Body: "![x](https://e.com/x.png)"}, {Section: 1, Title: "Tabled", Body: "plain now"}}, nil)
	var re *RefusedError
	if !errors.As(err, &re) || len(re.Parts) != 2 || !strings.Contains(re.Parts[0], `"Plain" (an image)`) || !strings.Contains(re.Parts[1], `"Tabled" (a table)`) {
		t.Fatalf("err = %v", err)
	}
	// A section left as it reads is no change, so it is not refused.
	reqs, err := d.Requests([]Change{{Section: 1, Title: "Tabled", Body: d.Sections[1].Body}}, nil)
	if err != nil || len(reqs) != 0 {
		t.Fatalf("an unchanged opaque section = %v, %v", reqs, err)
	}
}

// A suggestion is not text: its insertion is dropped when read, so a
// suggestion alone changes no section's Markdown. The section is not written
// over while the suggestion is pending.
func TestParse_ASuggestionAloneIsNoEditAndBlocksAWriteOverIt(t *testing.T) {
	g, _, _ := twoSections()
	before := read(t, g)
	g.Suggest("two", " and three")
	after := read(t, g)
	if after.RevisionID == before.RevisionID {
		t.Fatal("a suggestion did not move the revision")
	}
	if after.Sections[1].Body != before.Sections[1].Body {
		t.Fatalf("a suggestion changed the text read: %q -> %q", before.Sections[1].Body, after.Sections[1].Body)
	}
	if _, err := after.Requests([]Change{{Section: 1, Title: "B", Body: "replaced"}}, nil); !errors.Is(err, ErrUnrenderable) {
		t.Fatalf("a write over a pending suggestion = %v", err)
	}
}

// A write that crosses the probe's sections (a table, a quote, code, lists)
// lands as read back, part by part.
func TestRequests_WritesOverTheProbesWritableSections(t *testing.T) {
	d := probe(t)
	reqs, err := d.Requests([]Change{{Section: 2, Title: "Subsection A.1", Body: "changed"}, {Section: 4, Title: "Section C", Body: "also changed"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// From the end of the doc to its start: Section C's body first.
	first, _ := json.Marshal(reqs[0])
	if !strings.Contains(string(first), `"deleteContentRange"`) || !strings.Contains(string(first), `"startIndex":317`) || !strings.Contains(string(first), `"endIndex":347`) {
		t.Fatalf("first request = %s, want Section C's body deleted up to its last newline", first)
	}
}

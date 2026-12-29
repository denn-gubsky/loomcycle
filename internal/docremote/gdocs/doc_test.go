package gdocs

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/docremote/embed"
)

// probe is read_doc's answer for the RFC IC probe doc, measured 2026-12-16,
// trimmed (no named styles or document style) and with fake ids.
func probe(t *testing.T) Doc {
	t.Helper()
	raw, err := os.ReadFile("testdata/probe.json")
	if err != nil {
		t.Fatal(err)
	}
	d, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestParse_ReadsTheProbeAsSectionsKeyedByHeadingID(t *testing.T) {
	d := probe(t)
	if d.Title != "Round-trip probe (fixture)" || d.RevisionID != "fake-revision-0001" || d.DocumentID != "fake-doc-id-0000000001" {
		t.Fatalf("doc = %q %q %q", d.Title, d.RevisionID, d.DocumentID)
	}
	want := []struct {
		id    string
		level int
		title string
	}{{"h.fakeh1aaaaa", 1, "Probe title"}, {"h.fakeh2aaaaa", 2, "Section A renamed"}, {"h.fakeh3aaaaa", 3, "Subsection A.1"},
		{"h.fakeh2bbbbb", 2, "Section B"}, {"h.fakeh2ccccc", 2, "Section C"}}
	if len(d.Sections) != len(want) || d.PreBody != "" {
		t.Fatalf("sections = %d, pre = %q", len(d.Sections), d.PreBody)
	}
	for i, w := range want {
		s := d.Sections[i]
		if s.HeadingID != w.id || s.Level != w.level || s.Title != w.title {
			t.Fatalf("section %d = %s %d %q, want %v", i, s.HeadingID, s.Level, s.Title, w)
		}
	}
}

// The reader's Markdown for each section of the probe: what is kept (bold,
// italic, links, code, lists, a table's text, a quote, a code block without
// its language) and what is dropped (a suggested insertion, spacer
// paragraphs).
func TestParse_ReadsTheProbesTextAsMarkdown(t *testing.T) {
	d := probe(t)
	want := []string{
		"Intro paragraph before the first section, with **bold**, *italic*, `inline code` and a [link](https://example.com).",
		"Body of section A, edited by the probe.\n\n- bullet one\n- bullet two\n    - nested bullet\n\n1. first\n2. second",
		"Text in A.1.",
		"| Col 1 | Col 2 |\n| --- | --- |\n| a | b |\n\n> A blockquote.\n\n```\nfunc main() {}\n```",
		"Last section with ~~strike~~ text.",
	}
	for i, w := range want {
		if d.Sections[i].Body != w {
			t.Fatalf("section %q body =\n%q\nwant\n%q", d.Sections[i].Title, d.Sections[i].Body, w)
		}
	}
}

// A section holding what a write would lose is marked, so it is never written
// over: a pending suggestion, a table.
func TestParse_MarksSectionsAWriteWouldLoseTextOf(t *testing.T) {
	d := probe(t)
	if !strings.Contains(d.Sections[0].Opaque, "suggestion") {
		t.Errorf("a heading with a suggested insertion is writable: %q", d.Sections[0].Opaque)
	}
	if d.Sections[3].Opaque != "a table" {
		t.Errorf("a section with a table is writable: %q", d.Sections[3].Opaque)
	}
	for _, i := range []int{1, 2, 4} {
		if d.Sections[i].Opaque != "" {
			t.Errorf("section %q is opaque: %q", d.Sections[i].Title, d.Sections[i].Opaque)
		}
	}
}

// Every body read is in canonical form, so a sync comparing it with a
// document's canonical text never sees a spelling difference as an edit.
func TestCanonical_ReaderOutputIsAFixedPoint(t *testing.T) {
	d := probe(t)
	for _, s := range d.Sections {
		if c := Canonical(s.Body); c != s.Body {
			t.Errorf("section %q: Canonical(body) = %q, want %q", s.Title, c, s.Body)
		}
	}
	for _, in := range []string{
		"__bold__ and _it_", "* a\n* b\n\n  * c", "text with \\*stars\\*", "1) one\n2) two", "line one  \nline two",
		"[x](https://e.com) <https://f.com>", "***both***", "*a **b***", "`` a`b ``", "> q1\n>\n> q2", "~~~go\nx := 1\n~~~",
		"emoji 🦀 and ü", "# not a heading\\", "a | b", "1. 2. 3.",
	} {
		c := Canonical(in)
		if Canonical(c) != c {
			t.Errorf("Canonical(%q) = %q is not a fixed point (%q)", in, c, Canonical(c))
		}
	}
}

func TestCanonical_ReadsSpellingsAsOneForm(t *testing.T) {
	for in, want := range map[string]string{
		"__bold__":           "**bold**",
		"_it_":               "*it*",
		"* a\n* b":           "- a\n- b",
		"~~~go\nx := 1\n~~~": "```\nx := 1\n```",
		"1) one\n1) two":     "1. one\n2. two",
		"*a **b***":          "*a* ***b***",
	} {
		if got := Canonical(in); got != want {
			t.Errorf("Canonical(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDocID_TakesAnIDOrADocsURLOnly(t *testing.T) {
	for in, want := range map[string]string{
		"1Abc_def-GHIjklmnop": "1Abc_def-GHIjklmnop",
		"https://docs.google.com/document/d/1Abc_def-GHIjklmnop/edit":    "1Abc_def-GHIjklmnop",
		"https://docs.google.com/document/u/0/d/1Abc_def-GHIjklmnop/":    "1Abc_def-GHIjklmnop",
		"https://docs.google.com/document/d/1Abc_def-GHIjklmnop?tab=t.0": "1Abc_def-GHIjklmnop",
	} {
		got, err := DocID(in)
		if err != nil || got != want {
			t.Errorf("DocID(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "short", "../../etc/passwd", "https://evil.example.com/document/d/1Abc_def-GHIjklmnop", "https://docs.google.com/spreadsheets/d/1Abc_def-GHIjklmnop", "a b c d e f g h"} {
		if _, err := DocID(bad); err == nil {
			t.Errorf("DocID(%q) was taken", bad)
		}
	}
}

func TestParse_RefusesADocWithSeveralTabsOrNoBody(t *testing.T) {
	if _, err := Parse([]byte(`{"documentId":"x","revisionId":"r","tabs":[{"documentTab":{"body":{"content":[]}}},{"documentTab":{"body":{"content":[]}}}]}`)); !errors.Is(err, ErrSeveralTabs) {
		t.Errorf("two tabs: %v", err)
	}
	if _, err := Parse([]byte(`{"documentId":"x","tabs":[]}`)); !errors.Is(err, ErrNotADoc) {
		t.Errorf("no revision, no body: %v", err)
	}
	if _, err := Parse([]byte(`not json`)); !errors.Is(err, ErrNotADoc) {
		t.Errorf("not json: %v", err)
	}
}

// Markdown the writer cannot render is refused, never written lossily.
func TestToModel_RefusesWhatADocWouldLose(t *testing.T) {
	for _, in := range []string{
		"| a | b |\n| --- | --- |\n| 1 | 2 |",
		"![img](https://e.com/i.png)",
		"<b>raw</b> html",
		"---",
		"### a heading in a body",
		"[relative](docs/other.md)",
		"1. one\n    - bullet under a number",
		"- item\n\n  second paragraph of the item",
	} {
		if _, err := toModel(in); !errors.Is(err, ErrUnrenderable) {
			t.Errorf("toModel(%q) = %v, want refused", in, err)
		}
	}
}

// An embed is text to a Google Doc, whatever its target holds, and text typed there
// reads back as text: what it reads as and its canonical form are one.
func TestCanonical_AnEmbedIsTheTextItIs(t *testing.T) {
	for src, want := range map[string]string{
		"see ![[/kb/my_doc]] and [[/kb/link]]": `see !\[\[/kb/my\_doc\]\] and \[\[/kb/link\]\]`,
		"![[/kb/_drafts/x_]] end":              `!\[\[/kb/\_drafts/x\_\]\] end`,
		"![[a*b*]] **![[Q&A]]**":               `!\[\[a\*b\*\]\] **!\[\[Q&A\]\]**`,
		"![[/kb/a]](x)":                        `!\[\[/kb/a\]\](x)`,
		"![[a&amp;b <i>]]":                     `!\[\[a\&amp;b \<i\>\]\]`,
		"`![[/kb/a]]`":                         "`![[/kb/a]]`",
	} {
		if got := Canonical(src); got != want || Canonical(got) != got {
			t.Errorf("Canonical(%q) = %q (again %q), want %q", src, got, Canonical(got), want)
		}
	}
}

// Restore gives back only what this side's version of the part holds: as an
// embed, and as often. What it gives still compares as the remote's text,
// also in a section with a table, which the writer cannot render.
func TestRestore_GivesBackThePartsOwnEmbeds(t *testing.T) {
	const table = "\n\n| h |\n| --- |\n| "
	for name, c := range map[string]struct{ local, body, want string }{
		"odd targets":       {"![[/kb/_drafts/x]] b ![[Q&A]](x)", `a !\[\[/kb/\_drafts/x\]\] b !\[\[Q&A\]\](x) c`, "a ![[/kb/_drafts/x]] b ![[Q&A]](x) c"},
		"typed there":       {"![[/a]]", `!\[\[/a\]\] !\[\[/b\]\]`, `![[/a]] !\[\[/b\]\]`},
		"typed there again": {"![[/a]]", `!\[\[/a\]\] !\[\[/a\]\]`, `![[/a]] !\[\[/a\]\]`},
		"shown as text":     {`show !\[\[/a\]\]`, `show !\[\[/a\]\] more`, `show !\[\[/a\]\] more`},
		"held in code only": {"`![[/a]]` " + `!\[\[/a\]\]`, "`![[/a]]` " + `!\[\[/a\]\] more`, "`![[/a]]` " + `!\[\[/a\]\] more`},
		"after a backslash": {`\![[/a]]`, `!\[\[/a\]\] more`, `!\[\[/a\]\] more`},
		"text, then embed":  {`!\[\[/a\]\] ![[/a]]`, `!\[\[/a\]\] !\[\[/a\]\] more`, `!\[\[/a\]\] ![[/a]] more`},
		"one of them gone":  {`!\[\[/a\]\] ![[/a]]`, `!\[\[/a\]\] more`, `!\[\[/a\]\] more`},
		"escaped in code":   {"![[/a]]", "`!\\[\\[/a\\]\\]` " + `!\[\[/a\]\]`, "`!\\[\\[/a\\]\\]` ![[/a]]"},
		"spaces in it":      {"![[A  B]]", `!\[\[A  B\]\] !\[\[A B\]\]`, `![[A  B]] !\[\[A B\]\]`},
		"in a table":        {"x" + table + "![[/a]] |", "x" + table + `!\[\[/a\]\] edited |`, "x" + table + "![[/a]] edited |"},
		"beside a table":    {"![[/a]]" + table + "c |", `!\[\[/a\]\] edited` + table + "c |", "![[/a]] edited" + table + "c |"},
	} {
		got := embed.Restore(c.body, c.local, Canonical)
		if got != c.want {
			t.Errorf("%s: Restore = %q, want %q", name, got, c.want)
		}
		if Canonical(got) != c.body {
			t.Errorf("%s: the restored text compares as %q, want the remote's %q", name, Canonical(got), c.body)
		}
	}
}

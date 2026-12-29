package skybits

import (
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/docremote/embed"
)

// probeHTML is read_document's answer for the P0 scratch document (RFC IC
// P0), as the Skybits server served it on 2026-12-14.
const probeHTML = "<!-- @TNp08dtLoR -->\n<h1>Overview</h1>\n<p>Plain paragraph with <strong>bold</strong>, <em>italic</em>, <code>inline code</code> and a <a href=\"https://example.com\">link</a>.</p>\n\n<!-- @gXwk4mqYdc -->\n<h2>Lists</h2>\n<ul>\n<li>one</li>\n<li>\ntwo\n<ul>\n<li>nested</li>\n</ul>\n</li>\n</ul>\n<ol>\n<li>first</li>\n<li>second</li>\n</ol>\n\n<!-- @8idUJ4PLbW -->\n<h2>Table</h2>\n<table>\n<thead>\n<tr><th><p>a</p></th><th><p>b</p></th></tr>\n</thead>\n<tbody>\n<tr><td><p>1</p></td><td><p>2</p></td></tr>\n</tbody>\n</table>\n\n<!-- @h7stJISeRC -->\n<h2>Code</h2>\n<pre><code lang=\"go\">func main() {}</code></pre>\n<blockquote>\n<p>A quote.</p>\n</blockquote>\n<ul data-type=\"tasklist\">\n<li data-checked=\"true\">done item</li>\n<li data-checked=\"false\">open item</li>\n</ul>\n<p>Footnote-ish<sup>1</sup> and <s>strike</s> and <u>under</u>.</p>\n<hr>\n<p>after rule</p>\n\n<!-- @CWL7JEpXQf -->\n<h1>Second top</h1>\n<p>Text under the second heading.</p>\n\n<!-- @rQGYetl5R8 -->\n<h3>Deep heading</h3>\n<p>Image below.</p>\n<p></p>\n<img src=\"https://upload.wikimedia.org/wikipedia/commons/4/47/PNG_transparency_demonstration_1.png\" alt=\"probe image\" data-nodeId=\"7AKnS8fFez\">\n<p>Mention-like text @someone and a footnote[^1].</p>"

func TestParse_KeepsEachSectionsNodeIDLevelTitleAndServedHTML(t *testing.T) {
	d, err := Parse(probeHTML)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		id    string
		level int
		title string
	}{{"TNp08dtLoR", 1, "Overview"}, {"gXwk4mqYdc", 2, "Lists"}, {"8idUJ4PLbW", 2, "Table"}, {"h7stJISeRC", 2, "Code"},
		{"CWL7JEpXQf", 1, "Second top"}, {"rQGYetl5R8", 3, "Deep heading"}}
	if len(d.Sections) != len(want) || d.Pre != "" {
		t.Fatalf("sections = %d, pre = %q", len(d.Sections), d.Pre)
	}
	for i, w := range want {
		s := d.Sections[i]
		if s.NodeID != w.id || s.Level != w.level || s.Title != w.title {
			t.Fatalf("section %d = %s %d %q, want %v", i, s.NodeID, s.Level, s.Title, w)
		}
		// Raw is a substring of what was served: the pattern a write matches.
		if !strings.Contains(probeHTML, s.Raw) || strings.Contains(s.Raw, "<!--") {
			t.Fatalf("section %s raw is not the served HTML: %q", s.NodeID, s.Raw)
		}
	}
	if d.Sections[4].Raw != "<h1>Second top</h1>\n<p>Text under the second heading.</p>" {
		t.Fatalf("raw = %q", d.Sections[4].Raw)
	}
}

func TestToMarkdown_ReadsTheProbeCorpus(t *testing.T) {
	d, err := Parse(probeHTML)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"TNp08dtLoR": "Plain paragraph with **bold**, *italic*, `inline code` and a [link](https://example.com).",
		"gXwk4mqYdc": "- one\n- two\n  - nested\n\n1. first\n2. second",
		"8idUJ4PLbW": "| a | b |\n| --- | --- |\n| 1 | 2 |",
		"h7stJISeRC": "```go\nfunc main() {}\n```\n\n> A quote.\n\n- [x] done item\n- [ ] open item\n\nFootnote-ish1 and ~~strike~~ and under.\n\n---\n\nafter rule",
		"CWL7JEpXQf": "Text under the second heading.",
		"rQGYetl5R8": "Image below.\n\n![probe image](https://upload.wikimedia.org/wikipedia/commons/4/47/PNG_transparency_demonstration_1.png)\n\nMention-like text @someone and a footnote\\[^1\\].",
	}
	for _, s := range d.Sections {
		if s.Body != want[s.NodeID] {
			t.Fatalf("section %s body =\n%q\nwant\n%q", s.NodeID, s.Body, want[s.NodeID])
		}
	}
}

// A section read from Skybits is already in canonical form, so a trip out and
// back changes nothing: a sync that writes it reads back what it wrote.
func TestCanonical_IsAFixedPointForSkybitsText(t *testing.T) {
	d, err := Parse(probeHTML)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range d.Sections {
		if got := Canonical(s.Body); got != s.Body {
			t.Fatalf("section %s: canonical =\n%q\nwant\n%q", s.NodeID, got, s.Body)
		}
	}
}

// A chunk's Markdown in its other spellings reads back in one form, and that
// form is stable.
func TestCanonical_FoldsSpellingsAndIsIdempotent(t *testing.T) {
	cases := map[string]string{
		"__bold__ and _it_":                   "**bold** and *it*",
		"* one\n* two":                        "- one\n- two",
		"snake_case and a_b":                  "snake_case and a_b",
		"1) first\n2) second":                 "1. first\n2. second",
		"```\ncode\n```":                      "```\ncode\n```",
		"a <u>raw</u> tag":                    "a raw tag",
		"![local](asset:abc) img":             "local img",
		"- [x] done\n- [ ] open":              "- [x] done\n- [ ] open",
		"text with * star and # hash":         "text with \\* star and # hash",
		"\\# not a heading":                   "\\# not a heading",
		"line one  \nline two":                "line one\\\nline two",
		"| h |\n|---|\n| c \\| d |":           "| h |\n| --- |\n| c \\| d |",
		"Fish &amp; chips, and &copy; signs.": "Fish & chips, and © signs.",
	}
	for in, want := range cases {
		got := Canonical(in)
		if got != want {
			t.Fatalf("Canonical(%q) = %q, want %q", in, got, want)
		}
		if again := Canonical(got); again != got {
			t.Fatalf("Canonical is not idempotent on %q: %q", got, again)
		}
	}
}

func TestToHTML_WritesTaskListsAsSkybitsKeepsThemAndNeverRawHTML(t *testing.T) {
	h, err := ToHTML("- [x] done\n- [ ] open\n\n<script>alert(1)</script>\n\n[x](javascript:alert(1))")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h, `<ul data-type="tasklist">`) || !strings.Contains(h, `<li data-checked="true">`) || strings.Contains(h, "<input") {
		t.Fatalf("task list = %q", h)
	}
	if strings.Contains(h, "<script") || strings.Contains(h, "javascript:") {
		t.Fatalf("raw HTML or a dangerous link went out: %q", h)
	}
}

func TestSectionHTML_PutsAnEscapedHeadingFirst(t *testing.T) {
	h, err := SectionHTML(2, "A <b> & c", "body")
	if err != nil {
		t.Fatal(err)
	}
	if h != "<h2>A &lt;b&gt; &amp; c</h2>\n<p>body</p>" {
		t.Fatalf("section = %q", h)
	}
	d, err := Parse("<!-- @x1 -->\n" + h)
	if err != nil || d.Sections[0].Title != "A <b> & c" || d.Sections[0].Body != "body" {
		t.Fatalf("read back = %+v, %v", d, err)
	}
}

func TestParse_KeepsTheTextBeforeTheFirstSection(t *testing.T) {
	d, err := Parse("<p>Intro <em>text</em>.</p>\n\n<!-- @a1 -->\n<h1>One</h1>\n<p>x</p>")
	if err != nil {
		t.Fatal(err)
	}
	if d.Pre != "<p>Intro <em>text</em>.</p>" || d.PreBody != "Intro *text*." || len(d.Sections) != 1 {
		t.Fatalf("doc = %+v", d)
	}
}

func TestParse_RefusesASectionThatIsNotAHeadingAndAMarkerUsedTwice(t *testing.T) {
	if _, err := Parse("<!-- @a1 -->\n<p>no heading</p>"); err == nil {
		t.Fatal("a section without a heading was read")
	}
	if _, err := Parse("<!-- @a1 -->\n<h1>x</h1>\n<!-- @a1 -->\n<h1>y</h1>"); err == nil {
		t.Fatal("a marker used twice was read")
	}
}

func TestDocID_TakesAnIDOrADocumentURLOnly(t *testing.T) {
	for in, want := range map[string]string{
		"f948b718-337f-4768-97e9-0454ca80fbdd":                               "f948b718-337f-4768-97e9-0454ca80fbdd",
		"https://skybits.ai/documents/abc123":                                "abc123",
		"https://skybits.ai/documents/abc123?x=1":                            "abc123",
		"https://skybits.ai/documents/f948b718-337f-4768-97e9-0454ca80fbdd/": "f948b718-337f-4768-97e9-0454ca80fbdd",
	} {
		if got, err := DocID(in); err != nil || got != want {
			t.Fatalf("DocID(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "../x", "a b", "http://skybits.ai/documents/x", "https://skybits.ai/other/x", "https://x/documents/a%2Fb"} {
		if _, err := DocID(bad); err == nil {
			t.Fatalf("DocID(%q) was taken", bad)
		}
	}
}

// An embed is text to Skybits, whatever its target holds, and text typed there
// reads back as text: what it reads as and its canonical form are one.
func TestCanonical_AnEmbedIsTheTextItIs(t *testing.T) {
	for src, want := range map[string]string{
		"see ![[/kb/my_doc]] and [[/kb/link]]": `see !\[\[/kb/my_doc\]\] and \[\[/kb/link\]\]`,
		"![[/kb/_drafts/x_]] end":              `!\[\[/kb/\_drafts/x\_\]\] end`,
		"![[a*b*]] **![[Q&A]]**":               `!\[\[a\*b\*\]\] **!\[\[Q&A\]\]**`,
		"![[/kb/a]](x)":                        `!\[\[/kb/a\]\](x)`,
		"![[a&amp;b <i>]]":                     `!\[\[a\&amp;b \<i>\]\]`,
		"`![[/kb/a]]`":                         "`![[/kb/a]]`",
	} {
		if got := Canonical(src); got != want || Canonical(got) != got {
			t.Errorf("Canonical(%q) = %q (again %q), want %q", src, got, Canonical(got), want)
		}
	}
}

// An embed split over nodes, and text outside a paragraph, read as text.
func TestToMarkdown_TypedEmbedsReadAsTextInTheirCanonicalForm(t *testing.T) {
	for in, want := range map[string]string{
		"<p>![[/kb/a]]<u></u>(x)</p>":         `!\[\[/kb/a\]\](x)`,
		"<p>!<span>[[/kb/a]]</span></p>":      `!\[\[/kb/a\]\]`,
		`<p>\![[/kb/a]]</p>`:                  `\\!\[\[/kb/a\]\]`,
		"<blockquote>![[/kb/a]]</blockquote>": `> !\[\[/kb/a\]\]`,
	} {
		got, err := ToMarkdown(in)
		if err != nil || got != want || Canonical(got) != got {
			t.Errorf("ToMarkdown(%q) = %q %v (canonical %q), want %q", in, got, err, Canonical(got), want)
		}
	}
}

// Restore gives back only what this side's version of the part holds: as an
// embed, and as often. What it gives still compares as the remote's text.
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
		"spaces in it":      {"![[A  B]] ![[C\tD]]", `!\[\[A B\]\] !\[\[C D\]\] more`, "![[A  B]] ![[C\tD]] more"},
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

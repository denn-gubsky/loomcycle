// Package embed carries a loomcycle embed, `![[target]]`, across a remote that
// keeps rich text (a Skybits doc, a Google Doc), which holds it as plain text.
//
// Out: Parser makes the sync's Markdown reader take an embed as the text it
// is, whatever its target holds (`_drafts`, `a*b*`), instead of reading
// emphasis, an image or an entity inside it.
//
// In: the remote's reader escapes plain text, so an embed comes back as
// `!\[\[target\]\]`, which embeds nothing. That is right for a line someone
// typed there as text. Restore gives back the embeds this side's version of the
// same part holds, so an edit made there beside one does not turn it into plain
// text.
//
// The Document tool expands an embed wherever it finds one in a body, so what a
// reader copies outside its text must not hold one either: a URL goes through
// EscapeURL, and a code block's language with brackets is dropped.
//
// The text of code is the exception: it cannot be escaped, so an embed line
// typed there inside code comes in as written. A writer of the remote can make
// this side embed a document that way.
package embed

import (
	"regexp"
	"sort"
	"strings"

	"github.com/yuin/goldmark"
	gast "github.com/yuin/goldmark/ast"
	east "github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

var (
	// lineRe is an embed at the start of what is left of a line.
	lineRe = regexp.MustCompile(`^!\[\[[^\[\]\r\n]+\]\]`)
	// textRe is an embed's text anywhere in a parsed text.
	textRe = regexp.MustCompile(`!\[\[[^\[\]\r\n\x00]+\]\]`)

	md = goldmark.New(goldmark.WithExtensions(east.Table, east.Strikethrough, east.TaskList), goldmark.WithParserOptions(Parser())).Parser()
)

// startAttr is the attribute an embed's node carries: where it starts in the
// source.
const startAttr = "loom-embed-start"

// Parser is the option that makes goldmark read an embed as literal text. It
// runs before the link parser (200), which would read `![[a]](b)` as an image,
// and leaves code spans alone.
func Parser() parser.Option {
	return parser.WithInlineParsers(util.Prioritized(inline{}, 150))
}

type inline struct{}

func (inline) Trigger() []byte { return []byte{'!'} }

func (inline) Parse(_ gast.Node, block text.Reader, _ parser.Context) gast.Node {
	line, seg := block.PeekLine()
	m := lineRe.Find(line)
	if m == nil {
		return nil
	}
	s := gast.NewString(append([]byte(nil), m...))
	s.SetRaw(true) // no entity or backslash in it is resolved
	s.SetAttributeString(startAttr, seg.Start)
	block.Advance(len(m))
	return s
}

// EscapeURL is a URL with its square brackets percent-encoded, so that no embed
// stands in it.
func EscapeURL(u string) string {
	return strings.NewReplacer("[", "%5B", "]", "%5D").Replace(u)
}

// UnescapeText is a Markdown text node as the text it stands for. An escaped
// `&` starts no entity, so `\&amp;` is the text "&amp;".
func UnescapeText(b []byte) string {
	var out strings.Builder
	resolve := func(s []byte) { out.Write(util.ResolveNumericReferences(util.ResolveEntityNames(s))) }
	last := 0
	for i := 0; i+1 < len(b); i++ {
		if b[i] == '\\' && util.IsPunct(b[i+1]) {
			resolve(b[last:i])
			out.WriteByte(b[i+1])
			i++
			last = i + 1
		}
	}
	resolve(b[last:])
	return out.String()
}

// occurrence is an embed's text in a Markdown source, outside code: an embed,
// or (real false) text that only shows one, such as `!\[\[target\]\]`.
type occurrence struct {
	text  string
	real  bool
	start int // in the source; only of a real one
}

// reading is a Markdown source as scan reads it.
type reading struct {
	occs []occurrence
	code [][2]int // the source's code, as byte ranges
	// text is all the source says, its blocks and styles marked: two sources
	// with one text differ only in what is written as an embed.
	text string
}

func scan(src string) reading {
	var r reading
	var b strings.Builder
	real := map[int]int{} // offset in b: start in src
	b0 := []byte(src)
	code := func(seg text.Segment) {
		r.code = append(r.code, [2]int{seg.Start, seg.Stop})
		// No embed's text is found in code.
		b.WriteString(strings.ReplaceAll(string(seg.Value(b0)), "[", "\x01"))
	}
	_ = gast.Walk(md.Parse(text.NewReader(b0)), func(n gast.Node, entering bool) (gast.WalkStatus, error) {
		switch v := n.(type) {
		case *gast.Text:
			if entering {
				b.WriteString(UnescapeText(v.Segment.Value(b0)))
				if v.SoftLineBreak() || v.HardLineBreak() {
					b.WriteByte('\n')
				}
			}
			return gast.WalkContinue, nil
		case *gast.String:
			if entering {
				if at, ok := v.AttributeString(startAttr); ok {
					real[b.Len()], _ = at.(int)
				}
				b.Write(v.Value)
			}
			return gast.WalkContinue, nil
		}
		b.WriteString("\x00" + n.Kind().String() + "\x00")
		if !entering {
			return gast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *gast.CodeSpan:
			for c := v.FirstChild(); c != nil; c = c.NextSibling() {
				if t, ok := c.(*gast.Text); ok {
					code(t.Segment)
				}
			}
			return gast.WalkSkipChildren, nil
		case *gast.CodeBlock, *gast.FencedCodeBlock, *gast.HTMLBlock:
			for i := 0; i < n.Lines().Len(); i++ {
				code(n.Lines().At(i))
			}
			return gast.WalkSkipChildren, nil
		}
		return gast.WalkContinue, nil
	})
	r.text = b.String()
	for _, m := range textRe.FindAllStringIndex(r.text, -1) {
		start, ok := real[m[0]]
		r.occs = append(r.occs, occurrence{text: r.text[m[0]:m[1]], real: ok, start: start})
	}
	return r
}

func (r reading) inCode(at int) bool {
	for _, c := range r.code {
		if at >= c[0] && at < c[1] {
			return true
		}
	}
	return false
}

// Escape is src with each embed written as plain text: escape's form of it.
// It is for a text a canonical form cannot be made of otherwise.
func Escape(src string, escape func(string) string) string {
	occs := scan(src).occs
	for i := len(occs) - 1; i >= 0; i-- {
		if o := occs[i]; o.real && strings.HasPrefix(src[o.start:], o.text) {
			src = src[:o.start] + escape(o.text) + src[o.start+len(o.text):]
		}
	}
	return src
}

// Restore is body, a part's text as the remote's reader gives it, with the
// embeds that local, this side's version of the part, holds written as embeds
// again. canonical is the form that reader gives a text.
//
// An embed comes back at most as often as local holds it, first ones first.
// Where local also shows the same embed as text, the two cannot be told apart
// in body, so they are matched by their order, and only while body has as many
// as local: a text its author wrote as text is not made an embed.
func Restore(body, local string, canonical func(string) string) string {
	held := map[string][]occurrence{} // by the text the reader gives
	literal, embeds := map[string]bool{}, false
	for _, o := range scan(local).occs {
		plain := canonical(o.text)
		held[plain] = append(held[plain], o)
		literal[plain] = literal[plain] || !o.real
		embeds = embeds || o.real
	}
	if !embeds {
		return body
	}
	type edit struct {
		at       int
		from, to string
	}
	var edits []edit
	was := scan(body)
	for plain, occs := range held {
		if plain == "" {
			continue
		}
		var at []int
		for from := 0; ; {
			i := strings.Index(body[from:], plain)
			if i < 0 {
				break
			}
			if !was.inCode(from + i) {
				at = append(at, from+i)
			}
			from += i + len(plain)
		}
		if literal[plain] && len(at) != len(occs) {
			continue
		}
		for i := 0; i < min(len(at), len(occs)); i++ {
			if occs[i].real {
				edits = append(edits, edit{at[i], plain, occs[i].text})
			}
		}
	}
	// From the end, so that the places before stay right.
	sort.Slice(edits, func(i, j int) bool { return edits[i].at > edits[j].at })
	apply := func(s string, e edit) string { return s[:e.at] + e.to + s[e.at+len(e.from):] }
	all := body
	for _, e := range edits {
		all = apply(all, e)
	}
	if scan(all).text == was.text {
		return all
	}
	// One of them would change what the text says where it stands (a `|` in a
	// table's cell): that one stays as it is.
	for _, e := range edits {
		if one := apply(body, e); scan(one).text == was.text {
			body = one
		}
	}
	return body
}

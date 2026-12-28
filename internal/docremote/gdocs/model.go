package gdocs

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/yuin/goldmark"
	gast "github.com/yuin/goldmark/ast"
	east "github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	"github.com/denn-gubsky/loomcycle/internal/docremote/embed"
)

// The model is the shape both sides meet in: a body as a list of paragraphs,
// each a list of styled runs. The reader turns a Google Doc's paragraphs into
// it; the writer turns a chunk's Markdown into it and then into batchUpdate
// requests. Markdown is read into the model and written out of it here, so a
// text's canonical form is a trip through the model and back.

// run is a stretch of text with one style. A line break inside a paragraph
// is "\v", as the Docs API spells it.
type run struct {
	text                       string
	bold, italic, strike, code bool
	link                       string
}

func (r run) sameStyle(o run) bool {
	return r.bold == o.bold && r.italic == o.italic && r.strike == o.strike && r.code == o.code && r.link == o.link
}

// List kinds of a paragraph.
const (
	listNone = iota
	listBullet
	listOrdered
)

// para is one paragraph of a body. heading is set only for a new section's
// heading in the writer (1-6); a body never holds one.
type para struct {
	runs    []run
	list    int
	level   int
	quote   bool
	code    bool
	heading int
}

func (p para) text() string {
	var b strings.Builder
	for _, r := range p.runs {
		b.WriteString(r.text)
	}
	return b.String()
}

// UnrenderableError is Markdown the writer cannot render as Google Doc
// paragraphs without losing something: a table, an image, raw HTML, a heading
// inside a part's text. The part is refused; nothing is written lossily.
type UnrenderableError struct{ What string }

func (e *UnrenderableError) Error() string {
	return "the text holds " + e.What + ", which this sync cannot write to a Google Doc"
}

// ErrUnrenderable matches every UnrenderableError (errors.Is).
var ErrUnrenderable = errors.New("unrenderable")

func (e *UnrenderableError) Is(target error) bool { return target == ErrUnrenderable }

func unrenderable(what string) error { return &UnrenderableError{What: what} }

// MaxMarkdownBytes bounds the Markdown the writer reads.
const MaxMarkdownBytes = 8 << 20

var mdParser = goldmark.New(goldmark.WithExtensions(east.Table, east.Strikethrough), goldmark.WithParserOptions(embed.Parser())).Parser()

// toModel reads a part's Markdown as paragraphs.
func toModel(src string) ([]para, error) {
	if len(src) > MaxMarkdownBytes {
		return nil, fmt.Errorf("gdocs: the text is over %d bytes", MaxMarkdownBytes)
	}
	b := []byte(src)
	doc := mdParser.Parse(text.NewReader(b))
	var out []para
	for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
		ps, err := blockToModel(n, b)
		if err != nil {
			return nil, err
		}
		out = append(out, ps...)
	}
	out = normalize(out)
	// A list is written with one bullet preset, whose glyphs are all numbers
	// or all bullets at every level: a nested item of the other kind would
	// read back changed.
	kind := listNone
	for _, p := range out {
		switch {
		case p.list == listNone:
			kind = listNone
		case p.level == 0:
			kind = p.list
		case kind != listNone && p.list != kind:
			return nil, unrenderable("a list nesting bulleted and numbered items")
		}
	}
	return out, nil
}

func blockToModel(n gast.Node, src []byte) ([]para, error) {
	switch v := n.(type) {
	case *gast.Paragraph, *gast.TextBlock:
		runs, err := inlinesToModel(v, src, run{})
		if err != nil {
			return nil, err
		}
		return []para{{runs: runs}}, nil
	case *gast.Heading:
		return nil, unrenderable("a heading inside a part's text")
	case *gast.List:
		return listToModel(v, src, 0)
	case *gast.Blockquote:
		var out []para
		for c := v.FirstChild(); c != nil; c = c.NextSibling() {
			if _, ok := c.(*gast.Paragraph); !ok {
				return nil, unrenderable("a quote holding more than paragraphs")
			}
			runs, err := inlinesToModel(c, src, run{})
			if err != nil {
				return nil, err
			}
			out = append(out, para{runs: runs, quote: true})
		}
		return out, nil
	case *gast.FencedCodeBlock, *gast.CodeBlock:
		var out []para
		lines := n.Lines()
		for i := 0; i < lines.Len(); i++ {
			seg := lines.At(i)
			line := strings.TrimRight(string(seg.Value(src)), "\r\n")
			out = append(out, para{code: true, runs: []run{{text: line}}})
		}
		return out, nil
	case *gast.ThematicBreak:
		return nil, unrenderable("a horizontal rule")
	case *gast.HTMLBlock:
		return nil, unrenderable("raw HTML")
	case *extast.Table:
		return nil, unrenderable("a table")
	}
	return nil, unrenderable("a " + n.Kind().String() + " block")
}

func listToModel(l *gast.List, src []byte, level int) ([]para, error) {
	kind := listBullet
	if l.IsOrdered() {
		kind = listOrdered
	}
	var out []para
	for item := l.FirstChild(); item != nil; item = item.NextSibling() {
		texts := 0
		for c := item.FirstChild(); c != nil; c = c.NextSibling() {
			switch v := c.(type) {
			case *gast.TextBlock, *gast.Paragraph:
				texts++
				if texts > 1 {
					return nil, unrenderable("a list item of several paragraphs")
				}
				runs, err := inlinesToModel(v, src, run{})
				if err != nil {
					return nil, err
				}
				out = append(out, para{runs: runs, list: kind, level: level})
			case *gast.List:
				if texts == 0 {
					// A nested list with no text of its own: Docs has no empty
					// item to hang it from.
					return nil, unrenderable("a list item with no text")
				}
				ps, err := listToModel(v, src, level+1)
				if err != nil {
					return nil, err
				}
				out = append(out, ps...)
			default:
				return nil, unrenderable("a list item holding more than text and lists")
			}
		}
	}
	return out, nil
}

// inlinesToModel reads a block's inlines as runs, each carrying the styles of
// the inlines around it (st).
func inlinesToModel(n gast.Node, src []byte, st run) ([]run, error) {
	var out []run
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		switch v := c.(type) {
		case *gast.Text:
			r := st
			r.text = unescapeText(v.Segment.Value(src))
			switch {
			case v.HardLineBreak():
				r.text += "\v"
			case v.SoftLineBreak():
				r.text += " "
			}
			out = append(out, r)
		case *gast.String:
			r := st
			r.text = string(v.Value)
			out = append(out, r)
		case *gast.CodeSpan:
			var b strings.Builder
			for t := v.FirstChild(); t != nil; t = t.NextSibling() {
				if tx, ok := t.(*gast.Text); ok {
					b.Write(tx.Segment.Value(src))
				} else if s, ok := t.(*gast.String); ok {
					b.Write(s.Value)
				}
			}
			r := st
			r.text, r.code = b.String(), true
			out = append(out, r)
		case *gast.Emphasis:
			inner := st
			if v.Level >= 2 {
				inner.bold = true
			} else {
				inner.italic = true
			}
			rs, err := inlinesToModel(v, src, inner)
			if err != nil {
				return nil, err
			}
			out = append(out, rs...)
		case *extast.Strikethrough:
			inner := st
			inner.strike = true
			rs, err := inlinesToModel(v, src, inner)
			if err != nil {
				return nil, err
			}
			out = append(out, rs...)
		case *gast.Link:
			dest := string(v.Destination)
			if !linkable(dest) {
				return nil, unrenderable("a link that is not an http(s) or mailto URL (" + truncate(dest, 60) + ")")
			}
			inner := st
			inner.link = dest
			rs, err := inlinesToModel(v, src, inner)
			if err != nil {
				return nil, err
			}
			out = append(out, rs...)
		case *gast.AutoLink:
			url := string(v.URL(src))
			label := string(v.Label(src))
			if v.AutoLinkType == gast.AutoLinkEmail && !strings.HasPrefix(strings.ToLower(url), "mailto:") {
				url = "mailto:" + url
			}
			if !linkable(url) {
				return nil, unrenderable("a link that is not an http(s) or mailto URL")
			}
			r := st
			r.text, r.link = label, url
			out = append(out, r)
		case *gast.Image:
			return nil, unrenderable("an image")
		case *gast.RawHTML:
			return nil, unrenderable("raw HTML")
		default:
			return nil, unrenderable("an inline " + c.Kind().String())
		}
	}
	return out, nil
}

// unescapeText is a text node as the text it stands for. An escaped `&` starts
// no entity, so `\&amp;`, which escapeText writes for the text "&amp;", reads
// back as that text.
func unescapeText(b []byte) string {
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

// linkable is a link destination a Google Doc takes: an absolute http(s) or
// mailto URL. A relative link would fail the whole batch, so it is refused
// before it is sent.
func linkable(u string) bool {
	l := strings.ToLower(u)
	return (strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "mailto:")) &&
		!strings.ContainsAny(u, " \t\r\n")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// normalize merges runs of one style, trims a paragraph's outer spaces (code
// keeps them) and drops paragraphs with no text, as a Google Doc's empty
// spacer paragraphs are dropped when it is read. A list item's level never
// climbs more than one above the item before it.
func normalize(ps []para) []para {
	var out []para
	prevLevel := -1
	for _, p := range ps {
		var rs []run
		for _, r := range p.runs {
			if r.text == "" {
				continue
			}
			if len(rs) > 0 && rs[len(rs)-1].sameStyle(r) {
				rs[len(rs)-1].text += r.text
				continue
			}
			rs = append(rs, r)
		}
		p.runs = rs
		if !p.code {
			p.runs = trimRuns(p.runs)
			if len(p.runs) == 0 {
				continue
			}
		}
		if p.list != listNone {
			if p.level > prevLevel+1 {
				p.level = prevLevel + 1
			}
			prevLevel = p.level
		} else {
			prevLevel = -1
		}
		out = append(out, p)
	}
	return out
}

func trimRuns(rs []run) []run {
	for len(rs) > 0 {
		rs[0].text = strings.TrimLeft(rs[0].text, " \t\v")
		if rs[0].text != "" {
			break
		}
		rs = rs[1:]
	}
	for len(rs) > 0 {
		i := len(rs) - 1
		rs[i].text = strings.TrimRight(rs[i].text, " \t\v")
		if rs[i].text != "" {
			break
		}
		rs = rs[:i]
	}
	return rs
}

// ---- the model as Markdown ----

// fromModel writes paragraphs as Markdown: consecutive code lines one fenced
// block (its language is not kept: a Google Doc does not record one),
// consecutive list items one list, consecutive quote paragraphs one quote.
func fromModel(ps []para) string {
	var blocks []string
	for i := 0; i < len(ps); {
		p := ps[i]
		j := i + 1
		switch {
		case p.code:
			for j < len(ps) && ps[j].code {
				j++
			}
			blocks = append(blocks, codeBlockMD(ps[i:j]))
		case p.list != listNone:
			// A top-level item of the other kind starts a list of its own.
			for j < len(ps) && ps[j].list != listNone && !(ps[j].level == 0 && ps[j].list != p.list) {
				j++
			}
			blocks = append(blocks, listMD(ps[i:j]))
		case p.quote:
			for j < len(ps) && ps[j].quote && !ps[j].code && ps[j].list == listNone {
				j++
			}
			var qs []string
			for _, q := range ps[i:j] {
				qs = append(qs, "> "+strings.ReplaceAll(inlineMD(q.runs), "\n", "\n> "))
			}
			blocks = append(blocks, strings.Join(qs, "\n>\n"))
		default:
			blocks = append(blocks, inlineMD(p.runs))
		}
		i = j
	}
	return strings.Join(blocks, "\n\n")
}

func codeBlockMD(ps []para) string {
	lines := make([]string, len(ps))
	for i, p := range ps {
		lines[i] = strings.ReplaceAll(p.text(), "\v", "\n")
	}
	body := strings.Join(lines, "\n")
	fence := "```"
	for strings.Contains(body, fence) {
		fence += "`"
	}
	return fence + "\n" + body + "\n" + fence
}

func listMD(ps []para) string {
	var lines []string
	counters := map[int]int{}
	for _, p := range ps {
		for l := range counters {
			if l > p.level {
				delete(counters, l)
			}
		}
		counters[p.level]++
		marker := "- "
		if p.list == listOrdered {
			marker = fmt.Sprintf("%d. ", counters[p.level])
		}
		indent := strings.Repeat("    ", p.level)
		body := strings.ReplaceAll(inlineMD(p.runs), "\n", "\n"+indent+strings.Repeat(" ", len(marker)))
		lines = append(lines, indent+marker+body)
	}
	return strings.Join(lines, "\n")
}

// inlineMD writes runs as inline Markdown, nesting styles so that runs sharing
// a style share its delimiters (`*a**b***`, never `*a****b***`). Every line
// is escaped so it cannot start a block of its own.
func inlineMD(rs []run) string {
	s := renderRuns(rs, 0)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = escapeLineStart(l)
	}
	return strings.Join(lines, "\n")
}

// The styles in nesting order, outermost first. code is a leaf.
const (
	styLink = iota
	styStrike
	styBold
	styItalic
	styCode
	styNone
)

func has(r run, s int) bool {
	switch s {
	case styLink:
		return r.link != ""
	case styStrike:
		return r.strike
	case styBold:
		return r.bold
	case styItalic:
		return r.italic
	case styCode:
		return r.code
	}
	return false
}

func without(rs []run, s int) []run {
	out := make([]run, len(rs))
	copy(out, rs)
	for i := range out {
		switch s {
		case styLink:
			out[i].link = ""
		case styStrike:
			out[i].strike = false
		case styBold:
			out[i].bold = false
		case styItalic:
			out[i].italic = false
		}
	}
	return out
}

func renderRuns(rs []run, s int) string {
	if s == styCode {
		var b strings.Builder
		for _, r := range rs {
			if r.code {
				b.WriteString(codeSpan(r.text))
			} else {
				b.WriteString(plainMD(r.text))
			}
		}
		return b.String()
	}
	var b strings.Builder
	for i := 0; i < len(rs); {
		j := i + 1
		in := has(rs[i], s)
		for j < len(rs) && has(rs[j], s) == in && (s != styLink || rs[j].link == rs[i].link) {
			j++
		}
		group := rs[i:j]
		if !in {
			b.WriteString(renderRuns(group, s+1))
		} else {
			inner := renderRuns(without(group, s), s+1)
			switch s {
			case styLink:
				b.WriteString("[" + inner + "](" + linkDest(rs[i].link) + ")")
			case styStrike:
				b.WriteString(wrapInline("~~", inner))
			case styBold:
				b.WriteString(wrapInline("**", inner))
			case styItalic:
				b.WriteString(wrapInline("*", inner))
			}
		}
		i = j
	}
	return b.String()
}

// plainMD is plain text as Markdown: special characters escaped and a line
// break a hard break.
func plainMD(s string) string {
	parts := strings.Split(s, "\v")
	for i, p := range parts {
		parts[i] = escapeText(p)
	}
	return strings.Join(parts, "\\\n")
}

// wrapInline puts a delimiter around inline text, outside its own spaces.
func wrapInline(delim, s string) string {
	t := strings.Trim(s, " ")
	if t == "" {
		return s
	}
	lead := s[:len(s)-len(strings.TrimLeft(s, " "))]
	trail := s[len(strings.TrimRight(s, " ")):]
	return lead + delim + t + delim + trail
}

func linkDest(u string) string {
	if strings.ContainsAny(u, " ()<>") {
		return "<" + strings.NewReplacer("<", "%3C", ">", "%3E").Replace(u) + ">"
	}
	return u
}

func codeSpan(s string) string {
	s = strings.NewReplacer("\v", " ", "\n", " ").Replace(s)
	if s == "" {
		return ""
	}
	fence := "`"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") || (strings.HasPrefix(s, " ") && strings.HasSuffix(s, " ") && strings.TrimSpace(s) != "") {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}

var entityRe = regexp.MustCompile(`^&(#[0-9]+|#[xX][0-9a-fA-F]+|[A-Za-z][A-Za-z0-9]*);`)

// escapeText escapes what would make inline Markdown of plain text.
func escapeText(s string) string {
	var b strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		switch r {
		case '\\', '*', '`', '[', ']', '<', '>', '~', '_', '|':
			b.WriteByte('\\')
		case '&':
			if entityRe.MatchString(string(rs[i:min(len(rs), i+40)])) {
				b.WriteByte('\\')
			}
		}
		b.WriteRune(r)
	}
	return b.String()
}

var ruleRe = regexp.MustCompile(`^(?:(?:-[ \t]*){3,}|(?:\*[ \t]*){3,}|(?:_[ \t]*){3,})$`)

var orderedStartRe = regexp.MustCompile(`^(\d{1,9})([.)])(\s|$)`)

// escapeLineStart escapes what would make a line a block of its own.
func escapeLineStart(line string) string {
	t := strings.TrimLeft(line, " \t")
	switch {
	case t == "":
		return t
	case strings.HasPrefix(t, "#"), strings.HasPrefix(t, "+ "), t == "+", strings.HasPrefix(t, "- "), t == "-", strings.HasPrefix(t, "="):
		return `\` + t
	case ruleRe.MatchString(t):
		return `\` + t
	}
	if m := orderedStartRe.FindStringSubmatchIndex(t); m != nil {
		return t[:m[3]] + `\` + t[m[4]:]
	}
	return t
}

// Canonical is a part's Markdown as it reads back after a trip to a Google
// Doc: the form a sync compares in. A text the writer cannot render is its
// own form (it is refused when it would be written). The form is a fixed
// point: Canonical(Canonical(x)) == Canonical(x).
func Canonical(src string) string {
	cur := strings.TrimSpace(src)
	for i := 0; i < 4; i++ {
		ps, err := toModel(cur)
		if err != nil {
			return cur
		}
		next := fromModel(ps)
		if next == cur {
			return cur
		}
		cur = next
	}
	return cur
}

var spaceRe = regexp.MustCompile(`[ \t\r\n\f\v]+`)

// CanonicalTitle is a heading as it reads back: plain text, spaces collapsed.
func CanonicalTitle(t string) string { return strings.TrimSpace(spaceRe.ReplaceAllString(t, " ")) }

// u16len is s's length in UTF-16 code units: the Docs API's index unit.
func u16len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

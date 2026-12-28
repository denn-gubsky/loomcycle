package skybits

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/yuin/goldmark/util"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/denn-gubsky/loomcycle/internal/docremote/embed"
)

// splitSection cuts a section's own HTML into its heading and the HTML after
// it. The body is cut out of raw by offset, not re-serialised, so it is what
// Skybits served.
func splitSection(raw string) (level int, title, body string, err error) {
	m := headingOpenRe.FindStringSubmatchIndex(raw)
	if m == nil || m[0] != 0 {
		return 0, "", "", ErrNotSections
	}
	tag := raw[m[2]:m[3]]
	closeTag := "</" + tag + ">"
	end := strings.Index(strings.ToLower(raw), closeTag)
	if end < 0 {
		return 0, "", "", ErrNotSections
	}
	level = int(tag[1] - '0')
	nodes, perr := parseFragment(raw[:end+len(closeTag)])
	if perr != nil {
		return 0, "", "", perr
	}
	for _, n := range nodes {
		title += plainText(n)
	}
	return level, collapseSpace(title), strings.TrimSpace(raw[end+len(closeTag):]), nil
}

var headingOpenRe = regexp.MustCompile(`(?i)^<(h[1-6])(?:\s[^>]*)?>`)

func parseFragment(s string) ([]*html.Node, error) {
	ctx := &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body}
	nodes, err := html.ParseFragment(strings.NewReader(s), ctx)
	if err != nil {
		return nil, fmt.Errorf("skybits: read HTML: %w", err)
	}
	return nodes, nil
}

// ToMarkdown reads an HTML fragment (a section's body) as Markdown.
func ToMarkdown(fragment string) (string, error) {
	if len(fragment) > MaxHTMLBytes {
		return "", fmt.Errorf("skybits: the section's HTML is over %d bytes", MaxHTMLBytes)
	}
	nodes, err := parseFragment(fragment)
	if err != nil {
		return "", err
	}
	var blocks []string
	for _, n := range nodes {
		blocks = append(blocks, blockOf(n, 0)...)
	}
	return strings.Join(blocks, "\n\n"), nil
}

// blockOf is n as Markdown blocks.
func blockOf(n *html.Node, depth int) []string {
	if depth > 64 {
		return nil
	}
	switch n.Type {
	case html.TextNode:
		if t := strings.TrimSpace(escapeLines(escapeText(collapseSpace(n.Data)))); t != "" {
			return []string{t}
		}
		return nil
	case html.ElementNode:
	default:
		return nil
	}
	switch n.DataAtom {
	case atom.P:
		if t := strings.TrimSpace(inlineOf(n, depth)); t != "" {
			return []string{escapeLines(t)}
		}
		return nil
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		// A heading Skybits did not mark as a section: as bold text, so it does
		// not start a section of its own here.
		if t := strings.TrimSpace(inlineOf(n, depth)); t != "" {
			return []string{"**" + escapeLines(t) + "**"}
		}
		return nil
	case atom.Ul, atom.Ol:
		if l := listOf(n, depth); l != "" {
			return []string{l}
		}
		return nil
	case atom.Pre:
		return []string{codeBlock(n)}
	case atom.Blockquote:
		var inner []string
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			inner = append(inner, blockOf(c, depth+1)...)
		}
		if len(inner) == 0 {
			return nil
		}
		lines := strings.Split(strings.Join(inner, "\n\n"), "\n")
		for i, l := range lines {
			if l == "" {
				lines[i] = ">"
			} else {
				lines[i] = "> " + l
			}
		}
		return []string{strings.Join(lines, "\n")}
	case atom.Table:
		if t := tableOf(n, depth); t != "" {
			return []string{t}
		}
		return nil
	case atom.Hr:
		return []string{"---"}
	case atom.Img:
		if t := imageOf(n); t != "" {
			return []string{t}
		}
		return nil
	case atom.Script, atom.Style, atom.Template:
		return nil
	}
	// Anything else holding blocks (a div, a figure): its children's blocks.
	var out []string
	var inline strings.Builder
	flush := func() {
		if t := strings.TrimSpace(inline.String()); t != "" {
			out = append(out, escapeLines(t))
		}
		inline.Reset()
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if isBlock(c) {
			flush()
			out = append(out, blockOf(c, depth+1)...)
			continue
		}
		inline.WriteString(inlineOf(c, depth+1))
	}
	flush()
	return out
}

func isBlock(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	switch n.DataAtom {
	case atom.P, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.Ul, atom.Ol, atom.Pre, atom.Blockquote,
		atom.Table, atom.Hr, atom.Div, atom.Figure, atom.Section, atom.Article, atom.Img:
		return true
	}
	return false
}

// inlineOf is n's inline content as Markdown. Text is escaped; whitespace runs
// become one space, as HTML renders them.
func inlineOf(n *html.Node, depth int) string {
	if depth > 64 {
		return ""
	}
	if n.Type == html.TextNode {
		return escapeText(collapseSpace(n.Data))
	}
	if n.Type != html.ElementNode {
		return ""
	}
	kids := func() string {
		var b strings.Builder
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			b.WriteString(inlineOf(c, depth+1))
		}
		return b.String()
	}
	switch n.DataAtom {
	case atom.Strong, atom.B:
		return wrapInline("**", kids())
	case atom.Em, atom.I:
		return wrapInline("*", kids())
	case atom.S, atom.Del, atom.Strike:
		return wrapInline("~~", kids())
	case atom.Code:
		return codeSpan(plainText(n))
	case atom.A:
		href := attr(n, "href")
		text := kids()
		// Markdown has no link in a link's text, and `[[` could open an embed.
		if href == "" || strings.TrimSpace(text) == "" || inLink(n) {
			return text
		}
		return "[" + text + "](" + linkDest(href) + ")"
	case atom.Img:
		return imageOf(n)
	case atom.Br:
		return "\\\n"
	case atom.P, atom.Div:
		// A paragraph inside an inline context (a table cell, a list item):
		// its text, run on.
		return " " + kids() + " "
	case atom.Script, atom.Style, atom.Template:
		return ""
	}
	// u, sup, sub, span, mark, ...: Markdown has no syntax; the text stays.
	return kids()
}

// inLink says whether n stands in the text of a link that is written as one.
func inLink(n *html.Node) bool {
	for p := n.Parent; p != nil; p = p.Parent {
		if p.Type == html.ElementNode && p.DataAtom == atom.A && attr(p, "href") != "" {
			return true
		}
	}
	return false
}

// wrapInline puts a delimiter around inline text, outside its own spaces, so
// `<strong> x </strong>` stays emphasis.
func wrapInline(delim, s string) string {
	t := strings.TrimSpace(s)
	if t == "" {
		return s
	}
	lead := s[:len(s)-len(strings.TrimLeft(s, " "))]
	trail := s[len(strings.TrimRight(s, " ")):]
	return lead + delim + t + delim + trail
}

func imageOf(n *html.Node) string {
	src := attr(n, "src")
	alt := escapeText(collapseSpace(attr(n, "alt")))
	if !strings.HasPrefix(src, "https://") && !strings.HasPrefix(src, "http://") {
		return alt
	}
	return "![" + alt + "](" + linkDest(src) + ")"
}

// linkDest is a URL as a Markdown destination: escaped as ToHTML writes it, so
// that a link compares as itself, and in angle brackets when it holds a
// parenthesis. No URL brings in an embed: its brackets are escaped.
func linkDest(u string) string {
	u = embed.EscapeURL(string(util.URLEscape([]byte(u), false)))
	if strings.ContainsAny(u, " ()<>") {
		return "<" + strings.NewReplacer("<", "%3C", ">", "%3E").Replace(u) + ">"
	}
	return u
}

func codeSpan(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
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

func codeBlock(pre *html.Node) string {
	lang := ""
	text := ""
	if c := firstElement(pre, atom.Code); c != nil {
		lang = attr(c, "lang")
		if lang == "" {
			for _, cls := range strings.Fields(attr(c, "class")) {
				if strings.HasPrefix(cls, "language-") {
					lang = strings.TrimPrefix(cls, "language-")
					break
				}
			}
		}
		text = rawText(c)
	} else {
		text = rawText(pre)
	}
	text = strings.TrimSuffix(text, "\n")
	fence := "```"
	for strings.Contains(text, fence) {
		fence += "`"
	}
	// A language with brackets could be an embed.
	if strings.ContainsAny(lang, " `\r\n[]") {
		lang = ""
	}
	return fence + lang + "\n" + text + "\n" + fence
}

// listOf is a ul or ol as a Markdown list; a nested list is indented under its
// item by the width of the item's marker.
func listOf(n *html.Node, depth int) string {
	ordered := n.DataAtom == atom.Ol
	task := attr(n, "data-type") == "tasklist"
	var lines []string
	i := 0
	for li := n.FirstChild; li != nil; li = li.NextSibling {
		if li.Type != html.ElementNode || li.DataAtom != atom.Li {
			continue
		}
		i++
		marker := "- "
		if ordered {
			marker = fmt.Sprintf("%d. ", i)
		}
		if task {
			if attr(li, "data-checked") == "true" {
				marker += "[x] "
			} else {
				marker += "[ ] "
			}
		}
		var text strings.Builder
		var nested []string
		for c := li.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && (c.DataAtom == atom.Ul || c.DataAtom == atom.Ol) {
				if l := listOf(c, depth+1); l != "" {
					nested = append(nested, l)
				}
				continue
			}
			text.WriteString(inlineOf(c, depth+1))
		}
		body := collapseSpace(strings.TrimSpace(strings.ReplaceAll(text.String(), "\\\n", " ")))
		indent := strings.Repeat(" ", len(marker))
		if task {
			indent = strings.Repeat(" ", len(marker)-4)
		}
		lines = append(lines, marker+escapeLineStart(body))
		for _, l := range nested {
			for _, nl := range strings.Split(l, "\n") {
				lines = append(lines, indent+nl)
			}
		}
	}
	return strings.Join(lines, "\n")
}

func tableOf(t *html.Node, depth int) string {
	var rows [][]string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			if c.DataAtom == atom.Tr {
				var row []string
				for cell := c.FirstChild; cell != nil; cell = cell.NextSibling {
					if cell.Type == html.ElementNode && (cell.DataAtom == atom.Td || cell.DataAtom == atom.Th) {
						s := collapseSpace(strings.TrimSpace(strings.ReplaceAll(inlineOf(cell, depth+1), "\\\n", " ")))
						row = append(row, strings.ReplaceAll(s, "|", `\|`))
					}
				}
				rows = append(rows, row)
				continue
			}
			walk(c)
		}
	}
	walk(t)
	if len(rows) == 0 {
		return ""
	}
	width := 0
	for _, r := range rows {
		width = max(width, len(r))
	}
	if width == 0 {
		return ""
	}
	line := func(r []string) string {
		cells := make([]string, width)
		copy(cells, r)
		return "| " + strings.Join(cells, " | ") + " |"
	}
	out := []string{line(rows[0])}
	sep := make([]string, width)
	for i := range sep {
		sep[i] = "---"
	}
	out = append(out, "| "+strings.Join(sep, " | ")+" |")
	for _, r := range rows[1:] {
		out = append(out, line(r))
	}
	return strings.Join(out, "\n")
}

// ---- text ----

var spaceRe = regexp.MustCompile(`[ \t\r\n\f]+`)

func collapseSpace(s string) string { return spaceRe.ReplaceAllString(s, " ") }

// entityRe is text a Markdown reader would take for an HTML entity.
var entityRe = regexp.MustCompile(`&(#[0-9]+|#[xX][0-9a-fA-F]+|[A-Za-z][A-Za-z0-9]*);`)

// escapeText escapes the characters that would make inline Markdown of plain
// text: emphasis, code, links, raw HTML, strikethrough, an entity. An
// underscore inside a word cannot open emphasis and is left as it is.
func escapeText(s string) string {
	var b strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		switch r {
		case '\\', '*', '`', '[', ']', '<', '~':
			b.WriteByte('\\')
		case '_':
			prevWord := i > 0 && isWordRune(rs[i-1])
			nextWord := i+1 < len(rs) && isWordRune(rs[i+1])
			if !prevWord || !nextWord {
				b.WriteByte('\\')
			}
		case '&':
			if entityRe.MatchString(string(rs[i:min(len(rs), i+40)])) && entityRe.FindStringIndex(string(rs[i:min(len(rs), i+40)]))[0] == 0 {
				b.WriteByte('\\')
			}
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isWordRune(r rune) bool {
	return r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r > 127
}

// ruleRe is a line Markdown reads as a thematic break.
var ruleRe = regexp.MustCompile(`^(?:(?:-[ \t]*){3,}|(?:\*[ \t]*){3,}|(?:_[ \t]*){3,})$`)

var orderedStartRe = regexp.MustCompile(`^(\d{1,9})([.)])(\s|$)`)

// escapeLineStart escapes what would make a line a block of its own: a
// heading, a quote, a list item, a rule, a fence or an indented code block.
func escapeLineStart(line string) string {
	t := strings.TrimLeft(line, " ")
	switch {
	case t == "":
		return t
	case strings.HasPrefix(t, "#"), strings.HasPrefix(t, ">"), strings.HasPrefix(t, "+ "), t == "+",
		strings.HasPrefix(t, "- "), t == "-", strings.HasPrefix(t, "="), strings.HasPrefix(t, "|"):
		return `\` + t
	case ruleRe.MatchString(t):
		return `\` + t
	}
	if m := orderedStartRe.FindStringSubmatchIndex(t); m != nil {
		return t[:m[3]] + `\` + t[m[4]:]
	}
	return t
}

func escapeLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = escapeLineStart(l)
	}
	return strings.Join(lines, "\n")
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func firstElement(n *html.Node, a atom.Atom) *html.Node {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && c.DataAtom == a {
			return c
		}
	}
	return nil
}

// plainText is n's text, whitespace as rendered.
func plainText(n *html.Node) string { return collapseSpace(rawText(n)) }

func rawText(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.WriteString(rawText(c))
	}
	return b.String()
}

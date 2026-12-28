// Package embed carries a loomcycle embed, `![[target]]`, across a remote that
// keeps rich text (a Skybits doc, a Google Doc), which holds it as plain text.
//
// Out: Parser makes the sync's Markdown reader take an embed as the text it
// is, whatever its target holds (`_drafts`, `a*b*`), instead of reading
// emphasis, an image or an entity inside it.
//
// In: the remote's reader escapes all plain text, so an embed comes back as
// `!\[\[target\]\]`, which embeds nothing. That is right for text someone typed
// there: a writer of the remote cannot make this side embed a document.
// Restore gives back the embeds this side's document already holds, so an edit
// made there beside one does not turn it into plain text.
package embed

import (
	"regexp"
	"strings"

	gast "github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

var (
	// re is what the Document tool expands (internal/tools/builtin embedRe).
	re = regexp.MustCompile(`!\[\[[^\[\]]+\]\]`)
	// lineRe is an embed at the start of what is left of a line.
	lineRe = regexp.MustCompile(`^!\[\[[^\[\]\r\n]+\]\]`)
)

// Parser is the option that makes goldmark read an embed as literal text. It
// runs before the link parser (200), which would read `![[a]](b)` as an image,
// and leaves code spans alone.
func Parser() parser.Option {
	return parser.WithInlineParsers(util.Prioritized(inline{}, 150))
}

type inline struct{}

func (inline) Trigger() []byte { return []byte{'!'} }

func (inline) Parse(_ gast.Node, block text.Reader, _ parser.Context) gast.Node {
	line, _ := block.PeekLine()
	m := lineRe.Find(line)
	if m == nil {
		return nil
	}
	s := gast.NewString(append([]byte(nil), m...))
	s.SetRaw(true) // no entity or backslash in it is resolved
	block.Advance(len(m))
	return s
}

// In is the embeds in texts, each once.
func In(texts ...string) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range texts {
		for _, e := range re.FindAllString(t, -1) {
			if !seen[e] {
				seen[e] = true
				out = append(out, e)
			}
		}
	}
	return out
}

// Restore is body, a text in canonical's form, with each of embeds that it
// holds as plain text written as an embed again. A place where that would
// change what the text says there (inside code) is left as it is, so the
// result always has body's canonical form.
func Restore(body string, embeds []string, canonical func(string) string) string {
	want := ""
	same := func(s string) bool {
		if want == "" {
			want = canonical(body)
		}
		return canonical(s) == want
	}
	for _, e := range embeds {
		plain := canonical(e)
		if plain == e || plain == "" || !strings.Contains(body, plain) {
			continue
		}
		if all := strings.ReplaceAll(body, plain, e); same(all) {
			body = all
			continue
		}
		for from := 0; ; {
			i := strings.Index(body[from:], plain)
			if i < 0 {
				break
			}
			i += from
			if one := body[:i] + e + body[i+len(plain):]; same(one) {
				body, from = one, i+len(e)
			} else {
				from = i + len(plain)
			}
		}
	}
	return body
}

// Package embed keeps a loomcycle embed line, `![[target]]`, as it is written
// when a remote document's text is read as Markdown.
//
// A remote that keeps rich text (a Skybits doc, a Google Doc) holds an embed as
// plain text, and its reader escapes the brackets of plain text so they cannot
// make a link. An escaped embed is no embed any more: a pull would then write
// `!\[\[target\]\]` over the document's own line. A sync never expands an embed
// either (internal/tools/builtin gitLocalSnapshot), so the line crosses as it
// is, both ways.
package embed

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var re = regexp.MustCompile(`!\[\[([^\[\]\r\n\v]+)\]\]`)

// EscapeAround is s with escape applied to the text around its embeds and each
// embed left as written. An embed whose own text would read as other inline
// Markdown is escaped like the rest: leaving it would change what it says on
// the next read.
func EscapeAround(s string, escape func(string) string) string {
	var b strings.Builder
	last := 0
	for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
		if !plain(s[m[2]:m[3]]) || strings.HasPrefix(s[m[1]:], "(") {
			continue
		}
		b.WriteString(escape(s[last:m[0]]))
		b.WriteString(s[m[0]:m[1]])
		last = m[1]
	}
	b.WriteString(escape(s[last:]))
	return b.String()
}

// plain reports whether target reads as plain text in Markdown: none of the
// characters that open inline syntax, and an underscore only inside a word.
func plain(target string) bool {
	if strings.ContainsAny(target, "\\*`<>~&|") {
		return false
	}
	for i, r := range target {
		if r != '_' {
			continue
		}
		prev, _ := utf8.DecodeLastRuneInString(target[:i])
		next, _ := utf8.DecodeRuneInString(target[i+1:])
		if !word(prev) || !word(next) {
			return false
		}
	}
	return true
}

func word(r rune) bool {
	return r == '_' || (r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r)))
}

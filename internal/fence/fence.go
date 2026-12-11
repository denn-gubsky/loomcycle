// Package fence escapes untrusted text that is about to be wrapped in a
// <kind>…</kind> block for a model, so that nothing inside the block can read
// as the tag that closes it.
package fence

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// lt is the replacement for every spelling of "<". It is a look-alike itself,
// which is the point: every spelling collapses to one character that is never
// a tag, and code such as "a < b" stays readable as "a ‹ b". It is a fixed
// character, not a per-run delimiter, because the escaped text is replayed
// into the prompt on every turn and has to stay byte-stable for the
// provider's prompt cache.
const lt = "‹"

// ltSpellings matches every way of writing "<" that a model may read as one:
//
//   - the character and its look-alikes: fullwidth (FF1C), small (FE64), the
//     angle quotation marks and ornaments (2039, 276C, 276E, 2770), the angle
//     brackets (2329, 27E8, 29FC, 3008), the modifier arrowhead (02C2), the
//     syllabic and runic shapes (1438, 16B2), and not-less-than (226E), which
//     decomposes to "<" plus a combining stroke;
//   - the HTML entities, named or numeric, any case, leading zeros, with or
//     without the ";", behind "&" or one of its own look-alikes (FF06, FE60);
//   - the escapes of code and URLs: \u003c, \u{3c}, \x3c, %3c.
//
// A list of spellings cannot be proved complete. What it does is remove the
// ones a model demonstrably decodes; the allowlisted tag name and the fixed
// block layout are the rest of the defence.
var ltSpellings = regexp.MustCompile(`(?i)` + ltPattern)

const ltPattern = `[<\x{FF1C}\x{FE64}\x{2039}\x{276C}\x{276E}\x{2770}\x{2329}\x{27E8}\x{29FC}\x{3008}\x{02C2}\x{1438}\x{16B2}\x{226E}]` +
	`|[&\x{FF06}\x{FE60}](?:lt|#0*60|#x0*3c);?` +
	`|\\u\{?0*3c\}?|\\x0*3c|%3c`

// EscapeUntrusted returns s with no way left to write a tag:
//
//   - invisible characters are dropped: the format characters (Unicode
//     category Cf: zero-width spaces and joiners, bidi controls, tag
//     characters), the variation selectors and the other default-ignorable
//     code points. One placed inside a tag or an entity hides it from a
//     pattern while a model reads straight through it;
//   - every spelling of "<" becomes "‹".
//
// The invisible characters go first, so removing one cannot assemble a
// spelling the second step has already passed over.
func EscapeUntrusted(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Variation_Selector, r) || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) {
			return -1
		}
		return r
	}, s)
	return ltSpellings.ReplaceAllLiteralString(s, lt)
}

// IsExtensionKind reports whether kind is a caller's own label for untrusted
// text: "x-" then 1 to 32 of [a-z0-9_-] (RFC HO D5). Such a kind keeps its
// label, so a program can route blocks by it, and is fenced exactly as
// "untrusted" is. The prefix is what keeps it safe: no tag the runtime gives a
// meaning (a boundary, "system", CodeKind, a runtime-only kind) starts with
// "x-", so a label of this form can only ever name an escaped block.
func IsExtensionKind(kind string) bool {
	name, ok := strings.CutPrefix(kind, "x-")
	if !ok || len(name) == 0 || len(name) > 32 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// CodeKind is the untrusted kind whose text reaches the model exactly as
// written, for code under review: escaping turns `Vec<T>` into `Vec‹T>`,
// hides the difference between `&lt;` and `<`, and drops the bidi controls a
// Trojan Source change is made of, so a reviewer could neither read the code
// as it is nor quote it back.
const CodeKind = "code"

// codeTag is the tag a code block is fenced in. It is not CodeKind: a
// caller-chosen kind must never name a tag whose closing form it can predict.
const codeTag = "untrusted-code"

// codeBoundaryHexLen is the length of a code block's boundary in hex
// characters: 128 bits. A text that holds its own boundary is a fixed point of
// the hash; at 128 bits nobody finds one, and CodeBlock checks for it anyway.
const codeBoundaryHexLen = 32

// codeBoundaryTries is how many salted boundaries CodeBlock tries before it
// gives up on keeping the text intact and escapes it instead.
const codeBoundaryTries = 8

// CodeBlock fences untrusted code without changing a character of it:
//
//	<untrusted-code b="H">
//	…the code…
//	</untrusted-code b="H">
//
// H is derived from the text, so nothing inside needs escaping: the text
// cannot hold the closing tag of its own boundary, and a closing tag with any
// other boundary is just more text inside the block. The boundary depends only
// on the text, so the block is byte-identical every time it is replayed and
// the prompt cache holds.
//
// Invisible characters are shown rather than dropped, as ⟨U+202E⟩: a reviewer
// has to see a bidi control to flag it, and none can hide inside the boundary.
func CodeBlock(text string) string {
	return codeBlock(text, sha256.Sum256)
}

// codeBlock is CodeBlock with the hash passed in, so a test can force the
// case where the text holds its boundary.
func codeBlock(text string, sum func([]byte) [sha256.Size]byte) string {
	shown := ownTag.ReplaceAllString(ShowInvisible(text), lt+"$1")
	if len(shown)-len(text) > len(text)/4+codeMaxGrowth {
		return escapedBlock(text)
	}
	if b, ok := boundaryFor(shown, sum); ok {
		return fmt.Sprintf("<%s b=%q>\n%s\n</%s b=%q>", codeTag, b, shown, codeTag, b)
	}
	return escapedBlock(text)
}

// boundaryFor derives a block's boundary from its text: the text's hash, or a
// salted one when the text holds it. ok is false when every try is taken.
func boundaryFor(text string, sum func([]byte) [sha256.Size]byte) (string, bool) {
	folded := strings.ToLower(text)
	for i := 0; i < codeBoundaryTries; i++ {
		in := text
		if i > 0 {
			in = strconv.Itoa(i) + "\n" + text
		}
		h := sum([]byte(in))
		b := hex.EncodeToString(h[:])[:codeBoundaryHexLen]
		// The boundary must not appear in the text at all, in either case,
		// not only inside a closing tag: then no spelling of the closing tag
		// a model might accept can be written without knowing it.
		if !strings.Contains(folded, b) {
			return b, true
		}
	}
	return "", false
}

// dataTag is the tag DataBlock fences stored or fetched content in.
const dataTag = "untrusted-data"

// DataBlock fences stored or fetched content (a memory value, a document
// chunk, a fetched page) without changing a byte of it:
//
//	<untrusted-data b="H">
//	…the text…
//	</untrusted-data b="H">
//
// It is CodeBlock's boundary with less rewritten. A model reads such text and
// often writes it back (a chunk it edits, a value it updates); a fence that
// changed it would store the change. So no invisible character is shown, as
// CodeBlock shows them: that would alter every emoji joined by a zero-width
// joiner. The one rewrite is CodeBlock's own: the fence's tag opened or
// closed inside the text, in any spelling of "<" and with invisible
// characters inside the tag name, has its "<" turned into "‹", so the only
// </untrusted-data a model sees is the real one and it never has to compare
// boundaries. Only text that writes this tag (text about loomcycle's own
// fence) comes back changed. The boundary is still derived from the text,
// which cannot hold it.
//
// When every boundary is taken (a hash fixed point, which nobody finds) the
// text is escaped instead, as the "untrusted" kind is.
func DataBlock(text string) string {
	return dataBlock(text, sha256.Sum256)
}

// dataBlock is DataBlock with the hash passed in, for the fallback's test.
func dataBlock(text string, sum func([]byte) [sha256.Size]byte) string {
	kept := ownDataTag.ReplaceAllString(text, lt+"$1")
	if b, ok := boundaryFor(kept, sum); ok {
		return fmt.Sprintf("<%s b=%q>\n%s\n</%s b=%q>", dataTag, b, kept, dataTag, b)
	}
	return escapedBlock(text)
}

// ignorableClass is the characters a reader does not see and a model reads
// through: format characters (zero-width spaces and joiners, bidi controls,
// tag characters), variation selectors and the other default-ignorables.
const ignorableClass = `\p{Cf}\x{034F}\x{115F}\x{1160}\x{17B4}\x{17B5}\x{180B}-\x{180F}\x{3164}\x{FE00}-\x{FE0F}\x{FFA0}\x{E0100}-\x{E01EF}`

// ignorable is any run of them.
const ignorable = `[` + ignorableClass + `]*`

// ownDataTag matches the data fence's own tag opened or closed inside the
// text: any spelling of "<", optional "/" and blanks, then the tag name with
// any invisible characters between its letters.
var ownDataTag = regexp.MustCompile(`(?i)(?:` + ltPattern + `)([\s` + ignorableClass + `]*/?[\s` + ignorableClass + `]*` + spacedName(dataTag) + `)`)

// spacedName is a pattern for name with invisible characters allowed between
// its letters.
func spacedName(name string) string {
	var b strings.Builder
	for i, r := range name {
		if i > 0 {
			b.WriteString(ignorable)
		}
		b.WriteString(regexp.QuoteMeta(string(r)))
	}
	return b.String()
}

// escapedBlock is how a code block is fenced when it cannot be kept as
// written: as the "untrusted" kind is.
func escapedBlock(text string) string {
	return fmt.Sprintf("<untrusted>\n%s\n</untrusted>", EscapeUntrusted(text))
}

// ownTag matches the fence's own tag opened or closed inside the text, in any
// spelling of "<". It is the one thing in code the fence rewrites ("<" becomes
// "‹"), so the only `</untrusted-code` a model sees is the real one and it
// never has to compare boundaries to find the end of the block. Code that
// writes this tag name is code about loomcycle's own fence; nothing else does.
var ownTag = regexp.MustCompile(`(?i)(?:` + ltPattern + `)(\s*/?\s*untrusted-code)`)

// codeMaxGrowth bounds, beyond a quarter of the text, how much longer showing
// invisible characters may make a code block (each one grows to up to 12
// bytes). Past it the block is escaped instead: limits are counted on the
// text as sent, and the block is resent on every turn.
const codeMaxGrowth = 4096

// ShowInvisible writes every character a reader cannot see as ⟨U+XXXX⟩: the
// ones EscapeUntrusted drops (format characters such as bidi controls and
// zero-width joiners, variation selectors, other default-ignorables), the
// control characters other than tab, line feed and carriage return, a
// carriage return not followed by a line feed, the line and paragraph
// separators, and the blank braille pattern. Each of these can make text a
// language reads differently from how it looks (a lone CR or U+2028 ends a
// comment line that a reader sees continue).
//
// A "⟨" that already starts "⟨U+" in the text is itself shown, as ⟨U+27E8⟩,
// so a marker in the output always stands for a character that was there.
func ShowInvisible(s string) string {
	if strings.IndexFunc(s, hidden) < 0 && !strings.Contains(s, "\r") && !strings.Contains(s, markerOpen) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	for i, r := range s {
		rest := s[i+utf8.RuneLen(r):]
		switch {
		case hidden(r),
			r == '\r' && !strings.HasPrefix(rest, "\n"),
			r == '⟨' && strings.HasPrefix(rest, "U+"):
			fmt.Fprintf(&b, "⟨U+%04X⟩", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

const markerOpen = "⟨U+"

func hidden(r rune) bool {
	switch r {
	case '\t', '\n', '\r':
		return false
	case '\u2028', '\u2029', '\u2800':
		return true
	}
	return unicode.IsControl(r) ||
		unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Variation_Selector, r) || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r)
}

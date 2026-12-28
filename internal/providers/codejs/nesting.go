package codejs

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dop251/goja"
	"github.com/dop251/goja/parser"
)

// goja's parser and compiler recurse once per level of nesting and have no
// depth limit. A goroutine that outgrows Go's stack limit ends the whole
// process: it is a fatal error, not a panic, so no recover can catch it. Every
// body is therefore checked here, without recursion, before goja sees it.
const (
	// maxNesting bounds how deep a body nests: open brackets of any kind
	// (template substitutions included) plus the arrow functions and labels
	// not finished yet, which nest without a bracket (a=>a=>a=>1, a:b:c:1).
	// In 5,462 published npm files the deepest reached 41.
	maxNesting = 500

	// MaxSource is the size of the largest body. It matches the limits the
	// definitions have, and holds for a file or a stored body as well: the bound
	// on the parser's stack needs it.
	MaxSource = 256 << 10

	// maxOpeners bounds the opening brackets in the whole source, counted
	// without regard to what is code and what is text. This count, not the scan,
	// is what keeps the parser within its stack: however goja reads the source,
	// each level it goes down consumes a token, a level that costs more than a
	// few hundred bytes starts with a bracket of its own, and no reading has
	// more brackets than the source has. Measured on goja alone, the largest
	// sources take up to 256 MiB to parse or to compile, of the 512 MiB a
	// goroutine can use. In the same files the densest of at most 256 KiB has
	// 6,500.
	maxOpeners = 80_000

	// maxRereads bounds the nesting of what goja's parser may read twice, since
	// each level doubles the time to parse: a parameter list of an arrow
	// function, (a = (b = (c) => 1) => 1) => 1, and the operand of a yield. The
	// same files reach 4.
	maxRereads = 8

	// maxLinks bounds how deep the parsed code goes, whether by brackets or by
	// links of a chain: a + b + c, a?.b?.c, - - -a. The compiler goes down the
	// rest of a chain for most of its links, so its time grows with the square of
	// the length. In 14,860 published npm files the longest chain is 780.
	maxLinks = 2000

	// maxReadings bounds the ways to read one source the scan follows at once.
	maxReadings = 64
)

// CompileBody parses and compiles operator JavaScript, the only way a body may
// reach goja's parser. It first refuses one nested deeply enough to exhaust the
// stack, and between the parser and the compiler what the compiler would need
// too much time or memory for (see prepare). Source maps are off: goja's default
// loader reads the path a "//# sourceMappingURL=" comment names from the
// server's own filesystem.
//
// The largest source that parses takes about 1.5 s of one core here, nearly all
// of it for operator chains just under maxLinks. A source that does not parse
// has no such bound: see checkNesting.
//
// goja's parser can panic on a malformed source. The ones known have unmatched
// brackets, which checkNesting refuses; any other is an error here too, since
// the caller may be a goroutine whose panic would end the process.
func CompileBody(name, src string) (prog *goja.Program, err error) {
	if len(src) > MaxSource {
		return nil, fmt.Errorf("the code is %d bytes; the limit is %d", len(src), MaxSource)
	}
	if err := checkNesting(src); err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			prog, err = nil, fmt.Errorf("%s: the JavaScript parser failed on this code: %v", name, r)
		}
	}()
	ast, err := goja.Parse(name, src, parser.WithDisableSourceMaps)
	if err != nil {
		return nil, err
	}
	if err := prepare(ast); err != nil {
		return nil, err
	}
	// Strict mode off matches ES5.1 authoring.
	return goja.CompileAST(ast, false)
}

// tokenKind is what the scan remembers of the last token: enough to tell a
// division from a regular expression.
type tokenKind uint8

const (
	tokStatement tokenKind = iota // a statement may start: the start of the source, ; or a block's {
	tokOperator                   // an operand must follow
	tokOperand                    // a value just ended: a "/" divides it
	tokWord                       // an identifier, which is an operand too
	tokEither                     // a value may have ended or not: ++, yield, a closing }
	tokArrow                      // =>
	tokHead                       // the ) of if (…), for (…), while (…), with (…)
	tokStmtWord                   // else, do, try, finally: a { opens a block
	tokDot                        // . or ?.: the next word is a property name
)

// operand reports whether the token ends a value.
func (k tokenKind) operand() bool { return k == tokOperand || k == tokWord }

// frame is one open bracket, or the top level.
type frame struct {
	open     byte // ( [ { or $ for a template substitution; 0 at the top level
	block    bool // a { that opens a block, a function or a class body
	head     bool // the ( of if, for, while or with
	ternary  int  // ? waiting for its :
	pending  int  // arrow functions and labels not finished in this frame
	yields   int  // yields whose operand is not finished in this frame
	yieldMax int  // the most yields was
	rereads  int  // deepest nesting of what may be read twice, seen inside
	// closed is the deepest rereads of the brackets closed in the current
	// expression, -1 without any: a => after them makes goja read them again.
	closed int
}

// nestingScan is one reading of a source. It holds its own stack, so its depth
// costs the goroutine nothing.
type nestingScan struct {
	src    string
	pos    int
	frames []frame
	depth  int // open brackets plus every frame's pending
	yields int // every frame's yields

	// other is the second reading of a "/" just read, when it has two.
	other *nestingScan
	// broken: this reading met a string that is not closed, a bracket that does
	// not match or a => after no parameters, so no program that parses reads so.
	broken error

	prev tokenKind
	// headWord: the last token was if, for, while or with (or for await).
	headWord bool
	// ended: the last statement may have ended (a newline after a value, or a
	// closed block), so a token that starts a statement finishes what is pending.
	ended bool
	// blockEnd: the last token closed a block, so a statement may start.
	blockEnd bool
}

// checkNesting refuses a source whose nesting could exhaust the stack or make
// parsing take minutes.
//
// Whether a "/" divides or starts a regular expression decides what is code and
// what is text, and goja's parser knows it from the grammar. Where the token
// before leaves both open, the scan follows both readings and holds each to the
// limits. So for a source that parses, one of its readings is goja's own, and a
// source with no whole reading (a bracket or a string is left open, or closed
// by the wrong one) is refused here: goja would go on parsing after the error.
//
// The stack does not depend on any of this (see maxOpeners). The time does, and
// is not bounded in general: after a syntax error the scan does not know, goja
// goes on and may take the rest for something else than the scan does. Nor can a
// parse be interrupted. So the scan reads tokens exactly as goja's lexer does
// and refuses what is not one; what it still misses costs the caller a core for
// as long as goja takes.
func checkNesting(src string) error {
	openers := 0
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '(', '[', '{':
			openers++
		}
	}
	if openers > maxOpeners {
		return fmt.Errorf("the code has %d opening brackets; the limit is %d", openers, maxOpeners)
	}
	at := func(pos int, err error) error {
		return fmt.Errorf("line %d: %w", 1+strings.Count(src[:min(pos, len(src))], "\n"), err)
	}
	furthest, broken := 0, errUnclosed
	first := &nestingScan{src: src, frames: []frame{{block: true, closed: -1}}}
	if strings.HasPrefix(src, "#!") { // goja skips this line
		for first.pos < len(src) && !first.lineEnd(first.pos) {
			first.pos++
		}
	}
	readings := []*nestingScan{first}
	for len(readings) > 0 {
		// The reading furthest behind goes on, so that two that have come to
		// agree meet at one place and one of them can be dropped.
		s := slices.MinFunc(readings, func(a, b *nestingScan) int { return a.pos - b.pos })
		if s.pos >= len(src) {
			if slices.ContainsFunc(readings, func(o *nestingScan) bool { return len(o.frames) == 1 }) {
				return nil
			}
			return at(len(src), errUnclosed)
		}
		if err := s.token(); err != nil {
			return at(s.pos, err)
		}
		if s.broken != nil && s.pos >= furthest {
			furthest, broken = s.pos, s.broken
		}
		if s.other != nil {
			if len(readings) == maxReadings {
				return at(s.pos, errTooManyReadings)
			}
			readings = append(readings, s.other)
			s.other = nil
		}
		readings = slices.DeleteFunc(readings, func(o *nestingScan) bool {
			if s.broken != nil {
				return o == s
			}
			return o != s && o.agrees(s)
		})
	}
	return at(furthest, broken)
}

// agrees reports whether two readings are in the same state at the same place.
func (s *nestingScan) agrees(o *nestingScan) bool {
	return s.pos == o.pos && s.prev == o.prev && s.headWord == o.headWord && s.ended == o.ended &&
		s.blockEnd == o.blockEnd && slices.Equal(s.frames, o.frames)
}

var (
	errTooNested       = fmt.Errorf("the code nests more than %d levels deep", maxNesting)
	errUnclosed        = errors.New("syntax error: a bracket, a string, a template or a comment is not closed, or closed by the wrong one")
	errArrow           = errors.New("syntax error: no parameters before =>")
	errIllegal         = errors.New("syntax error: a character or an escape that is not allowed here")
	errRereads         = fmt.Errorf("yield, and arrow functions in parameter defaults, nest more than %d deep", maxRereads)
	errTooManyReadings = fmt.Errorf("too many places where a / may be a division or a regular expression; on one line, most likely; split the line")
)

func (s *nestingScan) top() *frame { return &s.frames[len(s.frames)-1] }

func (s *nestingScan) at(off int) byte {
	if s.pos+off < len(s.src) {
		return s.src[s.pos+off]
	}
	return 0
}

// deeper counts one more level.
func (s *nestingScan) deeper() error {
	s.depth++
	if s.depth > maxNesting {
		return errTooNested
	}
	return nil
}

// finish ends the arrow functions, labels and yields pending in the current
// frame.
func (s *nestingScan) finish() {
	f := s.top()
	s.depth -= f.pending
	s.yields -= f.yields
	f.pending, f.yields, f.closed = 0, 0, -1
	s.ended = false
}

// reread checks the nesting of what may be read twice: what the current frame
// has seen, inside every yield still open around it.
func (s *nestingScan) reread() error {
	if s.top().rereads+s.yields > maxRereads {
		return errRereads
	}
	return nil
}

// set records the token just read.
func (s *nestingScan) set(k tokenKind) {
	s.prev, s.headWord, s.blockEnd = k, false, false
}

// startsStatement is called before a token that can start a statement.
func (s *nestingScan) startsStatement() {
	if s.ended {
		s.finish()
	}
}

// token reads one token, or skips one stretch of space or comment.
func (s *nestingScan) token() error {
	c := s.src[s.pos]
	switch {
	case c == '\n' || c == '\r':
		s.newline()
		s.pos++
		return nil
	case c == ' ' || c == '\t' || c == '\v' || c == '\f':
		s.pos++
		return nil
	case c >= utf8.RuneSelf:
		if r, width := s.space(); width > 0 {
			if r == '\u2028' || r == '\u2029' {
				s.newline()
			}
			s.pos += width
			return nil
		}
		return s.word()
	case c >= '0' && c <= '9':
		s.number(false)
		return nil
	case isWordByte(c) || c == '#':
		return s.word()
	}
	// Not a word: only an operator can carry on the statement a newline ended.
	switch c {
	case '"', '\'':
		s.startsStatement()
		s.str(c)
		s.set(tokOperand)
	case '`':
		s.pos++
		s.ended = false
		return s.template()
	case '/':
		s.slash()
	case '(', '[', '{':
		return s.opening(c)
	case ')', ']', '}':
		return s.closing(c)
	case ';', ',':
		s.finish()
		s.pos++
		if c == ';' {
			s.top().ternary = 0
			s.set(tokStatement)
		} else {
			s.set(tokOperator)
		}
	case '=':
		if s.at(1) == '>' {
			return s.arrow()
		}
		s.operator(1)
	case '?':
		switch {
		case s.at(1) == '?':
			s.operator(2)
		case s.at(1) == '.' && (s.at(2) < '0' || s.at(2) > '9'):
			s.pos += 2
			s.ended = false
			s.set(tokDot)
		default:
			s.top().ternary++
			s.top().closed = -1
			s.operator(1)
		}
	case ':':
		return s.colon()
	case '.':
		if s.at(1) >= '0' && s.at(1) <= '9' {
			s.number(true)
			return nil
		}
		if s.at(1) == '.' {
			if s.at(2) != '.' {
				s.broken = errIllegal
			}
			s.operator(3)
			return nil
		}
		s.pos++
		s.ended = false
		s.set(tokDot)
	case '+', '-':
		if s.at(1) == c {
			s.pos += 2
			s.set(tokEither)
			return nil
		}
		s.operator(1)
	case '<', '>', '!', '&', '|', '~', '%', '^', '*':
		s.operator(1)
	default:
		s.broken = errIllegal
	}
	return nil
}

func (s *nestingScan) operator(width int) {
	s.pos += width
	s.ended = false
	s.set(tokOperator)
}

func (s *nestingScan) newline() {
	if s.prev.operand() || s.prev == tokEither {
		s.ended = true
	}
}

// space returns the space or line terminator outside ASCII at the scan's
// position and its width, which is 0 when there is none.
func (s *nestingScan) space() (rune, int) {
	r, width := utf8.DecodeRuneInString(s.src[s.pos:])
	if r == '\ufeff' || unicode.IsSpace(r) {
		return r, width
	}
	return r, 0
}

// isWordByte: what an identifier is made of, a "\" that starts an escape and
// every byte of a character outside ASCII included.
func isWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '_' || c == '$' || c == '\\' || c >= utf8.RuneSelf
}

// identifier reads an identifier or a private name. It returns the empty string
// for one written with an escape: such a word is never a keyword.
func (s *nestingScan) identifier() string {
	start := s.pos
	if s.src[s.pos] == '#' {
		s.pos++
	}
	name := s.pos
	var unescaped strings.Builder // the name up to the end of its last escape
	plain := s.pos                // where the text after that escape starts
	for s.pos < len(s.src) && isWordByte(s.src[s.pos]) {
		switch c := s.src[s.pos]; {
		case c == '\\':
			unescaped.WriteString(s.src[plain:s.pos])
			r, width := unicodeEscape(s.src[s.pos:])
			if width == 0 {
				s.broken = errIllegal
				return ""
			}
			unescaped.WriteRune(r)
			s.pos += width
			plain = s.pos
			continue
		case c >= utf8.RuneSelf:
			_, width := utf8.DecodeRuneInString(s.src[s.pos:])
			if _, space := s.space(); space > 0 {
				goto end
			}
			s.pos += width
			continue
		}
		s.pos++
	}
end:
	unescaped.WriteString(s.src[plain:s.pos])
	word := unescaped.String()
	if start < name && word != "" {
		word = "_" + word // goja lets a private name start with a digit
	}
	// goja's own rule decides which characters may stand in a name.
	if !parser.IsIdentifier(word) {
		s.broken = errIllegal
	}
	if plain > name {
		return ""
	}
	return s.src[start:s.pos]
}

// unicodeEscape reads \uXXXX or \u{X…} at the start of src. The width is 0 when
// there is none that is whole.
func unicodeEscape(src string) (rune, int) {
	if !strings.HasPrefix(src, `\u`) {
		return 0, 0
	}
	start, most := 2, 6
	braces := strings.HasPrefix(src, `\u{`)
	if braces {
		start, most = 3, len(src)
	}
	v, end := rune(0), start
	for ; end < min(most, len(src)) && digitOf(src[end]) < 16; end++ {
		v = min(v<<4|rune(digitOf(src[end])), utf8.MaxRune+1)
	}
	if braces {
		if end == start || end == len(src) || src[end] != '}' {
			return 0, 0
		}
		end++
	} else if end != most {
		return 0, 0
	}
	if v > utf8.MaxRune || v == '\\' {
		return 0, 0
	}
	return v, end
}

// number reads a number the way goja does; dot says that it starts with one.
func (s *nestingScan) number(dot bool) {
	s.startsStatement()
	s.set(tokOperand)
	digits := func(base byte, separator bool) {
		for {
			c := s.at(0)
			if d := digitOf(c); d >= base && !(separator && c == '_') {
				return
			}
			s.pos++
		}
	}
	decimal := true
	switch {
	case dot:
		s.pos++
		digits(10, true)
	case s.src[s.pos] == '0':
		s.pos++
		switch c := s.at(0); c {
		case 'x', 'X', 'o', 'O', 'b', 'B':
			base := map[byte]byte{'x': 16, 'o': 8, 'b': 2}[c|0x20]
			decimal = false
			s.pos++
			if digitOf(s.at(0)) >= base {
				s.broken = errIllegal
				return
			}
			digits(base, true)
		case '.', 'e', 'E':
		default: // an octal number of old
			decimal = false
			digits(8, false)
		}
	default:
		digits(10, true)
	}
	if decimal {
		if !dot && s.at(0) == '.' {
			s.pos++
			digits(10, true)
		}
		if s.at(0)|0x20 == 'e' {
			s.pos++
			if s.at(0) == '+' || s.at(0) == '-' {
				s.pos++
			}
			if digitOf(s.at(0)) > 9 {
				s.broken = errIllegal
				return
			}
			digits(10, true)
		}
	}
	if s.at(0)|0x20 == 'n' {
		s.pos++
		return
	}
	if s.pos < len(s.src) && isWordByte(s.src[s.pos]) {
		if s.src[s.pos] >= utf8.RuneSelf {
			if _, width := s.space(); width > 0 {
				return
			}
		}
		s.broken = errIllegal
	}
}

// digitOf returns the value of a digit, or 16.
func digitOf(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c|0x20 >= 'a' && c|0x20 <= 'f':
		return c | 0x20 - 'a' + 10
	}
	return 16
}

// word reads an identifier or a keyword.
func (s *nestingScan) word() error {
	w := s.identifier()
	if s.broken != nil {
		return nil
	}
	if s.prev == tokDot { // a property name, whatever it spells
		s.set(tokOperand)
		return nil
	}
	switch w {
	case "in", "instanceof": // carry on a statement
		s.ended = false
		s.set(tokOperator)
		return nil
	}
	s.startsStatement()
	switch w {
	case "if", "for", "while", "with":
		s.set(tokOperator)
		s.headWord = true
	case "yield":
		f := s.top()
		f.yields++
		s.yields++
		f.yieldMax = max(f.yieldMax, f.yields)
		s.set(tokEither) // an identifier outside a generator
		return s.reread()
	case "await":
		head := s.headWord // for await (
		s.set(tokEither)
		s.headWord = head
	case "of", "break", "continue", "debugger":
		s.set(tokEither)
	case "case", "default": // the clauses of a switch do not nest
		s.finish()
		s.set(tokOperator)
	case "else", "do", "try", "finally":
		s.set(tokStmtWord)
	case "return", "typeof", "new", "delete", "void", "throw", "extends":
		s.set(tokOperator)
	default:
		s.set(tokWord)
	}
	return nil
}

// str skips a string. One that is not closed ends at the end of its line.
func (s *nestingScan) str(quote byte) {
	for s.pos++; s.pos < len(s.src); s.pos++ {
		switch s.src[s.pos] {
		case quote:
			s.pos++
			return
		case '\n', '\r':
			s.broken = errUnclosed
			return
		case '\\':
			s.pos++
			if s.at(0) == '\r' && s.at(1) == '\n' {
				s.pos++
			}
		}
	}
	s.broken = errUnclosed
}

// template skips template text up to its end or its next substitution.
func (s *nestingScan) template() error {
	for ; s.pos < len(s.src); s.pos++ {
		switch s.src[s.pos] {
		case '\\':
			s.pos++
		case '`':
			s.pos++
			s.set(tokOperand)
			return nil
		case '$':
			if s.at(1) == '{' {
				s.pos += 2
				s.frames = append(s.frames, frame{open: '$', closed: -1})
				s.set(tokOperator)
				return s.deeper()
			}
		}
	}
	s.broken = errUnclosed
	return nil
}

// slash reads a comment, a division or a regular expression.
func (s *nestingScan) slash() {
	switch s.at(1) {
	case '/':
		for s.pos < len(s.src) && !s.lineEnd(s.pos) {
			s.pos++
		}
		return
	case '*':
		for s.pos += 2; s.pos < len(s.src); s.pos++ {
			switch {
			case s.lineEnd(s.pos):
				s.newline()
			case s.src[s.pos] == '*' && s.at(1) == '/':
				s.pos += 2
				return
			}
		}
		s.broken = errUnclosed
		return
	}
	if s.prev.operand() && !s.ended {
		s.operator(1)
		return
	}
	end := s.regexpEnd()
	if end < 0 {
		s.operator(1)
		return
	}
	if s.prev == tokEither || s.ended {
		division := *s
		division.frames = slices.Clone(s.frames)
		division.operator(1)
		s.other = &division
	}
	s.startsStatement()
	s.pos = end
	s.set(tokOperand) // flags read as a word, which is one too
}

// regexpEnd returns where a regular expression that starts here ends, or -1
// when goja would refuse it. An open [ class is the odd case: goja ends the
// expression at the end of the line then, and reports nothing.
func (s *nestingScan) regexpEnd() int {
	class := false
	for end := s.pos + 1; end < len(s.src); end++ {
		switch s.src[end] {
		case '\\':
			end++
			if !class && end < len(s.src) && s.lineEnd(end) {
				return -1
			}
			if s.src[end-1:min(end+2, len(s.src))] == "\\\r\n" {
				end++
			}
		case '[':
			class = true
		case ']':
			class = false
		case '/':
			if !class {
				return end + 1
			}
		case '\n', '\r':
			if class {
				return end + 1
			}
			return -1
		case 0xE2:
			if !class && s.lineEnd(end) {
				return -1
			}
		}
	}
	if class {
		return len(s.src)
	}
	return -1
}

// lineEnd reports whether a line terminator stands at i.
func (s *nestingScan) lineEnd(i int) bool {
	rest := s.src[i:]
	return rest[0] == '\n' || rest[0] == '\r' || strings.HasPrefix(rest, "\u2028") || strings.HasPrefix(rest, "\u2029")
}

func (s *nestingScan) opening(c byte) error {
	if s.blockEnd || c == '{' {
		// A newline does not end a statement before ( or [, unless the line
		// before it closed a block.
		s.startsStatement()
	}
	s.ended = false
	s.frames = append(s.frames, frame{
		open: c,
		head: c == '(' && s.headWord,
		// After an operator a { is an object; anywhere else it is a body.
		block:  c == '{' && s.prev != tokOperator && (s.prev != tokEither || s.blockEnd),
		closed: -1,
	})
	s.pos++
	if c == '{' && s.top().block {
		s.set(tokStatement)
	} else {
		s.set(tokOperator)
	}
	return s.deeper()
}

func (s *nestingScan) closing(c byte) error {
	s.pos++
	f := *s.top()
	switch {
	case c == ')' && f.open == '(', c == ']' && f.open == '[', c == '}' && (f.open == '{' || f.open == '$'):
	default:
		s.broken = errUnclosed
		return nil
	}
	s.frames = s.frames[:len(s.frames)-1]
	s.depth -= 1 + f.pending
	s.yields -= f.yields
	parent := s.top()
	inside := f.rereads + f.yieldMax
	parent.rereads = max(parent.rereads, inside)
	if !f.head {
		parent.closed = max(parent.closed, inside)
	}
	s.ended = false
	switch {
	case f.open == '$':
		if err := s.template(); err != nil {
			return err
		}
	case c == '}':
		// A body or an object: after a function or class expression, or an
		// object, a "/" divides; after a block it starts a regular expression.
		s.set(tokEither)
		s.blockEnd, s.ended = f.block, f.block
	case f.head:
		s.set(tokHead)
	default:
		s.set(tokOperand)
	}
	return s.reread()
}

func (s *nestingScan) arrow() error {
	if !s.prev.operand() && s.prev != tokEither { // yield, await and of name parameters too
		s.broken = errArrow
		return nil
	}
	f := s.top()
	if f.closed >= 0 {
		f.rereads = max(f.rereads, f.closed+1)
		f.closed = -1
	}
	s.pos += 2
	s.ended = false
	s.set(tokArrow)
	f.pending++
	if err := s.deeper(); err != nil {
		return err
	}
	return s.reread()
}

func (s *nestingScan) colon() error {
	f := s.top()
	f.closed = -1
	s.pos++
	s.ended = false
	if f.ternary > 0 {
		f.ternary--
		s.set(tokOperator)
		return nil
	}
	named := s.prev == tokWord
	if f.block {
		s.set(tokStatement)
	} else {
		s.set(tokOperator)
	}
	if !named || !f.block {
		return nil // a property's value nests by its own bracket
	}
	f.pending++ // a label
	return s.deeper()
}

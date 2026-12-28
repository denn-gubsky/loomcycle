package codejs

import (
	"fmt"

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

	// maxOpeners bounds the opening brackets in the whole source, wherever they
	// stand. checkNesting reads a "/" as goja does in a program that parses,
	// but after a syntax error goja goes on parsing and may read a regular
	// expression as a division, and so see brackets the scan took for text.
	// This count does not depend on how the source is read. One opening
	// bracket costs the parser at most about 4 KiB of stack (measured), so
	// this many stay under the 512 MiB a goroutine can use. In the same files
	// the densest of at most 256 KiB, a body's size limit, has 6,500.
	maxOpeners = 80_000

	// maxParamNesting bounds arrow functions in the parameter defaults of
	// arrow functions: (a = (b = (c) => 1) => 1) => 1. goja reads such a
	// parameter list twice, so each level doubles the time to parse. The same
	// files reach 2.
	maxParamNesting = 8
)

// CompileBody parses and compiles operator JavaScript, the only way a body may
// reach goja's parser: it first refuses one nested deeply enough to exhaust
// the stack. Source maps are off: goja's default loader reads the path a
// "//# sourceMappingURL=" comment names from the server's own filesystem.
func CompileBody(name, src string) (*goja.Program, error) {
	if err := checkNesting(src); err != nil {
		return nil, err
	}
	ast, err := goja.Parse(name, src, parser.WithDisableSourceMaps)
	if err != nil {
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
	tokArrow                      // =>
	tokBlockEnd                   // the } of a block: a statement may start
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
	paramMax int  // deepest nesting of arrow parameter lists seen inside
}

// nestingScan is one pass over a source. It holds its own stack, so its depth
// costs the goroutine nothing.
type nestingScan struct {
	src    string
	pos    int
	frames []frame
	depth  int // open brackets plus every frame's pending

	prev tokenKind
	// headWord: the last token was if, for, while or with (or for await).
	headWord bool
	// ended: the last statement may have ended (a newline after a value, or a
	// closed block), so a token that starts a statement finishes what is pending.
	ended bool
	// closedParams is the paramMax of the ( ) that just closed, -1 when the
	// last token was not one: a => after it makes it a parameter list.
	closedParams int
}

// checkNesting refuses a source whose nesting could exhaust the stack or make
// parsing take minutes. It reads the source as goja's lexer does.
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
	s := nestingScan{src: src, frames: []frame{{block: true}}, closedParams: -1}
	for s.pos < len(s.src) {
		if err := s.token(); err != nil {
			line := 1
			for i := 0; i < s.pos && i < len(src); i++ {
				if src[i] == '\n' {
					line++
				}
			}
			return fmt.Errorf("line %d: %w", line, err)
		}
	}
	return nil
}

var (
	errTooNested     = fmt.Errorf("the code nests more than %d levels deep", maxNesting)
	errParamsTooDeep = fmt.Errorf("arrow functions nest more than %d deep in parameter defaults", maxParamNesting)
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

// finish ends the arrow functions and labels pending in the current frame.
func (s *nestingScan) finish() {
	f := s.top()
	s.depth -= f.pending
	f.pending = 0
	s.ended = false
}

// set records the token just read.
func (s *nestingScan) set(k tokenKind) {
	s.prev, s.headWord, s.closedParams = k, false, -1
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
	case isWordByte(c):
		s.word()
		return nil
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
		s.closing(c)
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
			s.operator(1)
		}
	case ':':
		return s.colon()
	case '.':
		if s.at(1) >= '0' && s.at(1) <= '9' {
			s.word()
			return nil
		}
		if s.at(1) == '.' && s.at(2) == '.' {
			s.operator(3)
			return nil
		}
		s.pos++
		s.ended = false
		s.set(tokDot)
	case '+', '-':
		if s.at(1) == c {
			// a++ ends a value; ++a is followed by one, never by a regular
			// expression.
			s.pos += 2
			s.set(tokOperand)
			return nil
		}
		s.operator(1)
	default:
		s.operator(1)
	}
	return nil
}

func (s *nestingScan) operator(width int) {
	s.pos += width
	s.ended = false
	s.set(tokOperator)
}

func (s *nestingScan) newline() {
	if s.prev.operand() || s.prev == tokBlockEnd {
		s.ended = true
	}
}

// isWordByte: identifiers, numbers, private names and escapes. Every byte of a
// character outside ASCII counts, so a Unicode space joins a word; that changes
// nothing a level is counted by.
func isWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '_' || c == '$' || c == '#' || c == '\\' || c >= 0x80
}

// word reads an identifier, a keyword or a number.
func (s *nestingScan) word() {
	start := s.pos
	number := s.src[start] >= '0' && s.src[start] <= '9' || s.src[start] == '.'
	for s.pos < len(s.src) && (isWordByte(s.src[s.pos]) || number && s.src[s.pos] == '.') {
		s.pos++
	}
	w := s.src[start:s.pos]
	if s.prev == tokDot { // a property name, whatever it spells
		s.set(tokOperand)
		return
	}
	switch w {
	case "in", "instanceof": // carry on a statement
		s.ended = false
		s.set(tokOperator)
		return
	}
	s.startsStatement()
	switch w {
	case "if", "for", "while", "with":
		s.set(tokOperator)
		s.headWord = true
	case "await":
		head := s.headWord // for await (
		s.set(tokOperator)
		s.headWord = head
	case "case", "default": // the clauses of a switch do not nest
		s.finish()
		s.set(tokOperator)
	case "else", "do", "try", "finally":
		s.set(tokStmtWord)
	case "return", "typeof", "new", "delete", "void", "throw", "yield":
		s.set(tokOperator)
	default:
		if number {
			s.set(tokOperand)
		} else {
			s.set(tokWord)
		}
	}
}

// str skips a string. One that is not closed ends at the end of its line.
func (s *nestingScan) str(quote byte) {
	for s.pos++; s.pos < len(s.src); s.pos++ {
		switch s.src[s.pos] {
		case quote:
			s.pos++
			return
		case '\n', '\r':
			return
		case '\\':
			s.pos++
			if s.at(0) == '\r' && s.at(1) == '\n' {
				s.pos++
			}
		}
	}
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
				s.frames = append(s.frames, frame{open: '$'})
				s.set(tokOperator)
				return s.deeper()
			}
		}
	}
	return nil // not closed: goja reports it
}

// slash reads a comment, a division or a regular expression.
func (s *nestingScan) slash() {
	switch s.at(1) {
	case '/':
		for s.pos < len(s.src) && s.src[s.pos] != '\n' && s.src[s.pos] != '\r' {
			// U+2028 and U+2029 end a line too.
			if s.src[s.pos] == 0xE2 && s.at(1) == 0x80 && (s.at(2) == 0xA8 || s.at(2) == 0xA9) {
				s.newline()
				return
			}
			s.pos++
		}
		return
	case '*':
		for s.pos += 2; s.pos < len(s.src); s.pos++ {
			switch {
			case s.src[s.pos] == '\n' || s.src[s.pos] == '\r':
				s.newline()
			case s.src[s.pos] == '*' && s.at(1) == '/':
				s.pos += 2
				return
			}
		}
		return
	}
	if s.prev.operand() {
		s.operator(1)
		return
	}
	class := false
	for end := s.pos + 1; end < len(s.src); end++ {
		switch s.src[end] {
		case '\\':
			end++
		case '[':
			class = true
		case ']':
			class = false
		case '/':
			if !class {
				s.startsStatement()
				s.pos = end + 1
				s.set(tokOperand) // flags read as a word, which is one too
				return
			}
		case '\n', '\r':
			end = len(s.src)
		}
	}
	s.operator(1) // not closed on its line, so not a regular expression
}

func (s *nestingScan) opening(c byte) error {
	if s.prev == tokBlockEnd || c == '{' {
		// A newline does not end a statement before ( or [, unless the line
		// before it closed a block.
		s.startsStatement()
	}
	s.ended = false
	s.frames = append(s.frames, frame{
		open: c,
		head: c == '(' && s.headWord,
		// After an operator a { is an object; anywhere else it is a body.
		block: c == '{' && s.prev != tokOperator,
	})
	s.pos++
	if c == '{' && s.top().block {
		s.set(tokStatement)
	} else {
		s.set(tokOperator)
	}
	return s.deeper()
}

func (s *nestingScan) closing(c byte) {
	s.pos++
	f := *s.top()
	switch {
	case c == ')' && f.open == '(', c == ']' && f.open == '[', c == '}' && (f.open == '{' || f.open == '$'):
	default:
		return // goja reports the mismatch; keeping the level only counts too high
	}
	s.frames = s.frames[:len(s.frames)-1]
	s.depth -= 1 + f.pending
	parent := s.top()
	parent.paramMax = max(parent.paramMax, f.paramMax)
	s.ended = false
	switch {
	case f.open == '$':
		s.template()
	case f.block:
		s.set(tokBlockEnd)
		s.ended = true
	case f.head:
		s.set(tokHead)
	default:
		s.set(tokOperand)
		if c == ')' {
			s.closedParams = f.paramMax
		}
	}
}

func (s *nestingScan) arrow() error {
	if s.closedParams >= 0 {
		n := s.closedParams + 1
		if n > maxParamNesting {
			return errParamsTooDeep
		}
		s.top().paramMax = max(s.top().paramMax, n)
	}
	s.pos += 2
	s.ended = false
	s.set(tokArrow)
	s.top().pending++
	return s.deeper()
}

func (s *nestingScan) colon() error {
	f := s.top()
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
	if !named {
		return nil
	}
	f.pending++ // a label, or a property, which its comma finishes
	return s.deeper()
}

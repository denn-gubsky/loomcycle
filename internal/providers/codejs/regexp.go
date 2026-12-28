package codejs

import (
	"errors"
	"fmt"
	"math"
	"regexp/syntax"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/dop251/goja/parser"
)

// goja compiles every regular expression literal when it compiles the body: it
// rewrites the pattern for Go's regexp, and gives one that Go cannot run (a
// lookahead, a back reference, a repeat over 1,000) to the regexp2 package.
// Go's regexp writes counted repeats out, (?:a{100}){10} into a thousand a's,
// so a short literal can take a lot of memory. Its own limit is 3.3 million
// instructions for one pattern, some 700 MB, and there is none for a body.
//
// So the cost is worked out before, on the tree that Go's own parser makes of the
// very pattern goja would hand it. Nothing here reads a pattern by rules of its
// own: such a reader would differ from the real one somewhere.
const (
	// maxRegexpBytes bounds the memory that compiling all regular expressions of
	// a body allocates, by the estimate below. A part of it, a quarter in the
	// cases measured, stays in use as long as the body is cached. By the same
	// estimate the body shipped with loomcycle that takes most, kb/answer with
	// 33 regular expressions, takes 6.4 MB.
	maxRegexpBytes = 64 << 20

	// maxFoldedChars bounds the characters in the class ranges of all regular
	// expressions with the i flag. Go looks at each of them for its other case
	// while it parses; this many take it about 0.1 s. [\u4e00-\u9fff] is 41,000,
	// and the shipped bodies have at most 608 in all.
	maxFoldedChars = 8_000_000

	// lastFolded is the last character that has another case. Go looks at none
	// after it.
	lastFolded = 0x1e943
)

var errRegexpSize = fmt.Errorf("the regular expressions are too large once their counted repeats, such as (...){100}, are written out: compiling them may take at most %d MB for all together", maxRegexpBytes>>20)

// regexpCost adds up what the regular expression literals of a body cost.
type regexpCost struct {
	bytes  float64 // never overflows, however deep repeats nest
	folded int
}

// add counts a literal and refuses it when the body's are then over a limit. An
// invalid pattern costs nothing: goja refuses it with a better message.
func (c *regexpCost) add(pattern, flags string) error {
	has := func(flag string) bool { return strings.Contains(flags, flag) }
	if has("u") {
		pattern = joined(pattern)
	} else {
		pattern = surrogates(pattern)
	}
	text, err := parser.TransformRegExp(pattern, has("s"), has("u"))
	var forRegexp2 parser.RegexpErrorIncompatible
	switch {
	case errors.As(err, &forRegexp2):
		return c.count(regexp2Bytes(pattern))
	case err != nil:
		return nil
	}
	if has("i") {
		// Before the parse, which is what takes the time.
		if c.folded += foldedChars(text); c.folded > maxFoldedChars {
			return errRegexpSize
		}
	}
	mode := ""
	for _, flag := range []string{"m", "s", "i"} {
		if has(flag) {
			mode += flag
		}
	}
	if mode != "" {
		text = "(?" + mode + ":" + text + ")"
	}
	// The first thing regexp.Compile does. It writes no repeat out, and nests no
	// deeper than 1,000, so its time and memory follow the pattern's length.
	tree, err := syntax.Parse(text, syntax.Perl)
	var syntaxError *syntax.Error
	switch {
	case errors.As(err, &syntaxError) && syntaxError.Code == syntax.ErrInvalidRepeatSize:
		return c.count(regexp2Bytes(pattern))
	case err != nil:
		return nil
	}
	p := programOf(tree)
	if err := c.count(1000 + 150*float64(len(text)) + 80*p.parsed + 400*p.insts); err != nil {
		return err
	}
	if p.runes >= maxOnePass {
		return nil
	}
	prog, err := syntax.Compile(tree.Simplify())
	if err != nil {
		return nil
	}
	return c.count(onePassBytes(prog))
}

func (c *regexpCost) count(bytes float64) error {
	if c.bytes += bytes; c.bytes > maxRegexpBytes {
		return errRegexpSize
	}
	return nil
}

// program is what a part of a pattern compiles to.
type program struct {
	insts  float64 // instructions, at most
	runes  float64 // the instructions of them that match a character, at least
	parsed float64 // character ranges as the parser keeps them, before repeats
}

// maxOnePass is the number of instructions from which on Go builds no second
// program.
const maxOnePass = 1000

// onePassBytes estimates what Go allocates while it tries to build a second,
// faster program for a pattern that is anchored at the start of the text. For
// that it goes from every character instruction to the next ones it can reach,
// and gives each instruction on the way a copy of the ranges it can lead to. So
// a small program can take much, and only the program itself tells how much.
func onePassBytes(prog *syntax.Prog) float64 {
	start := &prog.Inst[prog.Start]
	if len(prog.Inst) >= maxOnePass || start.Op != syntax.InstEmptyWidth || syntax.EmptyOp(start.Arg)&syntax.EmptyBeginText == 0 {
		return 0
	}
	copied := 0
	begins := map[uint32]bool{uint32(prog.Start): true}
	var todo []uint32
	for _, inst := range prog.Inst {
		switch inst.Op {
		case syntax.InstRune, syntax.InstRune1, syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
			begins[inst.Out] = true
			copied += len(inst.Rune)/2 + 4 // its own, or the cases of one character
		}
	}
	for pc := range begins {
		seen := make([]bool, len(prog.Inst))
		passes, ranges := 0, 0
		todo = append(todo[:0], pc)
		for len(todo) > 0 {
			pc := todo[len(todo)-1]
			todo = todo[:len(todo)-1]
			if seen[pc] {
				continue
			}
			seen[pc] = true
			switch inst := &prog.Inst[pc]; inst.Op {
			case syntax.InstMatch, syntax.InstFail:
			case syntax.InstAlt, syntax.InstAltMatch:
				passes++
				todo = append(todo, inst.Out, inst.Arg)
			case syntax.InstCapture, syntax.InstNop, syntax.InstEmptyWidth:
				passes++
				todo = append(todo, inst.Out)
			default:
				ranges += len(inst.Rune)/2 + 4
			}
		}
		copied += passes * (ranges + 1)
	}
	return 1000*float64(len(prog.Inst)) + 50*float64(copied)
}

// programOf follows regexp/syntax's compiler. The tree is no deeper than 1,000,
// so it may recurse; a repeat is visited once.
func programOf(re *syntax.Regexp) (p program) {
	for _, sub := range re.Sub {
		q := programOf(sub)
		p = program{p.insts + q.insts, p.runes + q.runes, p.parsed + q.parsed}
	}
	match := func(n, ranges float64) {
		p = program{insts: n, runes: n, parsed: ranges}
	}
	switch re.Op {
	case syntax.OpLiteral:
		n := float64(len(re.Rune))
		if re.Flags&syntax.FoldCase != 0 {
			match(n, 4*n) // no character has more than three others
		} else {
			match(n, n)
		}
	case syntax.OpCharClass:
		match(1, float64(len(re.Rune)/2))
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		match(1, 2)
	case syntax.OpCapture:
		p.insts += 2
	case syntax.OpAlternate:
		p.insts += float64(len(re.Sub))
	case syntax.OpRepeat:
		// x{2,5} is xx(x(x(x)?)?)?, x{2,} is xx+, and x{0} is nothing.
		p.runes *= float64(max(re.Min, re.Max))
		p.insts = (p.insts + 1) * float64(max(re.Min, re.Max, 1))
	default:
		p.insts++
	}
	return p
}

// regexp2Bytes estimates what regexp2 allocates to compile a pattern. It keeps
// a repeat as a count and a range as its two ends, so its work follows the
// length of the pattern.
func regexp2Bytes(pattern string) float64 {
	return 5000 + 500*float64(len(pattern))
}

// foldedChars returns at least the number of characters in the class ranges of
// a pattern for Go's regexp. A range ends in one character or one escape after
// its "-"; every "-" is counted, whether or not it makes a range.
func foldedChars(pattern string) int {
	n := 0
	for i := 0; i < len(pattern); i++ {
		if pattern[i] != '-' {
			continue
		}
		first, _ := utf8.DecodeLastRuneInString(pattern[:i])
		if first < utf8.RuneSelf {
			first = 0 // may be the end of an escape
		}
		n += max(min(lastChar(pattern[i+1:]), lastFolded)-int(first), 0) + 1
	}
	return n
}

// lastChar returns the character s starts with, or a larger one.
func lastChar(s string) int {
	if s == "" {
		return 0
	}
	if s[0] != '\\' {
		r, _ := utf8.DecodeRuneInString(s)
		return int(r)
	}
	if !strings.HasPrefix(s, `\x{`) {
		if len(s) > 1 && s[1] < utf8.RuneSelf {
			return 0o777 // the most of any other escape
		}
		return math.MaxInt32
	}
	v := 0
	for i := 3; i < len(s) && digitOf(s[i]) < 16 && v <= lastFolded; i++ {
		v = v<<4 | int(digitOf(s[i]))
	}
	return v
}

// surrogates writes characters beyond U+FFFF as two escapes, as goja does for a
// pattern without the u flag.
func surrogates(pattern string) string {
	var b strings.Builder
	done, last := 0, rune(0)
	for i, r := range pattern {
		if r > 0xffff {
			b.WriteString(pattern[done:i])
			if last == '\\' {
				b.WriteByte('\\')
			}
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+r>>10, 0xdc00+r&0x3ff)
			done = i + utf8.UTFMax
		}
		last = r
	}
	if done == 0 {
		return pattern
	}
	return b.String() + pattern[done:]
}

// joined writes two escapes that are the halves of one character as that
// character, as goja does for a pattern with the u flag.
func joined(pattern string) string {
	var b strings.Builder
	done := 0
	for i := 0; i < len(pattern); i++ {
		if pattern[i] != '\\' {
			continue
		}
		first, w1 := unicodeEscape(pattern[i:])
		if w1 == 6 && first>>10 == 0xd800>>10 {
			if second, w2 := unicodeEscape(pattern[i+w1:]); w2 == 6 && second>>10 == 0xdc00>>10 {
				b.WriteString(pattern[done:i])
				b.WriteRune(utf16.DecodeRune(first, second))
				done = i + w1 + w2
				i = done - 1
				continue
			}
		}
		i++
	}
	if done == 0 {
		return pattern
	}
	return b.String() + pattern[done:]
}

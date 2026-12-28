package codejs

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// maxRegexpSize bounds what regexpSize gives for all regular expressions of
	// a source together. It is over MaxSource, so nothing without a counted
	// repeat or a wide range is refused. At the limit goja keeps about 20 MiB
	// for them, and takes 200 MiB for a moment.
	maxRegexpSize = 400_000

	// maxRepeat is the largest count Go's regexp takes. goja compiles a pattern
	// with a larger one by another engine, which does not write repeats out.
	maxRepeat = 1000

	// foldedPerUnit is how many characters of a range Go's regexp goes through,
	// to find those that differ in case only, in the time of one unit of size.
	foldedPerUnit = 16

	// maxFolded is the last character that has another case.
	maxFolded = 0x1e943
)

// regexpSize estimates, never too low, how large goja makes a regular
// expression literal when it compiles it. Go's regexp writes counted repeats
// out: (?:a{100}){10} takes the room of a thousand a's. And it goes through
// every character of a range in a class when the i flag is set.
func regexpSize(pattern, flags string) int {
	fold, unicode := strings.Contains(flags, "i"), strings.Contains(flags, "u")
	const limit = maxRegexpSize + 1 // more need not be told apart, nor overflow
	add := func(a, b int) int { return min(a+b, limit) }
	var (
		groups []int // sizes of the open groups up to where the inner one starts
		size   int   // of the current group so far, without its last item
		last   int   // of the last item, which a repeat applies to
		folds  int
	)
	item := func(n int) { size, last = add(size, last), n }
	for i := 0; i < len(pattern); {
		switch c := pattern[i]; c {
		case '\\':
			i++
			if i < len(pattern) {
				_, width := utf8.DecodeRuneInString(pattern[i:])
				if unicode { // its braces hold no repeat
					if _, escape := unicodeEscape(pattern[i-1:]); escape > 0 {
						width = escape - 1
					}
				}
				i += width
			}
			item(1)
		case '[':
			end, n := class(pattern[i:], fold)
			i += end
			folds = add(folds, n)
			item(1)
		case '(':
			i++
			item(0)
			groups = append(groups, size)
			size = 0
		case ')':
			i++
			if len(groups) == 0 { // a syntax error
				continue
			}
			inner := add(size, last)
			size, last = groups[len(groups)-1], add(inner, 2)
			groups = groups[:len(groups)-1]
		case '{':
			count, width := repeat(pattern[i:])
			if width == 0 {
				i++
				item(1)
				continue
			}
			i += width
			last = min(last*count+1, limit)
		default:
			_, width := utf8.DecodeRuneInString(pattern[i:])
			i += width
			item(1)
		}
	}
	for _, n := range groups {
		size = add(size, n)
	}
	return add(add(size, last), folds)
}

// repeat reads {n}, {n,} or {n,m} at the start of s and returns how often Go's
// regexp writes the item out, and the width, which is 0 when s starts with
// something else.
func repeat(s string) (count, width int) {
	end := 1
	for end < len(s) && (s[end] == ',' || s[end] >= '0' && s[end] <= '9') {
		end++
	}
	if end == len(s) || s[end] != '}' {
		return 0, 0
	}
	least, most, ranged := strings.Cut(s[1:end], ",")
	n, ok := counted(least)
	if !ok {
		return 0, 0
	}
	switch {
	case ranged && most == "":
		n++
	case ranged:
		m, ok := counted(most)
		if !ok {
			return 0, 0
		}
		n = max(n, m)
	}
	return max(min(n, maxRepeat), 1), end + 1
}

func counted(digits string) (int, bool) {
	if digits == "" || strings.Contains(digits, ",") {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil { // too large for an int
		n = maxRepeat
	}
	return n, true
}

// class reads a character class at the start of s. It returns its width, and
// with fold the size that stands for the time its ranges take.
func class(s string, fold bool) (width, size int) {
	i := 1
	for i < len(s) && s[i] != ']' {
		switch s[i] {
		case '\\':
			i++
			if i < len(s) {
				_, w := utf8.DecodeRuneInString(s[i:])
				i += w
			}
			continue
		case '-':
			if fold {
				size += min(rangeEnd(s[i+1:]), maxFolded) / foldedPerUnit
			}
		}
		i++
	}
	return min(i+1, len(s)), size
}

// rangeEnd returns the character s starts with, or the largest one when that
// takes more than a look at an escape.
func rangeEnd(s string) int {
	if s == "" || s[0] == ']' {
		return 0
	}
	if s[0] != '\\' {
		r, _ := utf8.DecodeRuneInString(s)
		return int(r)
	}
	if len(s) > 1 && s[1] != 'u' {
		return 0xff // \x, \c and an octal escape reach no further, a \w ends no range
	}
	if r, width := unicodeEscape(s); width > 0 {
		return int(r)
	}
	return maxFolded
}

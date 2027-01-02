package codejs

import (
	"strings"
)

// distinct is a class of n characters no two of which make a range.
func distinct(n, from int) string {
	var b strings.Builder
	for i := range n {
		b.WriteRune(rune(from + 2*i))
	}
	return "[" + b.String() + "]"
}

// alternatives is n branches that each start with a class of their own.
func alternatives(n, size int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = distinct(size, 0x3400+2*i*size) + "a"
	}
	return "(?:" + strings.Join(parts, "|") + ")"
}

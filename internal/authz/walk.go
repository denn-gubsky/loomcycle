package authz

import (
	"errors"
	"fmt"
	"strings"
)

// A `walk` resource is named by one label of the walk: `<label>/<value>`. A
// label value is free text, so a byte that would mean something else in a
// selector is written %XX, as in a URL: `/`, the globs `*` and `?`, `%`
// itself, a space and everything outside printable ASCII. A value is therefore
// never read as a pattern.

// WalkName is the resource name of a walk's label.
func WalkName(label, value string) string {
	var b strings.Builder
	b.WriteString(label)
	b.WriteByte('/')
	for i := 0; i < len(value); i++ {
		if c := value[i]; walkEncoded(c) {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func walkEncoded(c byte) bool {
	return c <= ' ' || c >= 0x7f || strings.IndexByte("/*?%", c) >= 0
}

// validWalkName checks a selector's name: a label and a value, each possibly a
// glob, and every %XX written the way WalkName writes it. One written another
// way (a lower-case %2f, an encoded letter) would match no walk, and a deny
// that matches nothing must not be stored.
func validWalkName(name string) error {
	if label, value, ok := strings.Cut(name, "/"); !ok || label == "" || value == "" || strings.Contains(value, "/") {
		return errors.New("a walk is named <label>/<value>, for example project/p_81; write a / inside the value as %2F")
	}
	for i := 0; i < len(name); i++ {
		if name[i] != '%' {
			if name[i] >= 0x7f {
				return errors.New("write each byte outside ASCII as %XX")
			}
			continue
		}
		c, ok := hexByte(name[i+1:])
		if !ok || !walkEncoded(c) {
			return errors.New("%XX must be two upper-case hex digits, and only for a / * ? %, a space or a byte outside printable ASCII")
		}
		i += 2
	}
	return nil
}

// hexByte reads the two upper-case hex digits s begins with.
func hexByte(s string) (byte, bool) {
	if len(s) < 2 {
		return 0, false
	}
	hi, lo := strings.IndexByte("0123456789ABCDEF", s[0]), strings.IndexByte("0123456789ABCDEF", s[1])
	return byte(hi<<4 | lo), hi >= 0 && lo >= 0
}

// WalkLabel is what a walk selector asks for: a label, and its value, or ""
// for every value.
type WalkLabel struct{ Label, Value string }

// WalkPattern reads a walk selector's name as the label a listing can be
// narrowed by. ok is false when it does not name one label (`*`, `proj*/x`). A
// value that is a glob reads as every value: a superset, which the caller
// narrows by asking about each walk.
func WalkPattern(name string) (l WalkLabel, ok bool) {
	label, value, ok := strings.Cut(name, "/")
	if !ok || strings.ContainsAny(label, "*?") {
		return WalkLabel{}, false
	}
	if strings.ContainsAny(value, "*?") {
		return WalkLabel{Label: label}, true
	}
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '%' {
			c, ok := hexByte(value[i+1:])
			if !ok {
				return WalkLabel{Label: label}, true
			}
			b.WriteByte(c)
			i += 2
			continue
		}
		b.WriteByte(value[i])
	}
	return WalkLabel{Label: label, Value: b.String()}, true
}

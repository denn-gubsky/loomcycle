package channelhooks

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"
)

// canonicalJSON renders a JSON value in the one form every worker gives it:
// keys sorted, no spacing, each number written out. A store may return a value
// as other text than was saved (Postgres keeps it as JSONB, which re-orders
// keys, re-spaces, and writes 1.5e3 as 1500), so text is only comparable in
// this form. Numbers are never read as float64: large integers stay exact.
// What does not parse is returned as it is.
func canonicalJSON(raw []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw
	}
	if _, err := dec.Token(); err != io.EOF {
		return raw
	}
	b, err := json.Marshal(plainNumbers(v))
	if err != nil {
		return raw
	}
	return b
}

// plainNumbers rewrites every number in v with plainNumber.
func plainNumbers(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			t[k] = plainNumbers(e)
		}
	case []any:
		for i, e := range t {
			t[i] = plainNumbers(e)
		}
	case json.Number:
		return json.Number(plainNumber(string(t)))
	}
	return v
}

// maxPlainExponent bounds what plainNumber writes out, so that a short number
// cannot become a very long one. It covers every float64; a number past it
// keeps its spelling.
const maxPlainExponent = 400

// plainNumber writes a JSON number as JSONB does: without an exponent, zero
// without a sign, and the digits after the point kept (1.50 stays 1.50).
func plainNumber(s string) string {
	num, neg := strings.CutPrefix(s, "-")
	if mant, exp, ok := cutExponent(num); ok {
		e, err := strconv.Atoi(exp)
		if err != nil || e > maxPlainExponent || e < -maxPlainExponent {
			return s
		}
		whole, frac, _ := strings.Cut(mant, ".")
		digits, point := whole+frac, len(whole)+e
		if point < 1 {
			digits, point = strings.Repeat("0", 1-point)+digits, 1
		}
		if point > len(digits) {
			digits += strings.Repeat("0", point-len(digits))
		}
		if num = strings.TrimLeft(digits[:point], "0"); num == "" {
			num = "0"
		}
		if point < len(digits) {
			num += "." + digits[point:]
		}
	}
	if neg && strings.Trim(num, "0.") != "" {
		return "-" + num
	}
	return num
}

func cutExponent(s string) (mantissa, exponent string, ok bool) {
	i := strings.IndexAny(s, "eE")
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+1:], true
}

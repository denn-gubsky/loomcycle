package fluid

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"strconv"
	"strings"
)

// The checks read a message with encoding/json, which takes the last of two
// equal keys and matches a field name in any case. The agent reads the
// message as it was stored, so a key written twice, or once as "value" and
// once as "Value", would let the check see one value and the agent another.
// strictKeys refuses both, at every level, before anything else reads the
// message.
func strictKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := scanValue(dec, 0); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return invalidf("one JSON value, with nothing after it")
	}
	return nil
}

// maxScanDepth bounds the nesting the scan follows; a tree is at most
// MaxDepth nodes deep, each node two levels (object, children array) plus
// its props.
const maxScanDepth = 4*MaxDepth + 16

func scanValue(dec *json.Decoder, depth int) error {
	if depth > maxScanDepth {
		return invalidf("the JSON nests deeper than %d", maxScanDepth)
	}
	tok, err := dec.Token()
	if err != nil {
		return invalidf("JSON: %v", err)
	}
	switch tok {
	case json.Delim('{'):
		seen := map[string]bool{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return invalidf("JSON: %v", err)
			}
			key, _ := kt.(string)
			folded := strings.ToLower(key)
			if seen[folded] {
				return invalidf("key %q appears twice (keys are compared ignoring case)", key)
			}
			seen[folded] = true
			if err := scanValue(dec, depth+1); err != nil {
				return err
			}
		}
		_, err = dec.Token() // }
	case json.Delim('['):
		for dec.More() {
			if err := scanValue(dec, depth+1); err != nil {
				return err
			}
		}
		_, err = dec.Token() // ]
	}
	if err != nil {
		return invalidf("JSON: %v", err)
	}
	return nil
}

// sameJSON compares two JSON values by meaning: objects whose keys come in
// another order are the same, and so are 1 and 1.0. Numbers are compared
// exactly, never through float64, so two numbers the agent would read as
// different are never taken for the same.
func sameJSON(a, b json.RawMessage) bool {
	x, ok := decodeNumbers(a)
	if !ok {
		return false
	}
	y, ok := decodeNumbers(b)
	return ok && equalJSON(x, y)
}

func decodeNumbers(raw json.RawMessage) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return v, true
}

// maxExponent bounds a number's exponent before it is read exactly: big.Rat
// expands 1e1000000000 in full, which a forged message must not make the
// core do. No value a surface sends needs more.
const maxExponent = 400

func exactNumber(n json.Number) (*big.Rat, bool) {
	s := string(n)
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exp, err := strconv.Atoi(strings.TrimPrefix(s[i+1:], "+"))
		if err != nil || exp > maxExponent || exp < -maxExponent {
			return nil, false
		}
	}
	return new(big.Rat).SetString(s)
}

func equalJSON(x, y any) bool {
	switch a := x.(type) {
	case json.Number:
		b, ok := y.(json.Number)
		if !ok {
			return false
		}
		ra, okA := exactNumber(a)
		rb, okB := exactNumber(b)
		return okA && okB && ra.Cmp(rb) == 0
	case map[string]any:
		b, ok := y.(map[string]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for k, v := range a {
			w, ok := b[k]
			if !ok || !equalJSON(v, w) {
				return false
			}
		}
		return true
	case []any:
		b, ok := y.([]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !equalJSON(a[i], b[i]) {
				return false
			}
		}
		return true
	default:
		return x == y // string, bool, nil
	}
}

package builtin

import (
	"encoding/json"
	"strings"
	"unicode"
)

// inputKeys returns the top-level keys of the JSON object raw, each filed under
// foldInputKey of its text, so a lookup by a field's lowercase json name finds
// it however the caller cased it. Nil when raw is not an object.
//
// Why: a tool decodes its input into a struct with encoding/json, which matches
// a key to a field case-insensitively ("Fields" fills `json:"fields"`). A
// presence check on the raw map read case-exactly saw that key as absent, so
// the decoded value and the presence check disagreed: update_chunk answered
// success, bumped the revision and wrote nothing, and a guard keyed on
// presence was skipped for a value the struct did carry.
//
// For presence only: when two spellings of one key are sent, which value is
// kept here is unspecified. Read values from the decoded struct.
func inputKeys(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		out[foldInputKey(k)] = v
	}
	return out
}

// foldInputKey maps every key encoding/json treats as one field name to the
// same string: each rune goes to the smallest rune of its Unicode simple-fold
// set, as encoding/json's own foldName does (so the Kelvin sign folds with k
// and the long s with s), and ASCII letters are then lowered, so a lowercase
// ASCII json name is its own fold and stays a plain map key.
func foldInputKey(k string) string {
	var b strings.Builder
	b.Grow(len(k))
	for _, r := range k {
		r = smallestFoldRune(r)
		if 'A' <= r && r <= 'Z' {
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// smallestFoldRune is the smallest rune of r's simple-fold set.
func smallestFoldRune(r rune) rune {
	for {
		r2 := unicode.SimpleFold(r)
		if r2 <= r {
			return r2
		}
		r = r2
	}
}

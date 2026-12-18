// Package jsonkey reads a JSON object's keys the way encoding/json matches
// them to struct fields, so a check over raw keys (presence, a denylist)
// agrees with the struct decode that follows it.
package jsonkey

import (
	"strings"
	"unicode"
)

// Fold maps every key encoding/json treats as one field name to the same
// string. encoding/json (v1) matches a key to a field case-insensitively, by
// Unicode simple folding: "User_Bearer" fills `json:"user_bearer"`, and so do
// the Kelvin sign for k and the long s for s. Fold sends each rune to the
// smallest rune of its simple-fold set, as encoding/json's own foldName does,
// then lowers ASCII letters, so a lowercase ASCII json name is its own fold and
// can be looked up as written.
//
// This matches encoding/json v1's matching (its fold.go). A build with
// GOEXPERIMENT=jsonv2 reimplements encoding/json on json/v2 and needs this
// re-checked against that build's matching.
func Fold(k string) string {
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

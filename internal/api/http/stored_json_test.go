package http

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// canonJSON is raw with sorted keys and no spaces. SQLite returns stored JSON
// as it was written; Postgres' jsonb returns the same value with its own
// spacing and key order, so a test compares the value. Empty raw (no value
// stored) stays empty.
func canonJSON[T ~string | ~[]byte](t testing.TB, raw T) string {
	t.Helper()
	if len(raw) == 0 {
		return ""
	}
	if !json.Valid([]byte(raw)) { // Decode would accept trailing data
		t.Fatalf("not JSON: %s", raw)
	}
	out, err := decodeCanon([]byte(raw))
	if err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return out
}

// decodeCanon reads the JSON value b starts with.
func decodeCanon(b []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber() // a float64 would make two large numbers equal
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// countJSON is how many times text, a prompt, carries exactly the object want,
// however the store spaced it.
func countJSON(t testing.TB, text, want string) int {
	t.Helper()
	want = canonJSON(t, want)
	n := 0
	for i := range len(text) {
		if text[i] != '{' {
			continue
		}
		if got, err := decodeCanon([]byte(text[i:])); err == nil && got == want {
			n++
		}
	}
	return n
}

// openSQLite is for a test that holds only on SQLite; its caller says why.
func openSQLite(t testing.TB, path string) teststore.Store {
	t.Helper()
	st, err := teststore.SQLite(t, path)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

package teststore

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// CanonicalJSON is stored JSON with sorted keys and no spaces, to compare with a
// literal written the same way: Postgres gives a JSONB value back with its own
// spacing and key order, SQLite as it was written. What is not one JSON value
// comes back unchanged.
func CanonicalJSON[T ~string | ~[]byte](stored T) string {
	dec := json.NewDecoder(bytes.NewReader([]byte(stored)))
	dec.UseNumber() // a large integer keeps its digits
	var v any
	if err := dec.Decode(&v); err != nil {
		return string(stored)
	}
	if _, err := dec.Token(); err != io.EOF {
		return string(stored)
	}
	var out strings.Builder
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return string(stored)
	}
	return strings.TrimSuffix(out.String(), "\n")
}

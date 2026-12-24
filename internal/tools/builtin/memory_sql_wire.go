package builtin

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"strconv"
	"time"
)

// SQLValueForWire maps one value so every client reads the same JSON (RFC HN
// §3.7): a 64-bit integer column and a numeric as a string (a JavaScript
// number rounds past 2^53 and a numeric past its float), timestamps and dates
// as ISO-8601, JSON parsed, bytes as base64. A value of a type not named here
// is sent as the driver returned it.
//
// The type is the column's database type name. On SQLite that is the declared
// type, so an INTEGER column (and an expression, which has none) stays a JSON
// number: assumed to hold ids and counts well inside 2^53. Declare BIGINT for
// a column that may not.
func SQLValueForWire(v any, typ string) any {
	switch x := v.(type) {
	case nil:
		return nil
	case int64:
		if typ == "INT8" || typ == "BIGINT" {
			return strconv.FormatInt(x, 10)
		}
		return x
	case float64:
		switch {
		case typ == "NUMERIC" || typ == "DECIMAL":
			return strconv.FormatFloat(x, 'f', -1, 64)
		case math.IsNaN(x) || math.IsInf(x, 0):
			return strconv.FormatFloat(x, 'g', -1, 64) // not representable in JSON
		}
		return x
	case time.Time:
		switch typ {
		case "DATE":
			return x.Format(time.DateOnly)
		case "TIMESTAMP":
			return x.Format("2006-01-02T15:04:05.999999999")
		}
		return x.UTC().Format(time.RFC3339Nano)
	case string:
		switch typ {
		case "JSON", "JSONB":
			if json.Valid([]byte(x)) {
				return json.RawMessage(x)
			}
		case "BYTEA", "BLOB":
			return base64.StdEncoding.EncodeToString([]byte(x))
		}
		return x
	case []byte:
		return base64.StdEncoding.EncodeToString(x)
	}
	return v
}

package workspacelink

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"unicode/utf8"
)

// schema is one compiled node of the JSON Schema subset a declared channel
// may carry (RFC HL §2): type, enum, required, maxLength and properties.
// Every other keyword is refused when the schema is declared, so a contract
// never reads as stricter than what is enforced.
//
// As in JSON Schema, each keyword applies only to the values it speaks of:
// required and properties constrain an object and pass any other value,
// and maxLength a string. A schema meaning "an object with these keys" says
// type: object as well.
type schema struct {
	typ        string // "" for any
	enum       []any  // nil for no enum; values decoded with UseNumber
	required   []string
	maxLength  int // -1 for none
	properties map[string]*schema
}

// schemaTypes are the type keyword's values. integer is a number with no
// fractional part, as JSON Schema has it (1.0 is an integer).
var schemaTypes = map[string]bool{
	"string": true, "number": true, "integer": true, "boolean": true,
	"object": true, "array": true, "null": true,
}

// compileSchema reads raw at depth (the root is 1), refusing what the subset
// does not take.
func compileSchema(raw json.RawMessage, depth int) (*schema, error) {
	if depth > MaxSchemaDepth {
		return nil, fmt.Errorf("properties nest deeper than %d levels", MaxSchemaDepth)
	}
	var kw map[string]json.RawMessage
	if err := json.Unmarshal(raw, &kw); err != nil || kw == nil {
		return nil, errors.New("a schema is a JSON object")
	}
	keys := make([]string, 0, len(kw))
	for k := range kw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	s := &schema{maxLength: -1}
	for _, k := range keys {
		v := kw[k]
		switch k {
		case "type":
			if err := json.Unmarshal(v, &s.typ); err != nil || !schemaTypes[s.typ] {
				return nil, fmt.Errorf("type: %s is not one of string, number, integer, boolean, object, array, null", v)
			}
		case "enum":
			var vals []json.RawMessage
			if err := json.Unmarshal(v, &vals); err != nil || len(vals) == 0 || len(vals) > MaxEnumValues {
				return nil, fmt.Errorf("enum: a list of 1 to %d values", MaxEnumValues)
			}
			s.enum = make([]any, len(vals))
			for i, raw := range vals {
				val, err := decodeValue(raw)
				if err != nil {
					return nil, fmt.Errorf("enum[%d]: %v", i, err)
				}
				s.enum[i] = val
			}
		case "required":
			if err := json.Unmarshal(v, &s.required); err != nil || s.required == nil {
				return nil, errors.New("required: a list of property names")
			}
			seen := map[string]bool{}
			for _, name := range s.required {
				if seen[name] {
					return nil, fmt.Errorf("required: %q is listed twice", name)
				}
				seen[name] = true
			}
		case "maxLength":
			// Decoded as a value, not into json.Number, which would also
			// take the string "3".
			val, err := decodeValue(v)
			n, ok := val.(json.Number)
			if err != nil || !ok {
				return nil, fmt.Errorf("maxLength: a whole number from 0 to %d", MaxMessageBytes)
			}
			m, err := n.Int64()
			if err != nil || m < 0 || m > MaxMessageBytes {
				return nil, fmt.Errorf("maxLength: a whole number from 0 to %d", MaxMessageBytes)
			}
			s.maxLength = int(m)
		case "properties":
			var props map[string]json.RawMessage
			if err := json.Unmarshal(v, &props); err != nil || props == nil {
				return nil, errors.New("properties: an object of property name to schema")
			}
			s.properties = make(map[string]*schema, len(props))
			for name, sub := range props {
				c, err := compileSchema(sub, depth+1)
				if err != nil {
					return nil, fmt.Errorf("properties.%s: %w", name, err)
				}
				s.properties[name] = c
			}
		default:
			return nil, fmt.Errorf("keyword %q is not taken (only type, enum, required, maxLength and properties)", k)
		}
	}
	return s, nil
}

// decodeValue decodes one JSON value, keeping numbers exact.
func decodeValue(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("more than one JSON value")
	}
	return v, nil
}

// match reports the first way v breaks s, at path.
func (s *schema) match(v any, path string) error {
	if s.typ != "" && !hasType(v, s.typ) {
		return fmt.Errorf("%s: want %s", path, s.typ)
	}
	if s.enum != nil {
		found := false
		for _, e := range s.enum {
			if equalJSON(v, e) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s: not one of the enum's values", path)
		}
	}
	if str, ok := v.(string); ok && s.maxLength >= 0 && utf8.RuneCountInString(str) > s.maxLength {
		return fmt.Errorf("%s: longer than %d characters", path, s.maxLength)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		// required and properties speak of objects only, as in JSON Schema.
		return nil
	}
	for _, name := range s.required {
		if _, ok := obj[name]; !ok {
			return fmt.Errorf("%s: %q is required", path, name)
		}
	}
	names := make([]string, 0, len(s.properties))
	for name := range s.properties {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if pv, ok := obj[name]; ok {
			if err := s.properties[name].match(pv, path+"."+name); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasType(v any, typ string) bool {
	switch typ {
	case "string":
		_, ok := v.(string)
		return ok
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		f, _, err := big.ParseFloat(string(n), 10, 256, big.ToNearestEven)
		return err == nil && f.IsInt()
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "null":
		return v == nil
	}
	return false
}

// equalJSON compares two decoded values as JSON values: numbers by value
// (1 and 1.0 are equal), objects by their members, arrays in order.
func equalJSON(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		fx, _, ex := big.ParseFloat(string(x), 10, 256, big.ToNearestEven)
		fy, _, ey := big.ParseFloat(string(y), 10, 256, big.ToNearestEven)
		return ex == nil && ey == nil && fx.Cmp(fy) == 0
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, xv := range x {
			yv, ok := y[k]
			if !ok || !equalJSON(xv, yv) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !equalJSON(x[i], y[i]) {
				return false
			}
		}
		return true
	default:
		// string, bool and nil compare as they are.
		return a == b
	}
}

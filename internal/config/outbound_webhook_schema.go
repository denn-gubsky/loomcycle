package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

// An outbound webhook's body_schema (RFC HX §3.1) is a SUBSET of JSON Schema,
// checked by the code below rather than by a schema library: the tree has
// none, and what a webhook author needs is "an object with these fields of
// these types", not references, combinators or formats. A keyword outside
// the subset is refused when the definition is written, so a schema never
// holds a constraint that is silently not enforced.
//
// Keywords: type (one of object, array, string, number, integer, boolean,
// null), properties, required, additionalProperties (true or false), items
// (one schema), enum (strings, numbers, booleans, null), minLength,
// maxLength, minimum, maximum, minItems, maxItems, and the annotations title
// and description.

const (
	maxBodySchemaBytes = 16 << 10
	maxBodySchemaDepth = 8
)

var bodySchemaTypes = []string{"object", "array", "string", "number", "integer", "boolean", "null"}

// bodySchema is one schema node. Pointers tell "absent" from zero.
type bodySchema struct {
	Type                 string                 `json:"type,omitempty"`
	Properties           map[string]*bodySchema `json:"properties,omitempty"`
	Required             []string               `json:"required,omitempty"`
	AdditionalProperties *bool                  `json:"additionalProperties,omitempty"`
	Items                *bodySchema            `json:"items,omitempty"`
	Enum                 []json.RawMessage      `json:"enum,omitempty"`
	MinLength            *int                   `json:"minLength,omitempty"`
	MaxLength            *int                   `json:"maxLength,omitempty"`
	Minimum              *float64               `json:"minimum,omitempty"`
	Maximum              *float64               `json:"maximum,omitempty"`
	MinItems             *int                   `json:"minItems,omitempty"`
	MaxItems             *int                   `json:"maxItems,omitempty"`
	Title                string                 `json:"title,omitempty"`
	Description          string                 `json:"description,omitempty"`
}

// CheckBodySchema reports whether raw is a schema of the supported subset.
func CheckBodySchema(raw json.RawMessage) error {
	_, err := parseBodySchema(raw)
	return err
}

func parseBodySchema(raw json.RawMessage) (*bodySchema, error) {
	if len(raw) > maxBodySchemaBytes {
		return nil, fmt.Errorf("larger than %d bytes", maxBodySchemaBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	// A keyword the subset lacks is an unknown field of the node: refused,
	// with its name, rather than accepted and never enforced.
	dec.DisallowUnknownFields()
	var s bodySchema
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("not a schema of the supported subset: %s", schemaDecodeReason(err))
	}
	if dec.More() {
		return nil, errors.New("more than one JSON value")
	}
	if err := s.check("$", 1); err != nil {
		return nil, err
	}
	return &s, nil
}

// schemaDecodeReason keeps the decoder's message (which names the unknown
// keyword or the mistyped one) without its "json: " prefix.
func schemaDecodeReason(err error) string {
	return strings.TrimPrefix(err.Error(), "json: ")
}

func (s *bodySchema) check(place string, depth int) error {
	if depth > maxBodySchemaDepth {
		return fmt.Errorf("%s: nested deeper than %d levels", place, maxBodySchemaDepth)
	}
	if s.Type != "" && !slices.Contains(bodySchemaTypes, s.Type) {
		return fmt.Errorf("%s.type: %q is not one of %s", place, s.Type, strings.Join(bodySchemaTypes, ", "))
	}
	for _, b := range []struct {
		name string
		v    *int
	}{{"minLength", s.MinLength}, {"maxLength", s.MaxLength}, {"minItems", s.MinItems}, {"maxItems", s.MaxItems}} {
		if b.v != nil && *b.v < 0 {
			return fmt.Errorf("%s.%s: may not be negative", place, b.name)
		}
	}
	for _, name := range s.Required {
		if _, ok := s.Properties[name]; !ok && s.AdditionalProperties != nil && !*s.AdditionalProperties {
			return fmt.Errorf("%s.required: %q is required but not a property, and additionalProperties is false", place, name)
		}
	}
	for i, e := range s.Enum {
		var v any
		if err := json.Unmarshal(e, &v); err != nil {
			return fmt.Errorf("%s.enum[%d]: not a JSON value", place, i)
		}
		switch v.(type) {
		case map[string]any, []any:
			return fmt.Errorf("%s.enum[%d]: an object or array is not supported as an enum value", place, i)
		}
	}
	names := make([]string, 0, len(s.Properties))
	for name := range s.Properties {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		child := s.Properties[name]
		if child == nil {
			return fmt.Errorf("%s.properties.%s: must be a schema", place, name)
		}
		if err := child.check(place+".properties."+name, depth+1); err != nil {
			return err
		}
	}
	if s.Items != nil {
		return s.Items.check(place+".items", depth+1)
	}
	return nil
}

// ValidateBody checks a JSON body against a body_schema. An empty schema
// accepts every body. The error names the place in the body ("$.title") and
// what was expected, and never quotes the body's own text: it is returned to
// a model and written to logs.
func ValidateBody(schema, body json.RawMessage) error {
	if len(schema) == 0 {
		return nil
	}
	s, err := parseBodySchema(schema)
	if err != nil {
		return fmt.Errorf("the definition's body_schema is not valid: %w", err)
	}
	// The body is sent as the caller wrote it, so it must read one way
	// only: a receiver that takes the first of two equal keys, or repairs
	// invalid UTF-8 differently, would otherwise act on a value this check
	// never saw.
	if err := CheckBodyUnambiguous(body); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return errors.New("body: not valid JSON")
	}
	return s.validate("$", v)
}

// CheckBodyUnambiguous reports whether body is one JSON value that every
// parser reads the same way:
//
//   - valid UTF-8;
//   - no object with a key written twice: Go's decoder keeps the last of two
//     equal keys and others keep the first, so a body with both would pass a
//     check on one value and deliver the other;
//   - no object with two keys that differ only by letter case: a receiver
//     that binds fields case-insensitively (Go's own struct decoding does)
//     would take "To" for "to";
//   - no escaped surrogate that is not half of a pair: parsers replace,
//     keep or refuse one, each differently.
func CheckBodyUnambiguous(body json.RawMessage) error {
	if !utf8.Valid(body) {
		return errors.New("body: not valid UTF-8")
	}
	if hasLoneSurrogateEscape(body) {
		return errors.New("body: a string has an escaped surrogate that is not half of a pair")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	// One set of keys per open object; nil marks an open array.
	var open []map[string]bool
	// inKey: the next string token in the innermost object is a key.
	var inKey []bool
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.New("body: not valid JSON")
		}
		n := len(open)
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				open, inKey = append(open, map[string]bool{}), append(inKey, true)
				continue
			case '[':
				open, inKey = append(open, nil), append(inKey, false)
				continue
			default:
				open, inKey = open[:n-1], inKey[:n-1]
				n--
			}
		case string:
			if n > 0 && open[n-1] != nil && inKey[n-1] {
				// Upper then lower folds the letters whose two cases do not
				// map back to each other (the long s, the Kelvin sign) onto
				// the plain letter, which a single ToLower would leave apart.
				folded := strings.ToLower(strings.ToUpper(t))
				if open[n-1][folded] {
					// The key is the caller's text: not quoted.
					return errors.New("body: an object has the same key twice, or two keys that differ only by case")
				}
				open[n-1][folded] = true
				inKey[n-1] = false
				continue
			}
		}
		// A value just ended (a scalar, or a closed object or array): in an
		// object, a key comes next.
		if n > 0 && open[n-1] != nil {
			inKey[n-1] = true
		}
		if n == 0 {
			if dec.More() {
				return errors.New("body: more than one JSON value")
			}
		}
	}
	return nil
}

func (s *bodySchema) validate(place string, v any) error {
	if s.Type != "" && !jsonIsType(v, s.Type) {
		return fmt.Errorf("body: %s must be %s", place, article(s.Type))
	}
	if len(s.Enum) > 0 && !enumHolds(s.Enum, v) {
		return fmt.Errorf("body: %s is not one of the allowed values", place)
	}
	switch t := v.(type) {
	case string:
		n := utf8.RuneCountInString(t)
		if s.MinLength != nil && n < *s.MinLength {
			return fmt.Errorf("body: %s is shorter than %d characters", place, *s.MinLength)
		}
		if s.MaxLength != nil && n > *s.MaxLength {
			return fmt.Errorf("body: %s is longer than %d characters", place, *s.MaxLength)
		}
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return fmt.Errorf("body: %s is not a number in range", place)
		}
		if s.Minimum != nil && f < *s.Minimum {
			return fmt.Errorf("body: %s is below %v", place, *s.Minimum)
		}
		if s.Maximum != nil && f > *s.Maximum {
			return fmt.Errorf("body: %s is above %v", place, *s.Maximum)
		}
	case []any:
		if s.MinItems != nil && len(t) < *s.MinItems {
			return fmt.Errorf("body: %s has fewer than %d items", place, *s.MinItems)
		}
		if s.MaxItems != nil && len(t) > *s.MaxItems {
			return fmt.Errorf("body: %s has more than %d items", place, *s.MaxItems)
		}
		if s.Items != nil {
			for i, item := range t {
				if err := s.Items.validate(fmt.Sprintf("%s[%d]", place, i), item); err != nil {
					return err
				}
			}
		}
	case map[string]any:
		for _, name := range s.Required {
			if _, ok := t[name]; !ok {
				return fmt.Errorf("body: %s.%s is required", place, name)
			}
		}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			child, declared := s.Properties[k]
			if !declared {
				if s.AdditionalProperties != nil && !*s.AdditionalProperties {
					// The key is the caller's text: say where, not what.
					return fmt.Errorf("body: %s has a field the schema does not declare", place)
				}
				continue
			}
			if err := child.validate(place+"."+k, t[k]); err != nil {
				return err
			}
		}
	}
	return nil
}

func jsonIsType(v any, typ string) bool {
	switch typ {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		f, err := n.Float64()
		// 1.0 and 1e3 are integers in JSON Schema; 1.5 is not.
		return err == nil && f == math.Trunc(f) && !math.IsInf(f, 0)
	}
	return false
}

// enumHolds compares by JSON value: numbers by value (1 and 1.0 are equal),
// everything else by its compact encoding.
func enumHolds(enum []json.RawMessage, v any) bool {
	for _, e := range enum {
		dec := json.NewDecoder(bytes.NewReader(e))
		dec.UseNumber()
		var want any
		if dec.Decode(&want) != nil {
			continue
		}
		wn, wok := want.(json.Number)
		vn, vok := v.(json.Number)
		if wok && vok {
			a, errA := wn.Float64()
			b, errB := vn.Float64()
			if errA == nil && errB == nil && a == b {
				return true
			}
			continue
		}
		if wok != vok {
			continue
		}
		if want == v {
			return true
		}
	}
	return false
}

func article(typ string) string {
	if typ == "object" || typ == "array" || typ == "integer" {
		return "an " + typ
	}
	if typ == "null" {
		return "null"
	}
	return "a " + typ
}

// hasLoneSurrogateEscape reports whether the raw JSON holds a \uD800..\uDBFF
// escape not followed at once by a \uDC00..\uDFFF escape, or a low half
// with no high half before it. It reads the escapes as written: the decoded
// text cannot tell a replacement character an escape produced from one the
// caller wrote. A backslash occurs in valid JSON only inside a string, and
// the decoder refuses a body where one occurs anywhere else.
func hasLoneSurrogateEscape(raw []byte) bool {
	surrogate := func(i int) (code int, ok bool) {
		if i+6 > len(raw) || raw[i] != '\\' || raw[i+1] != 'u' {
			return 0, false
		}
		for _, c := range raw[i+2 : i+6] {
			code <<= 4
			switch {
			case c >= '0' && c <= '9':
				code |= int(c - '0')
			case c >= 'a' && c <= 'f':
				code |= int(c-'a') + 10
			case c >= 'A' && c <= 'F':
				code |= int(c-'A') + 10
			default:
				return 0, false
			}
		}
		return code, code >= 0xD800 && code <= 0xDFFF
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		code, ok := surrogate(i)
		if !ok {
			i++ // skip the escaped character, a second backslash included
			continue
		}
		if code >= 0xDC00 {
			return true // a low half with no high half before it
		}
		low, ok := surrogate(i + 6)
		if !ok || low < 0xDC00 {
			return true
		}
		i += 11
	}
	return false
}

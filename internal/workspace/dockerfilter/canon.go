package dockerfilter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
)

// A checked body (container create, exec create, network create, exec
// start) is rebuilt before it is checked (RFC HJ §3.1, D2).
//
// The daemon decodes JSON with Go's encoding/json, which matches an object
// key to a struct field without regard to case, Unicode folding included
// ("ſ" is "s", the Kelvin sign is "k"), and lets the last of two such keys
// win. A check that reads "Privileged" would miss {"PRIVILEGED":true}. So a
// body is parsed strictly first: every key ASCII letters and digits, no two
// keys of one object equal under folding (exactly equal, for a map), every
// key a field of the canonical struct, which holds only the fields the
// engine's CLI sends at the pinned API version. The keys are renamed to the
// field's own name, the result is decoded into that struct, the checks read
// the struct, and the struct, re-encoded, is what goes to the daemon. The
// client's bytes never do.

// errRefused wraps every reason a body is refused for.
var errRefused = errors.New("refused")

func refusedf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errRefused, fmt.Sprintf(format, a...))
}

// maxDepth bounds the nesting of a checked body; the engine's deepest is 4.
const maxDepth = 16

// shape is a canonical struct type's field table, derived from the struct
// itself so the two cannot differ.
type shape struct {
	// byFold maps a field's lower-case name to its name.
	byFold map[string]string
	// nested is a field whose value is itself a canonical struct.
	nested map[string]*shape
	// mapOf is a field whose value is a map of canonical structs (an
	// endpoint per network); its keys are kept as they are.
	mapOf map[string]*shape
}

var shapes sync.Map // reflect.Type -> *shape

// shapeOf derives t's field table: t is a struct whose exported fields carry
// a json tag naming the field (the name the daemon's struct gives it).
func shapeOf(t reflect.Type) *shape {
	if s, ok := shapes.Load(t); ok {
		return s.(*shape)
	}
	s := &shape{byFold: map[string]string{}, nested: map[string]*shape{}, mapOf: map[string]*shape{}}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		s.byFold[strings.ToLower(name)] = name
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		switch {
		case ft.Kind() == reflect.Struct:
			s.nested[name] = shapeOf(ft)
		case ft.Kind() == reflect.Map && ft.Elem().Kind() == reflect.Struct:
			s.mapOf[name] = shapeOf(ft.Elem())
		case ft.Kind() == reflect.Map && ft.Elem().Kind() == reflect.Pointer && ft.Elem().Elem().Kind() == reflect.Struct:
			s.mapOf[name] = shapeOf(ft.Elem().Elem())
		}
	}
	shapes.Store(t, s)
	return s
}

// decodeCanonical parses body strictly, renames its keys to into's fields
// and decodes it into into (a pointer to a canonical struct).
func decodeCanonical(body []byte, into any) error {
	v, err := parseStrict(body)
	if err != nil {
		return err
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return refusedf("the body is not a JSON object")
	}
	t := reflect.TypeOf(into).Elem()
	c, err := canon(obj, shapeOf(t), "")
	if err != nil {
		return err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return refusedf("re-encoding: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return refusedf("%v", err)
	}
	return nil
}

// canon renames obj's keys to s's fields, recursively; see the top of this
// file.
func canon(obj map[string]any, s *shape, where string) (map[string]any, error) {
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		if !plainKey(k) {
			return nil, refusedf("%sfield %q: only ASCII letters and digits", where, k)
		}
		name, ok := s.byFold[strings.ToLower(k)]
		if !ok {
			return nil, refusedf("%sunknown field %s", where, k)
		}
		if _, dup := out[name]; dup {
			return nil, refusedf("%sfield %s given twice", where, name)
		}
		switch {
		case s.nested[name] != nil && v != nil:
			m, ok := v.(map[string]any)
			if !ok {
				return nil, refusedf("%s%s: not an object", where, name)
			}
			c, err := canon(m, s.nested[name], where+name+".")
			if err != nil {
				return nil, err
			}
			out[name] = c
		case s.mapOf[name] != nil && v != nil:
			m, ok := v.(map[string]any)
			if !ok {
				return nil, refusedf("%s%s: not an object", where, name)
			}
			mm := make(map[string]any, len(m))
			for mk, mv := range m {
				if mv == nil {
					mm[mk] = nil
					continue
				}
				o, ok := mv.(map[string]any)
				if !ok {
					return nil, refusedf("%s%s.%s: not an object", where, name, mk)
				}
				c, err := canon(o, s.mapOf[name], where+name+"."+mk+".")
				if err != nil {
					return nil, err
				}
				mm[mk] = c
			}
			out[name] = mm
		default:
			out[name] = v
		}
	}
	return out, nil
}

// plainKey is a key a struct field could be named: ASCII letters and digits
// only. Anything else either matches no field or matches one only under the
// Unicode folding Go applies, which is exactly what must not slip through.
func plainKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// parseStrict parses one JSON value, refusing an object with a key given
// twice (exactly; folding is canon's) and nesting deeper than maxDepth.
// Numbers stay json.Number, so re-encoding loses no digit.
func parseStrict(body []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	v, err := parseValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, refusedf("data after the JSON value")
	}
	return v, nil
}

func parseValue(dec *json.Decoder, depth int) (any, error) {
	if depth > maxDepth {
		return nil, refusedf("nested too deep")
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, refusedf("not JSON: %v", err)
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			m := map[string]any{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, refusedf("not JSON: %v", err)
				}
				k, ok := kt.(string)
				if !ok {
					return nil, refusedf("not JSON: a key that is not a string")
				}
				if _, dup := m[k]; dup {
					return nil, refusedf("key %q given twice", k)
				}
				v, err := parseValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				m[k] = v
			}
			if _, err := dec.Token(); err != nil {
				return nil, refusedf("not JSON: %v", err)
			}
			return m, nil
		case '[':
			a := []any{}
			for dec.More() {
				v, err := parseValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, refusedf("not JSON: %v", err)
			}
			return a, nil
		}
		return nil, refusedf("not JSON: unexpected %v", t)
	default:
		return tok, nil
	}
}

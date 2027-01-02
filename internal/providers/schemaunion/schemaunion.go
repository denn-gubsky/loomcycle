// Package schemaunion folds the variants of a JSON Schema union (anyOf / oneOf)
// into one schema, for the providers that refuse a union in a tool's input.
//
// One flat schema cannot say "these fields with this kind, those with that one",
// so it has to admit every variant: it lists the values of all of them and
// requires only what all of them require. Anything narrower tells the model that
// a variant does not exist, or asks for a field the variant does not have.
// An object that several variants declare under one name is folded the same way,
// at every depth.
// (allOf is the opposite, every part applies at once, and is not folded here.)
package schemaunion

import "reflect"

// Fold returns one schema for variants, to be merged into parent, the schema
// that holds the union. merge is the driver's own "first one wins" merge, used
// for all but shared values, shared objects and required. conflict is the driver's own test for
// two schemas whose types differ: such a variant adds neither values nor
// requirements. A nil variant is one the driver could not read.
//
// Neither parent nor the variants are changed; the result may share parts with
// them.
func Fold(parent map[string]any, variants []map[string]any, merge func(dst, src map[string]any), conflict func(dst, src map[string]any) bool) map[string]any {
	out := map[string]any{}
	// The parent's type decides which variants fit, not that of whichever
	// variant comes first.
	if t, ok := parent["type"]; ok {
		out["type"] = t
	}
	var required []any
	first := true
	for _, v := range variants {
		rest := without(v, "enum", "const")
		if !conflict(out, v) {
			req, _ := v["required"].([]any)
			if first {
				required = req
				rest = v
			} else {
				required = intersect(required, req)
				out = widen(out, v)
			}
			first = false
			outProps, _ := out["properties"].(map[string]any)
			vProps, _ := v["properties"].(map[string]any)
			for name, p := range outProps {
				have, ok1 := p.(map[string]any)
				more, ok2 := vProps[name].(map[string]any)
				switch {
				case !ok1 || !ok2:
				case plainObject(have) && plainObject(more):
					outProps[name] = Fold(nil, []map[string]any{have, more}, merge, conflict)
				default:
					outProps[name] = widen(have, more)
				}
			}
		}
		merge(out, rest)
	}
	delete(out, "required")
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

// plainObject reports a schema of an object whose fields are all written in it.
// One that also holds a union or a $ref cannot be joined with another: what they
// say would then bind the other's fields too. The first declaration stays.
func plainObject(s map[string]any) bool {
	for _, k := range []string{"$ref", "allOf", "anyOf", "oneOf"} {
		if _, ok := s[k]; ok {
			return false
		}
	}
	if t, typed := s["type"]; typed {
		return t == "object"
	}
	_, ok := s["properties"].(map[string]any)
	return ok
}

// widen returns a with its enum/const extended by b's. A side that lists no
// values takes any, and so does the result. Two different types keep a as it is.
func widen(a, b map[string]any) map[string]any {
	at, aTyped := a["type"]
	bt, bTyped := b["type"]
	if aTyped && bTyped && !reflect.DeepEqual(at, bt) {
		return a
	}
	values, bValues := valuesOf(a), valuesOf(b)
	if values == nil {
		return a
	}
	out := without(a, "enum", "const")
	if bValues == nil {
		return out
	}
	merged := append([]any{}, values...)
	for _, v := range bValues {
		if !contains(merged, v) {
			merged = append(merged, v)
		}
	}
	out["enum"] = merged
	return out
}

// valuesOf lists the values a schema allows, nil when it does not say.
func valuesOf(s map[string]any) []any {
	if e, ok := s["enum"].([]any); ok {
		return e
	}
	if c, ok := s["const"]; ok {
		return []any{c}
	}
	return nil
}

func intersect(a, b []any) []any {
	var out []any
	for _, v := range a {
		if contains(b, v) {
			out = append(out, v)
		}
	}
	return out
}

func contains(list []any, v any) bool {
	for _, have := range list {
		if reflect.DeepEqual(have, v) {
			return true
		}
	}
	return false
}

func without(s map[string]any, keys ...string) map[string]any {
	out := make(map[string]any, len(s))
	for k, v := range s {
		out[k] = v
	}
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

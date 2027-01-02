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

import (
	"encoding/json"
	"reflect"
)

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
	// Each list is gathered first and folded once, so the work grows with the
	// size of the variants, not with its square: they can come from a tenant's
	// own MCP server.
	var fit []map[string]any
	declared := map[string][]map[string]any{}
	for _, v := range variants {
		rest := without(v, "enum", "const", "required")
		if !conflict(out, v) {
			if len(fit) == 0 {
				rest = without(v, "required")
			}
			fit = append(fit, v)
			props, _ := v["properties"].(map[string]any)
			for name, p := range props {
				if schema, ok := p.(map[string]any); ok {
					declared[name] = append(declared[name], schema)
				}
			}
		}
		merge(out, rest)
	}
	if len(fit) == 0 {
		return out
	}
	out = widen(out, fit[1:])
	props, _ := out["properties"].(map[string]any)
	for name, schemas := range declared {
		if _, ok := props[name].(map[string]any); ok && len(schemas) > 1 {
			props[name] = foldProperty(schemas, merge, conflict)
		}
	}
	if required := commonRequired(fit); len(required) > 0 {
		out["required"] = required
	}
	return out
}

// foldProperty returns one schema for the declarations of one property.
func foldProperty(schemas []map[string]any, merge func(dst, src map[string]any), conflict func(dst, src map[string]any) bool) map[string]any {
	if !plainObject(schemas[0]) {
		return widen(schemas[0], schemas[1:])
	}
	var objects, others []map[string]any
	for _, s := range schemas {
		if plainObject(s) {
			objects = append(objects, s)
		} else {
			others = append(others, s)
		}
	}
	return widen(Fold(nil, objects, merge, conflict), others)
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

// widen returns a with its enum/const extended by those of the others. A side
// that lists no values takes any, and so does the result. One of another type
// than a adds nothing.
func widen(a map[string]any, others []map[string]any) map[string]any {
	values := valuesOf(a)
	if values == nil {
		return a
	}
	at, aTyped := a["type"]
	var merged []any
	seen := map[any]bool{}
	add := func(values []any) {
		for _, v := range values {
			if k := key(v); !seen[k] {
				seen[k] = true
				merged = append(merged, v)
			}
		}
	}
	add(values)
	changed := false
	for _, b := range others {
		if bt, bTyped := b["type"]; aTyped && bTyped && !reflect.DeepEqual(at, bt) {
			continue
		}
		changed = true
		more := valuesOf(b)
		if more == nil {
			return without(a, "enum", "const")
		}
		add(more)
	}
	if !changed {
		return a
	}
	out := without(a, "enum", "const")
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

// commonRequired lists what every one of the variants requires, in the order of
// the first.
func commonRequired(variants []map[string]any) []any {
	count := map[any]int{}
	for i, v := range variants {
		required, _ := v["required"].([]any)
		for _, r := range required {
			// Counted once for each variant, however often it names it.
			if k := key(r); count[k] == i {
				count[k]++
			}
		}
	}
	var out []any
	required, _ := variants[0]["required"].([]any)
	for _, r := range required {
		if k := key(r); count[k] == len(variants) {
			out = append(out, r)
			delete(count, k)
		}
	}
	return out
}

// composite is the key of an array or an object, which a map cannot hold.
type composite string

// key returns what equal JSON values, and only those, have in common.
func key(v any) any {
	switch v.(type) {
	case map[string]any, []any:
		b, _ := json.Marshal(v) // v was read from JSON, and the keys come sorted
		return composite(b)
	}
	return v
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

// Cost is the price of reading v once, without what it holds: one, and one more
// for every 64 bytes of its text or its keys. Text counts because a schema
// repeated through $ref repeats its text in what is sent.
func Cost(v any) int {
	size := 0
	switch n := v.(type) {
	case string:
		size = len(n)
	case map[string]any:
		for k := range n {
			size += len(k)
		}
	}
	return 1 + size/64
}

// Spend takes the cost of v and all it holds from budget, and stops once that is
// below zero. A driver calls it for each use of a $ref: the schema can come from
// a tenant's own MCP server, and a small one can refer to the same definition
// very often.
func Spend(v any, budget *int) {
	if *budget -= Cost(v); *budget < 0 {
		return
	}
	switch n := v.(type) {
	case map[string]any:
		for _, child := range n {
			if Spend(child, budget); *budget < 0 {
				return
			}
		}
	case []any:
		for _, child := range n {
			if Spend(child, budget); *budget < 0 {
				return
			}
		}
	}
}

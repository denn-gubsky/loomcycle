package anthropic

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/schemaunion"
)

// Anthropic's Messages API rejects a tool whose input_schema carries a
// combinator at the TOP LEVEL:
//
//	tools.N.custom.input_schema: input_schema does not support
//	oneOf, allOf, or anyOf at the top level
//
// A Zod `z.discriminatedUnion(...)` / `z.union(...)` at the ROOT of an
// MCP tool's input compiles (via zod-to-json-schema) to exactly that.
// This is the Anthropic-side manifestation of the same root cause the
// v0.8.10 Gemini sanitizer (sanitizeGeminiSchema) handles — but
// Anthropic's constraint is NARROWER: it forbids the combinator ONLY at
// the top level. Nested oneOf/anyOf/allOf, $ref, $defs, and
// additionalProperties are all accepted.
//
// So this sanitizer is deliberately minimal and SURGICAL: it flattens
// ONLY the top-level combinators, and those nested directly in them,
// into a single object schema (a union's variants through
// schemaunion.Fold, allOf's parts by joining properties + required,
// $ref variants resolved against the schema's own $defs/definitions),
// and returns every schema WITHOUT a top-level combinator byte-for-byte
// unchanged. Currently-working tools are untouched; nested unions Anthropic already accepts are preserved.
//
// The merge semantics intentionally mirror the Gemini sanitizer's
// mergeGeminiSchemaInto (union of properties + required, type-conflict
// defense) so the SAME union-rooted tool produces the same flattened
// shape on both providers — least-surprising, and already validated in
// production on the Gemini path for the union-rooted jobs-search-agent
// tools. What a union needs beyond that merge is shared: schemaunion.Fold.

// sanitizeAnthropicTools returns a copy of the tool list with each
// input_schema sanitized. The input slice + its ToolSpecs are not
// mutated (the raw schema may be shared with other providers in a
// fallback chain).
func sanitizeAnthropicTools(in []providers.ToolSpec) []providers.ToolSpec {
	if len(in) == 0 {
		return in
	}
	out := make([]providers.ToolSpec, len(in))
	for i, t := range in {
		t.InputSchema = sanitizeAnthropicToolSchema(t.InputSchema)
		out[i] = t
	}
	return out
}

// sanitizeAnthropicToolSchema flattens a top-level oneOf/anyOf/allOf into
// a single object schema. A schema with no top-level combinator (or one
// that doesn't parse as a JSON object) is returned unchanged.
func sanitizeAnthropicToolSchema(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return raw // not an object schema we recognise — leave it
	}

	if !hasAnthropicCombinator(root) {
		return raw // no top-level union → untouched (the common case)
	}
	budget := maxAnthropicSchemaNodes
	root = flattenAnthropicCombinators(root, collectAnthropicDefs(root), map[string]bool{}, &budget)
	if budget < 0 {
		return raw // too large once inlined; the API refuses it with a clear 400
	}
	// A union-rooted schema declares no top-level type; the flattened
	// result is an object.
	if _, ok := root["type"]; !ok {
		root["type"] = "object"
	}

	out, err := json.Marshal(root)
	if err != nil {
		return raw
	}
	return out
}

// collectAnthropicDefs gathers the top-level $defs / definitions blocks
// (where zod-to-json-schema hoists the discriminated-union variants),
// keyed by canonical JSON-pointer ref string.
func collectAnthropicDefs(root map[string]any) map[string]any {
	defs := map[string]any{}
	for _, bucket := range []string{"$defs", "definitions"} {
		if d, ok := root[bucket].(map[string]any); ok {
			for k, v := range d {
				defs["#/"+bucket+"/"+k] = v
			}
		}
	}
	return defs
}

// maxAnthropicSchemaNodes bounds the values read to flatten one schema. Definitions
// that each refer twice to the next double at every step, and the schema can
// come from a tenant's own MCP server. Real tools stay far below it.
const maxAnthropicSchemaNodes = 200_000

// anthropicCombinators is in the order the Gemini sanitizer takes them, which
// decides whose declaration of a shared property comes first.
var anthropicCombinators = [...]string{"allOf", "oneOf", "anyOf"}

func hasAnthropicCombinator(schema map[string]any) bool {
	for _, key := range anthropicCombinators {
		if _, ok := schema[key].([]any); ok {
			return true
		}
	}
	return false
}

// flattenAnthropicCombinators returns schema with every combinator it holds
// merged into it. The variants are flattened first: a union inside an allOf
// would otherwise only move up to the level where the API refuses it. What lies
// under properties is left alone. schema is not changed, as it may be a
// definition that other $refs use. visited holds the refs being inlined, budget the values that may still be read: once it
// is below zero the result is incomplete and must not be used.
func flattenAnthropicCombinators(schema, defs map[string]any, visited map[string]bool, budget *int) map[string]any {
	if !hasAnthropicCombinator(schema) {
		return schema
	}
	out := map[string]any{}
	if spendAnthropicNodes(schema, budget); *budget < 0 {
		return out
	}
	mergeAnthropicSchemaInto(out, schema) // copies what the merges below write to
	for _, key := range anthropicCombinators {
		variants, ok := schema[key].([]any)
		if !ok {
			continue
		}
		delete(out, key)
		parts := make([]map[string]any, len(variants))
		for i, v := range variants {
			parts[i] = resolveAnthropicVariant(v, defs, visited, budget)
			if spendAnthropicNodes(parts[i], budget); *budget < 0 {
				return out
			}
		}
		if key != "allOf" {
			parts = []map[string]any{schemaunion.Fold(out, parts, mergeAnthropicSchemaInto, anthropicTypesConflict)}
		}
		for _, part := range parts {
			// The merge reads again what is required so far.
			required, _ := out["required"].([]any)
			if *budget -= len(required); *budget < 0 {
				return out
			}
			mergeAnthropicSchemaInto(out, part)
		}
	}
	return out
}

// spendAnthropicNodes takes the number of values in v from budget, and stops once
// that is below zero. A $ref costs what it refers to, each time it is used.
func spendAnthropicNodes(v any, budget *int) {
	if *budget--; *budget < 0 {
		return
	}
	switch n := v.(type) {
	case map[string]any:
		for _, child := range n {
			if spendAnthropicNodes(child, budget); *budget < 0 {
				return
			}
		}
	case []any:
		for _, child := range n {
			if spendAnthropicNodes(child, budget); *budget < 0 {
				return
			}
		}
	}
}

// resolveAnthropicVariant returns the variant's object schema without a
// combinator of its own, following `$ref`s through defs. A dangling ref, one
// that leads back to itself, or a non-object variant yields nil (merged as a
// no-op; in a union, a variant that requires nothing).
func resolveAnthropicVariant(v any, defs map[string]any, visited map[string]bool, budget *int) map[string]any {
	if *budget--; *budget < 0 {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	if ref, ok := m["$ref"].(string); ok {
		if visited[ref] {
			return nil
		}
		visited[ref] = true
		defer delete(visited, ref)
		return resolveAnthropicVariant(defs[ref], defs, visited, budget)
	}
	return flattenAnthropicCombinators(m, defs, visited, budget)
}

// mergeAnthropicSchemaInto folds src into dst: existing dst keys win for
// scalars; `properties` maps merge key-by-key; `required` slices union. That is
// the meaning of allOf; the variants of a union go through schemaunion.Fold first.
// On a type conflict (dst object vs src array), src's structural fields
// (properties/items/required) are dropped — folding them across a type
// boundary produces a malformed schema. Mirrors mergeGeminiSchemaInto.
func mergeAnthropicSchemaInto(dst, src map[string]any) {
	if src == nil {
		return
	}
	typesConflict := anthropicTypesConflict(dst, src)
	structural := map[string]bool{"properties": true, "items": true, "required": true}
	for k, v := range src {
		if typesConflict && structural[k] {
			continue
		}
		switch k {
		case "properties":
			vmap, ok := v.(map[string]any)
			if !ok {
				continue
			}
			dstProps, _ := dst["properties"].(map[string]any)
			if dstProps == nil {
				dstProps = map[string]any{}
				dst["properties"] = dstProps
			}
			for pk, pv := range vmap {
				if _, exists := dstProps[pk]; !exists {
					dstProps[pk] = pv
				}
			}
		case "required":
			varr, ok := v.([]any)
			if !ok {
				continue
			}
			dstReq, _ := dst["required"].([]any)
			seen := map[string]bool{}
			for _, r := range dstReq {
				if s, ok := r.(string); ok {
					seen[s] = true
				}
			}
			for _, r := range varr {
				if s, ok := r.(string); ok && !seen[s] {
					dstReq = append(dstReq, s)
					seen[s] = true
				}
			}
			dst["required"] = dstReq
		default:
			if _, exists := dst[k]; !exists {
				dst[k] = v
			}
		}
	}
}

// anthropicTypesConflict reports two schemas that each name one type, and not
// the same one.
func anthropicTypesConflict(dst, src map[string]any) bool {
	dstType, dstHas := dst["type"].(string)
	srcType, srcHas := src["type"].(string)
	return dstHas && srcHas && dstType != srcType
}

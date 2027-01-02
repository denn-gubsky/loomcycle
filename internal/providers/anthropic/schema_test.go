package anthropic

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

func parseSchema(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("result not an object: %v (%s)", err, raw)
	}
	return m
}

func hasTopLevelCombinator(m map[string]any) bool {
	for _, k := range []string{"oneOf", "anyOf", "allOf"} {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

// The reproducer: a Zod discriminatedUnion at the ROOT compiles to a
// top-level anyOf of $ref variants + a $defs block — exactly the shape
// Anthropic 400s on. After sanitizing, the top-level combinator is gone
// and every variant's properties are merged into one object schema.
func TestSanitizeAnthropicToolSchema_FlattensTopLevelRefUnion(t *testing.T) {
	raw := json.RawMessage(`{
	  "anyOf": [ {"$ref": "#/$defs/Create"}, {"$ref": "#/$defs/Delete"} ],
	  "$defs": {
	    "Create": {"type":"object","properties":{"kind":{"const":"create"},"name":{"type":"string"}},"required":["kind","name"]},
	    "Delete": {"type":"object","properties":{"kind":{"const":"delete"},"id":{"type":"string"}},"required":["kind","id"]}
	  }
	}`)
	got := parseSchema(t, sanitizeAnthropicToolSchema(raw))
	if hasTopLevelCombinator(got) {
		t.Fatalf("top-level combinator survived: %v", got)
	}
	if got["type"] != "object" {
		t.Errorf("type = %v, want object", got["type"])
	}
	props, _ := got["properties"].(map[string]any)
	for _, want := range []string{"kind", "name", "id"} {
		if _, ok := props[want]; !ok {
			t.Errorf("merged properties missing %q: %v", want, props)
		}
	}
	// $defs may remain (Anthropic accepts nested $ref/$defs); the point
	// is only that the TOP LEVEL has no combinator.
}

func TestSanitizeAnthropicToolSchema_FlattensInlineUnion(t *testing.T) {
	raw := json.RawMessage(`{"oneOf":[
	  {"type":"object","properties":{"a":{"type":"string"}}},
	  {"type":"object","properties":{"b":{"type":"number"}}}
	]}`)
	got := parseSchema(t, sanitizeAnthropicToolSchema(raw))
	if hasTopLevelCombinator(got) {
		t.Fatalf("combinator survived: %v", got)
	}
	props, _ := got["properties"].(map[string]any)
	if _, ok := props["a"]; !ok {
		t.Errorf("missing a: %v", props)
	}
	if _, ok := props["b"]; !ok {
		t.Errorf("missing b: %v", props)
	}
}

// doublingRefs is a schema whose 40 definitions each refer twice to the next:
// small to send, 2^40 schemas once inlined.
func doublingRefs() string {
	var b strings.Builder
	for i := range 40 {
		fmt.Fprintf(&b, `"D%d":{"anyOf":[{"$ref":"#/$defs/D%d"},{"$ref":"#/$defs/D%d"}]},`, i, i+1, i+1)
	}
	return `{"type":"object","anyOf":[{"$ref":"#/$defs/D0"}],"$defs":{` + b.String() + `"D40":{"type":"object"}}}`
}

// wideRefs refers 50,000 times to one definition that requires 100,000 fields.
func wideRefs() string {
	wide := `"w":[` + strings.Repeat(`0,`, 100_000) + `0]`
	refs := strings.Repeat(`{"$ref":"#/$defs/W"},`, 50_000)
	return `{"type":"object","anyOf":[` + refs + `{}],"$defs":{"W":{` + strings.Replace(wide, "w", "required", 1) + `}}}`
}

// longRefs refers 10,000 times to one definition with a value of 20 KB, which
// the fold has to compare each time.
func longRefs() string {
	return `{"type":"object","anyOf":[` + strings.Repeat(`{"$ref":"#/$defs/L"},`, 10_000) +
		`{}],"$defs":{"L":{"properties":{"p":{"enum":[["` + strings.Repeat("x", 20_000) + `"]]}}}}}`
}

// One object has to stand for every variant of a union: it offers each variant's
// discriminator value, and requires only what all of them require. For allOf,
// where every part applies at once, all the requirements stay.
func TestSanitizeAnthropicToolSchema_FlatSchemaAdmitsEveryVariant(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		// The first variant's value was the only one kept once, which told the
		// model that the other variants do not exist.
		{"a discriminator with const",
			`{"anyOf":[
			  {"type":"object","properties":{"kind":{"type":"string","const":"create"},"name":{"type":"string"}},"required":["kind","name"]},
			  {"type":"object","properties":{"kind":{"type":"string","const":"delete"},"id":{"type":"string"}},"required":["kind","id"]}]}`,
			`{"properties":{"id":{"type":"string"},"kind":{"enum":["create","delete"],"type":"string"},"name":{"type":"string"}},"required":["kind"],"type":"object"}`},
		{"a discriminator with enum, a shared value listed once",
			`{"oneOf":[
			  {"type":"object","properties":{"kind":{"type":"string","enum":["create","copy"]}},"required":["kind"]},
			  {"type":"object","properties":{"kind":{"type":"string","enum":["copy","delete"]}},"required":["kind"]},
			  {"type":"object","properties":{"kind":{"type":"string","const":"purge"}},"required":["kind"]}]}`,
			`{"properties":{"kind":{"enum":["create","copy","delete","purge"],"type":"string"}},"required":["kind"],"type":"object"}`},
		{"a discriminator that is not a string",
			`{"anyOf":[{"type":"object","properties":{"ok":{"type":"boolean","const":true}}},{"type":"object","properties":{"ok":{"type":"boolean","const":false}}}]}`,
			`{"properties":{"ok":{"enum":[true,false],"type":"boolean"}},"type":"object"}`},
		{"a property one variant leaves open is open",
			`{"anyOf":[{"type":"object","properties":{"kind":{"type":"string","const":"a"}}},{"type":"object","properties":{"kind":{"type":"string"}}},{"type":"object","properties":{"kind":{"type":"string","const":"c"}}}]}`,
			`{"properties":{"kind":{"type":"string"}},"type":"object"}`},
		{"a property of two types keeps the first",
			`{"anyOf":[{"type":"object","properties":{"v":{"type":"string","enum":["a"]}}},{"type":"object","properties":{"v":{"type":"number","enum":[1]}}}]}`,
			`{"properties":{"v":{"enum":["a"],"type":"string"}},"type":"object"}`},
		{"what the schema around a union requires stays required",
			`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"anyOf":[{"properties":{"a":{"type":"string"}},"required":["a"]},{"properties":{"b":{"type":"string"}},"required":["b"]}]}`,
			`{"properties":{"a":{"type":"string"},"b":{"type":"string"},"id":{"type":"string"}},"required":["id"],"type":"object"}`},
		{"a variant of the surrounding type is used though one of another type comes first",
			`{"type":"object","oneOf":[{"type":"array","items":{"type":"string"}},{"type":"object","properties":{"f":{"type":"string"}},"required":["f"]}]}`,
			`{"properties":{"f":{"type":"string"}},"required":["f"],"type":"object"}`},
		{"a variant whose $ref leads nowhere requires nothing",
			`{"anyOf":[{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]},{"$ref":"#/$defs/Missing"}]}`,
			`{"properties":{"a":{"type":"string"}},"type":"object"}`},
		// The definition still serves the other $refs to it.
		{"the definitions of the variants stay as they were",
			`{"anyOf":[{"$ref":"#/$defs/A"},{"$ref":"#/$defs/B"}],"$defs":{"A":{"type":"object","properties":{"k":{"const":"a"}}},"B":{"type":"object","properties":{"k":{"const":"b"}}}}}`,
			`{"$defs":{"A":{"properties":{"k":{"const":"a"}},"type":"object"},"B":{"properties":{"k":{"const":"b"}},"type":"object"}},"properties":{"k":{"enum":["a","b"]}},"type":"object"}`},
		{"allOf requires what each part requires, and keeps the first of two declarations",
			`{"type":"object","allOf":[{"properties":{"k":{"type":"string","enum":["a"]}},"required":["k"]},{"properties":{"k":{"type":"string","enum":["a","b"]},"n":{"type":"number"}},"required":["n"]}]}`,
			`{"properties":{"k":{"enum":["a"],"type":"string"},"n":{"type":"number"}},"required":["k","n"],"type":"object"}`},
		// A Zod intersection of an object and a discriminated union. The union was
		// only moved up to the top level once, where it is refused again.
		{"a union inside allOf is folded too",
			`{"allOf":[{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]},{"$ref":"#/$defs/U"}],
			  "$defs":{"U":{"anyOf":[
			    {"type":"object","properties":{"kind":{"const":"a"},"x":{"type":"string"}},"required":["kind","x"]},
			    {"type":"object","properties":{"kind":{"const":"b"}},"required":["kind"]}]}}}`,
			`{"$defs":{"U":{"anyOf":[{"properties":{"kind":{"const":"a"},"x":{"type":"string"}},"required":["kind","x"],"type":"object"},` +
				`{"properties":{"kind":{"const":"b"}},"required":["kind"],"type":"object"}]}},` +
				`"properties":{"id":{"type":"string"},"kind":{"enum":["a","b"]},"x":{"type":"string"}},"required":["id","kind"],"type":"object"}`},
		{"two combinators side by side both go",
			`{"type":"object","oneOf":[{"properties":{"a":{"type":"string"}},"required":["a"]}],"allOf":[{"properties":{"b":{"type":"string"}},"required":["b"]}]}`,
			`{"properties":{"a":{"type":"string"},"b":{"type":"string"}},"required":["b","a"],"type":"object"}`},
		{"a variant that refers to itself ends",
			`{"anyOf":[{"$ref":"#/$defs/A"}],"$defs":{"A":{"anyOf":[{"$ref":"#/$defs/A"},{"type":"object","properties":{"v":{"type":"string"}}}]}}}`,
			`{"$defs":{"A":{"anyOf":[{"$ref":"#/$defs/A"},{"properties":{"v":{"type":"string"}},"type":"object"}]}},"properties":{"v":{"type":"string"}},"type":"object"}`},
		{"an object the variants declare with other fields has the fields of all",
			`{"anyOf":[
			  {"type":"object","properties":{"p":{"type":"object","properties":{"k":{"const":"a"},"a":{"type":"string"}},"required":["k","a"]}}},
			  {"type":"object","properties":{"p":{"type":"object","properties":{"k":{"const":"b"},"b":{"type":"string"}},"required":["k","b"]}}}]}`,
			`{"properties":{"p":{"properties":{"a":{"type":"string"},"b":{"type":"string"},"k":{"enum":["a","b"]}},"required":["k"],"type":"object"}},"type":"object"}`},
		// A tenant's MCP server could hold the runtime with one tool otherwise.
		// The API then answers with a clear 400.
		{"what grows without end when inlined passes as it is", doublingRefs(), doublingRefs()},
		{"so does a wide definition used many times", wideRefs(), wideRefs()},
		{"so does a long text used many times", longRefs(), longRefs()},
		// Joining fields beside a union of the first would still bind the second to it.
		{"an object that holds a union itself keeps the first declaration",
			`{"anyOf":[
			  {"type":"object","properties":{"p":{"type":"object","anyOf":[{"required":["a"]}]}}},
			  {"type":"object","properties":{"p":{"type":"object","properties":{"b":{"type":"string"}}}}}]}`,
			`{"properties":{"p":{"anyOf":[{"required":["a"]}],"type":"object"}},"type":"object"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := string(sanitizeAnthropicToolSchema(json.RawMessage(c.in))); got != c.want {
				t.Errorf("got  %.2000s\nwant %.2000s", got, c.want)
			}
		})
	}
}

// Only a combinator at the top level is refused. Everything else passes byte for
// byte: rewriting more would break tools that work.
func TestSanitizeAnthropicToolSchema_AcceptedSchemasAreUntouched(t *testing.T) {
	for name, raw := range map[string]string{
		"plain object":   `{"type":"object","properties":{"x":{"type":"string"}},"required":["x"],"additionalProperties":false}`,
		"a nested union": `{"type":"object","properties":{"payload":{"anyOf":[{"type":"string"},{"type":"number"}]}}}`,
	} {
		if got := sanitizeAnthropicToolSchema(json.RawMessage(raw)); string(got) != raw {
			t.Errorf("%s was changed:\n got: %s\nwant: %s", name, got, raw)
		}
	}
}

func TestSanitizeAnthropicToolSchema_TypeConflictDefense(t *testing.T) {
	// One variant object, one array → the array variant's structural
	// fields must not fold into the object (would be malformed).
	raw := json.RawMessage(`{"anyOf":[
	  {"type":"object","properties":{"a":{"type":"string"}}},
	  {"type":"array","items":{"type":"string"}}
	]}`)
	got := parseSchema(t, sanitizeAnthropicToolSchema(raw))
	if got["type"] != "object" {
		t.Errorf("type = %v, want object (first variant wins)", got["type"])
	}
	if _, hasItems := got["items"]; hasItems {
		t.Error("array variant's `items` must not fold into the object schema")
	}
}

func TestSanitizeAnthropicTools_MapsAndDoesNotMutate(t *testing.T) {
	orig := json.RawMessage(`{"anyOf":[{"type":"object","properties":{"a":{"type":"string"}}}]}`)
	in := []providers.ToolSpec{
		{Name: "plain", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)},
		{Name: "union", InputSchema: orig},
	}
	out := sanitizeAnthropicTools(in)
	if hasTopLevelCombinator(parseSchema(t, out[1].InputSchema)) {
		t.Error("union tool not sanitized")
	}
	// Input ToolSpec's raw schema must be untouched (may be shared with a
	// fallback provider).
	if !reflect.DeepEqual([]byte(in[1].InputSchema), []byte(orig)) {
		t.Error("input InputSchema was mutated")
	}
}

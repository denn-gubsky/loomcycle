package workspacelink

import (
	"encoding/json"
	"strings"
	"testing"
)

// matches compiles schema and reports whether body matches it.
func matches(t *testing.T, schema, body string) bool {
	t.Helper()
	s, err := compileSchema(json.RawMessage(schema), 1)
	if err != nil {
		t.Fatalf("compile %s: %v", schema, err)
	}
	v, err := decodeValue([]byte(body))
	if err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return s.match(v, "$") == nil
}

func TestSchema_EachKeyword(t *testing.T) {
	for _, c := range []struct {
		schema, body string
		want         bool
	}{
		// type
		{`{"type":"string"}`, `"a"`, true},
		{`{"type":"string"}`, `1`, false},
		{`{"type":"number"}`, `1.5`, true},
		{`{"type":"number"}`, `"1"`, false},
		{`{"type":"integer"}`, `3`, true},
		{`{"type":"integer"}`, `3.0`, true},
		{`{"type":"integer"}`, `1e2`, true},
		{`{"type":"integer"}`, `3.5`, false},
		{`{"type":"boolean"}`, `false`, true},
		{`{"type":"boolean"}`, `0`, false},
		{`{"type":"object"}`, `{}`, true},
		{`{"type":"object"}`, `[]`, false},
		{`{"type":"array"}`, `[1,"a"]`, true},
		{`{"type":"array"}`, `{}`, false},
		{`{"type":"null"}`, `null`, true},
		{`{"type":"null"}`, `false`, false},
		{`{}`, `{"anything":[1]}`, true},
		// enum, compared as JSON values
		{`{"enum":["a","b"]}`, `"b"`, true},
		{`{"enum":["a","b"]}`, `"c"`, false},
		{`{"enum":[1,2]}`, `1.0`, true},
		{`{"enum":[1,2]}`, `"1"`, false},
		{`{"enum":[null,true]}`, `null`, true},
		{`{"enum":[{"k":[1,2]}]}`, `{"k":[1,2]}`, true},
		{`{"enum":[{"k":[1,2]}]}`, `{"k":[2,1]}`, false},
		{`{"enum":[{"k":1}]}`, `{"k":1,"j":2}`, false},
		// required: objects only
		{`{"required":["a"]}`, `{"a":null}`, true},
		{`{"required":["a"]}`, `{"b":1}`, false},
		{`{"required":["a"]}`, `"not an object"`, true},
		{`{"required":[]}`, `{}`, true},
		// maxLength: characters, not bytes; strings only
		{`{"maxLength":3}`, `"abc"`, true},
		{`{"maxLength":3}`, `"abcd"`, false},
		{`{"maxLength":3}`, `"ééé"`, true},
		{`{"maxLength":0}`, `""`, true},
		{`{"maxLength":1}`, `12345`, true},
		// properties: checked when present, others allowed
		{`{"properties":{"a":{"type":"string"}}}`, `{"a":"x","b":1}`, true},
		{`{"properties":{"a":{"type":"string"}}}`, `{"a":1}`, false},
		{`{"properties":{"a":{"type":"string"}}}`, `{}`, true},
		{`{"properties":{"a":{"properties":{"b":{"enum":[1]}}}}}`, `{"a":{"b":2}}`, false},
		{`{"properties":{"a":{"properties":{"b":{"enum":[1]}}}}}`, `{"a":{"b":1}}`, true},
	} {
		if got := matches(t, c.schema, c.body); got != c.want {
			t.Errorf("%s against %s: %v, want %v", c.body, c.schema, got, c.want)
		}
	}
}

// Nesting is bounded: properties may go MaxSchemaDepth levels deep and no
// further.
func TestSchema_DepthIsBounded(t *testing.T) {
	nest := func(levels int) string {
		s := `{"type":"string"}`
		for i := 1; i < levels; i++ {
			s = `{"properties":{"p":` + s + `}}`
		}
		return s
	}
	if _, err := compileSchema(json.RawMessage(nest(MaxSchemaDepth)), 1); err != nil {
		t.Errorf("%d levels: %v", MaxSchemaDepth, err)
	}
	if _, err := compileSchema(json.RawMessage(nest(MaxSchemaDepth+1)), 1); err == nil || !strings.Contains(err.Error(), "deeper than") {
		t.Errorf("%d levels: err = %v, want the depth refusal", MaxSchemaDepth+1, err)
	}
}

func TestSchema_RefusesWhatTheSubsetDoesNotTake(t *testing.T) {
	enum65 := `{"enum":[` + strings.TrimSuffix(strings.Repeat("1,", 65), ",") + `]}`
	for _, c := range []struct{ schema, want string }{
		{`[]`, "a JSON object"},
		{`"string"`, "a JSON object"},
		{`null`, "a JSON object"},
		{`{"pattern":"^a"}`, `keyword "pattern" is not taken`},
		{`{"additionalProperties":false}`, `keyword "additionalProperties" is not taken`},
		{`{"items":{"type":"string"}}`, `keyword "items" is not taken`},
		{`{"$ref":"#/x"}`, `keyword "$ref" is not taken`},
		{`{"minLength":1}`, `keyword "minLength" is not taken`},
		{`{"properties":{"a":{"format":"email"}}}`, `properties.a: keyword "format" is not taken`},
		{`{"type":"date"}`, "type:"},
		{`{"type":["string","null"]}`, "type:"},
		{`{"enum":[]}`, "enum:"},
		{`{"enum":"a"}`, "enum:"},
		{enum65, "enum:"},
		{`{"required":"a"}`, "required:"},
		{`{"required":null}`, "required:"},
		{`{"required":["a","a"]}`, `"a" is listed twice`},
		{`{"required":[1]}`, "required:"},
		{`{"maxLength":-1}`, "maxLength:"},
		{`{"maxLength":1.5}`, "maxLength:"},
		{`{"maxLength":"3"}`, "maxLength:"},
		{`{"maxLength":65537}`, "maxLength:"},
		{`{"properties":[]}`, "properties:"},
		{`{"properties":{"a":1}}`, "properties.a: a schema is a JSON object"},
	} {
		if _, err := compileSchema(json.RawMessage(c.schema), 1); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one saying %q", c.schema, err, c.want)
		}
	}
}

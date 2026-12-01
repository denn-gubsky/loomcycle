package workspacelink

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

func boolPtr(b bool) *bool { return &b }

// The RFC's own example, with every unset bound written in at its default.
func TestParseDeclaration_FillsTheDefaults(t *testing.T) {
	got, err := ParseDeclaration(json.RawMessage(`{
		"progress": {"from": "app", "max_messages": 1},
		"done":     {"from": "app", "wake": true},
		"control":  {"from": "agent"}
	}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	def := func(c store.WorkspaceChannel) store.WorkspaceChannel {
		if c.MaxMessages == 0 {
			c.MaxMessages = 256
		}
		c.TTLSeconds, c.MaxPerMinute, c.MaxBytes = 86400, 60, 65536
		return c
	}
	want := store.WorkspaceChannels{
		"progress": def(store.WorkspaceChannel{From: "app", MaxMessages: 1}),
		"done":     def(store.WorkspaceChannel{From: "app", Wake: true}),
		"control":  def(store.WorkspaceChannel{From: "agent"}),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

// Each bound is kept when in range, refused at 0, below and above.
func TestParseDeclaration_HoldsEachBound(t *testing.T) {
	for _, b := range []struct {
		key  string
		most int
		get  func(store.WorkspaceChannel) int
	}{
		{"max_messages", 10000, func(c store.WorkspaceChannel) int { return c.MaxMessages }},
		{"ttl_s", 2592000, func(c store.WorkspaceChannel) int { return c.TTLSeconds }},
		{"max_per_minute", 6000, func(c store.WorkspaceChannel) int { return c.MaxPerMinute }},
		{"max_bytes", 65536, func(c store.WorkspaceChannel) int { return c.MaxBytes }},
	} {
		for _, v := range []int{1, b.most} {
			got, err := ParseDeclaration(json.RawMessage(fmt.Sprintf(`{"c":{"from":"app","%s":%d}}`, b.key, v)), 8)
			if err != nil || b.get(got["c"]) != v {
				t.Errorf("%s: %d: got %+v, %v", b.key, v, got["c"], err)
			}
		}
		for _, v := range []int{0, -1, b.most + 1} {
			_, err := ParseDeclaration(json.RawMessage(fmt.Sprintf(`{"c":{"from":"app","%s":%d}}`, b.key, v)), 8)
			if err == nil || !strings.Contains(err.Error(), "channels.c."+b.key) {
				t.Errorf("%s: %d: err = %v, want a refusal naming it", b.key, v, err)
			}
		}
	}
}

func TestParseDeclaration_RefusesWhatTheContractDoesNotTake(t *testing.T) {
	for _, c := range []struct{ decl, want string }{
		{`[]`, "want an object"},
		{`{"c": "app"}`, "channels.c"},
		{`{"c": {"from": "app", "colour": "red"}}`, `unknown field "colour"`},
		{`{"c": {"from": "app"} , "d": {}}`, `channels.d: from "" is not app or agent`},
		{`{"c": {"from": "runtime"}}`, `from "runtime" is not app or agent`},
		{`{"c": {"from": "agent", "wake": true}}`, "only for a from: app channel"},
		{`{"c": {"from": "agent", "wake": false}}`, "only for a from: app channel"},
		{`{"c": {"from": "agent", "listen": false}}`, "only for a from: app channel"},
		{`{"c": {"from": "app", "wake": true, "listen": false}}`, "wake needs the run to listen"},
		{`{"_runtime": {"from": "app"}}`, "the runtime's own channel"},
		{`{"Progress": {"from": "app"}}`, "not a channel name"},
		{`{"a/b": {"from": "app"}}`, "not a channel name"},
		{`{"@sim": {"from": "app"}}`, "not a channel name"},
		{`{"` + strings.Repeat("a", 33) + `": {"from": "app"}}`, "not a channel name"},
		{`{"c": {"from": "app", "max_bytes": 65537}}`, "max_bytes: 65537 is out of range"},
		{`{"c": {"from": "app", "max_messages": "5"}}`, "channels.c"},
		{`{"c": {"from": "app", "schema": {"type": "string", "pattern": "^a"}}}`, `keyword "pattern" is not taken`},
	} {
		if _, err := ParseDeclaration(json.RawMessage(c.decl), 8); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one saying %q", c.decl, err, c.want)
		}
	}
}

// listen: false is kept on a from: app channel; listen: true is the default
// and stored as unset, so "listened to" has one spelling.
func TestParseDeclaration_KeepsListenFalseOnly(t *testing.T) {
	got, err := ParseDeclaration(json.RawMessage(`{"quiet":{"from":"app","listen":false},"loud":{"from":"app","listen":true}}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got["quiet"].Listen, boolPtr(false)) || got["loud"].Listen != nil {
		t.Errorf("quiet.listen = %v, loud.listen = %v", got["quiet"].Listen, got["loud"].Listen)
	}
}

// The count is bounded by max_channels; _runtime is not counted, and is
// refused for being the runtime's, not for the count.
func TestParseDeclaration_BoundsTheCount(t *testing.T) {
	decl := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf(`"c%d":{"from":"app"}`, i)
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	if got, err := ParseDeclaration(json.RawMessage(decl(8)), 8); err != nil || len(got) != 8 {
		t.Errorf("8 of 8: %d, %v", len(got), err)
	}
	if _, err := ParseDeclaration(json.RawMessage(decl(9)), 8); err == nil || !strings.Contains(err.Error(), "9 declared, at most 8") {
		t.Errorf("9 of 8: err = %v", err)
	}
	if _, err := ParseDeclaration(json.RawMessage(decl(33)), 32); err == nil || !strings.Contains(err.Error(), "at most 32") {
		t.Errorf("33 of 32: err = %v", err)
	}
	withRuntime := strings.TrimSuffix(decl(8), "}") + `,"_runtime":{"from":"app"}}`
	if _, err := ParseDeclaration(json.RawMessage(withRuntime), 8); err == nil || !strings.Contains(err.Error(), "the runtime's own channel") {
		t.Errorf("8 and _runtime of 8: err = %v, want the _runtime refusal", err)
	}
}

// None declared has one answer, nil: absent, null and an empty object.
func TestParseDeclaration_NoneIsNil(t *testing.T) {
	for _, raw := range []string{``, `null`, ` {} `} {
		got, err := ParseDeclaration(json.RawMessage(raw), 8)
		if err != nil || got != nil {
			t.Errorf("%q: %v, %v; want nil, nil", raw, got, err)
		}
	}
}

// A schema is stored compact, and a null one as none.
func TestParseDeclaration_StoresTheSchemaCompact(t *testing.T) {
	got, err := ParseDeclaration(json.RawMessage(`{"a":{"from":"app","schema":{ "type" : "object",
		"required": ["pct"] }},"b":{"from":"agent","schema":null}}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	if string(got["a"].Schema) != `{"type":"object","required":["pct"]}` || got["b"].Schema != nil {
		t.Errorf("a.schema = %s, b.schema = %s", got["a"].Schema, got["b"].Schema)
	}
	big := `{"a":{"from":"app","schema":{"enum":["` + strings.Repeat("x", MaxSchemaBytes) + `"]}}}`
	if _, err := ParseDeclaration(json.RawMessage(big), 8); err == nil || !strings.Contains(err.Error(), "bytes, at most") {
		t.Errorf("an oversized schema: err = %v", err)
	}
}

// The message check: size first (413), then JSON and the schema (422).
func TestValidateMessage_SizeJSONAndSchema(t *testing.T) {
	ch := store.WorkspaceChannel{From: "app", MaxBytes: 32, Schema: json.RawMessage(`{"type":"object","required":["pct"],"properties":{"pct":{"type":"integer"}}}`)}
	for _, c := range []struct {
		body string
		want error
	}{
		{`{"pct":40}`, nil},
		{`{"pct":40,"note":"x"}`, nil},
		{`{"pct":` + strings.Repeat("1", 40) + `}`, ErrTooLarge},
		{`{"pct":`, ErrInvalidMessage},
		{`{"pct":40} {}`, ErrInvalidMessage},
		{`{"note":"x"}`, ErrInvalidMessage},
		{`{"pct":"40"}`, ErrInvalidMessage},
		{`{"pct":4.5}`, ErrInvalidMessage},
		{`[1]`, ErrInvalidMessage},
	} {
		err := ValidateMessage(ch, []byte(c.body))
		if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: err = %v, want %v", c.body, err, c.want)
		}
	}
	// No schema: any JSON within the bound.
	if err := ValidateMessage(store.WorkspaceChannel{From: "app", MaxBytes: 100}, []byte(`"anything"`)); err != nil {
		t.Errorf("no schema: %v", err)
	}
	// An unset bound is the channel limit, never none.
	if err := ValidateMessage(store.WorkspaceChannel{From: "app"}, []byte(`"`+strings.Repeat("x", MaxMessageBytes)+`"`)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("unset max_bytes over the channel limit: err = %v", err)
	}
	// A stored schema that does not compile refuses, never passes.
	if err := ValidateMessage(store.WorkspaceChannel{From: "app", Schema: json.RawMessage(`{"pattern":"x"}`)}, []byte(`"x"`)); !errors.Is(err, ErrInvalidMessage) {
		t.Errorf("an unreadable stored schema: err = %v", err)
	}
}

// What a channel declares is what a message is checked against: a
// declaration round-trips through the store's JSON and still validates.
func TestValidateMessage_AgainstAParsedDeclaration(t *testing.T) {
	decl, err := ParseDeclaration(json.RawMessage(`{"done":{"from":"app","wake":true,"max_bytes":64,"schema":{"type":"object","required":["ok"],"properties":{"ok":{"type":"boolean"}}}}}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(decl)
	if err != nil {
		t.Fatal(err)
	}
	var back store.WorkspaceChannels
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if err := ValidateMessage(back["done"], []byte(`{"ok":true}`)); err != nil {
		t.Errorf("a matching message: %v", err)
	}
	if err := ValidateMessage(back["done"], []byte(`{"ok":"yes"}`)); !errors.Is(err, ErrInvalidMessage) {
		t.Errorf("a mismatched message: %v", err)
	}
}

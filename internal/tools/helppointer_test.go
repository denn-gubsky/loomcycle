package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type pointerStub struct {
	name, desc, schema string
}

func (s *pointerStub) Name() string                 { return s.name }
func (s *pointerStub) Description() string          { return s.desc }
func (s *pointerStub) InputSchema() json.RawMessage { return json.RawMessage(s.schema) }
func (s *pointerStub) Execute(context.Context, json.RawMessage) (Result, error) {
	return Result{}, nil
}

// stubHelp is a Context stand-in: a tool that is also a HelpIndex.
type stubHelp struct {
	pointerStub
	topics   map[string]bool
	examples map[string]string
}

func (s *stubHelp) HasHelpTopic(name string) bool { return s.topics[name] }

func (s *stubHelp) HelpExample(topic string) (string, bool) {
	ex, ok := s.examples[topic]
	return ex, ok
}

type stubScoped struct {
	pointerStub
	fields []ScopeField
}

func (s *stubScoped) ScopeGrants(context.Context) []ScopeField { return s.fields }

func newHelp(topics ...string) *stubHelp {
	m := map[string]bool{}
	for _, t := range topics {
		m[t] = true
	}
	return &stubHelp{pointerStub{name: "Context", desc: "Introspection.", schema: `{"type":"object"}`}, m, map[string]string{}}
}

func specDesc(t *testing.T, d *Dispatcher, order []Tool, name string) string {
	t.Helper()
	for _, s := range d.SpecsFor(context.Background(), order) {
		if s.Name == name {
			return s.Description
		}
	}
	t.Fatalf("no spec for %s", name)
	return ""
}

// A tool with an article tells the model to read it BEFORE its first call, with
// a real operation topic to fetch — the first operation in the tool's own schema
// order that has an article — rather than a placeholder to fill in.
func TestSpecsFor_InstructsReadingTheOperationArticleBeforeTheFirstCall(t *testing.T) {
	path := &pointerStub{name: "Path", desc: "Names things.", schema: `{"type":"object","properties":{"op":{"type":"string","enum":["resolve","ls"]}}}`}
	ctxTool := newHelp("Path", "Path/ls")
	order := []Tool{path, ctxTool}
	got := specDesc(t, NewDispatcher(order), order, "Path")
	want := "Names things.\n\n" + `Before your first call to Path, read the call format for the operation you need: call Context with {"op":"help","topic":"Path/ls"} (put your operation in place of ls). It gives the exact arguments and an example.`
	if got != want {
		t.Errorf("description =\n%s\nwant\n%s", got, want)
	}
}

// A tool with no operations is sent to its tool article.
func TestSpecsFor_ToolWithoutOperationsIsSentToItsArticle(t *testing.T) {
	read := &pointerStub{name: "Read", desc: "Reads a file.", schema: `{"type":"object","properties":{"path":{"type":"string"}}}`}
	ctxTool := newHelp("Read")
	order := []Tool{read, ctxTool}
	got := specDesc(t, NewDispatcher(order), order, "Read")
	if !strings.HasSuffix(got, `Before your first call to Read, read its call format: call Context with {"op":"help","topic":"Read"}. It gives the exact arguments and an example.`) {
		t.Errorf("description = %q", got)
	}
}

// "Before calling Context, call Context" is a loop, not guidance.
func TestSpecsFor_TheHelpToolGetsNoInstructionToCallItself(t *testing.T) {
	ctxTool := newHelp("Context")
	order := []Tool{ctxTool}
	if got := specDesc(t, NewDispatcher(order), order, "Context"); got != "Introspection." {
		t.Errorf("Context description = %q, want it untouched", got)
	}
}

// The instruction is also returned on its own, so a surface that shortens the
// description (the stateful tool list) can keep it.
func TestSpecsFor_ExposesTheInstructionSeparately(t *testing.T) {
	read := &pointerStub{name: "Read", desc: "Reads a file.", schema: `{"type":"object"}`}
	ctxTool := newHelp("Read")
	order := []Tool{read, ctxTool}
	for _, s := range NewDispatcher(order).SpecsFor(context.Background(), order) {
		if s.Name != "Read" {
			continue
		}
		if s.Help == "" || !strings.HasSuffix(s.Description, s.Help) {
			t.Errorf("Help = %q; want the instruction the description ends with (%q)", s.Help, s.Description)
		}
	}
}

// The pointer names a call the run can make, so a run without Context — or one
// whose dispatcher would not dispatch it — gets none. A tool with no article
// gets none either.
func TestSpecsFor_NoPointerWithoutContextOrArticle(t *testing.T) {
	path := &pointerStub{name: "Path", desc: "Names things.", schema: `{"type":"object"}`}
	other := &pointerStub{name: "Other", desc: "Other.", schema: `{"type":"object"}`}
	ctxTool := newHelp("Path")

	if got := specDesc(t, NewDispatcher([]Tool{path}), []Tool{path}, "Path"); got != "Names things." {
		t.Errorf("no Context in the run: description = %q, want it untouched", got)
	}
	// Context listed in the order but not dispatchable: still no pointer.
	if got := specDesc(t, NewDispatcher([]Tool{path}), []Tool{path, ctxTool}, "Path"); got != "Names things." {
		t.Errorf("Context not dispatchable: description = %q, want it untouched", got)
	}
	order := []Tool{other, ctxTool}
	if got := specDesc(t, NewDispatcher(order), order, "Other"); got != "Other." {
		t.Errorf("no article: description = %q, want it untouched", got)
	}
}

// A scoped tool says which scopes this run may use, per field, and points at the
// scopes primer.
func TestSpecsFor_ScopedToolListsThisRunsGrants(t *testing.T) {
	mem := &stubScoped{
		pointerStub: pointerStub{name: "Memory", desc: "Stores things.", schema: `{"type":"object"}`},
		fields: []ScopeField{
			{Grants: []ScopeGrant{{Scope: "agent"}, {Scope: "user", Granted: true}, {Scope: "tenant", Granted: true}}},
			{Applies: "sql_* ops", Grants: []ScopeGrant{{Scope: "agent"}, {Scope: "user"}}},
		},
	}
	ctxTool := newHelp("scopes")
	order := []Tool{mem, ctxTool}
	got := specDesc(t, NewDispatcher(order), order, "Memory")
	want := "Stores things.\n\n" + `Scopes this run may use: user, tenant (not agent); for sql_* ops: none. What scopes mean: {"op":"help","topic":"scopes"}.`
	if got != want {
		t.Errorf("description =\n%s\nwant\n%s", got, want)
	}
}

// The tool array is part of the cached prompt prefix: two builds for the same
// run must be byte-identical.
func TestSpecsFor_IsDeterministic(t *testing.T) {
	path := &pointerStub{name: "Path", desc: "Names things.", schema: `{"type":"object","properties":{"op":{"type":"string","enum":["resolve","ls"]}}}`}
	ctxTool := newHelp("Path", "Path/ls", "Path/resolve")
	order := []Tool{path, ctxTool}
	d := NewDispatcher(order)
	a, _ := json.Marshal(d.SpecsFor(context.Background(), order))
	for i := 0; i < 20; i++ {
		b, _ := json.Marshal(d.SpecsFor(context.Background(), order))
		if string(a) != string(b) {
			t.Fatal("SpecsFor output differs between builds")
		}
	}
}

// failingStub fails every call with the configured result.
type failingStub struct {
	pointerStub
	res Result
}

func (f *failingStub) Execute(context.Context, json.RawMessage) (Result, error) { return f.res, nil }

// A failed call to a documented tool carries a CORRECT call for the operation
// it tried, taken from that operation's article, and the help call for the
// rest. Models recover from what an error says; they did not follow a pointer.
func TestExecute_FailedCallCarriesACorrectCallForTheOperation(t *testing.T) {
	path := &failingStub{pointerStub{name: "Path", schema: `{"type":"object","properties":{"op":{"type":"string","enum":["ls","mv"]},"path":{"type":"string"},"to":{"type":"string"}}}`},
		Result{Text: "move_chunk: missing required field: to", IsError: true}}
	help := newHelp("Path", "Path/mv")
	help.examples["Path/mv"] = `{"op":"mv","path":"/docs/draft","to":"/docs/final"}`
	d := NewDispatcher([]Tool{path, help})

	res := d.Execute(context.Background(), "Path", json.RawMessage(`{"op":"mv","path":"/docs/a"}`))
	// The error text stays the error: the call format is DATA, rendered by each
	// surface in its own shape.
	if res.Text != "move_chunk: missing required field: to" {
		t.Errorf("text = %q, want the tool's own error, untouched", res.Text)
	}
	if res.Error == nil || res.Error.CallFormat == nil {
		t.Fatalf("no call format on the failure: %+v", res.Error)
	}
	cf := res.Error.CallFormat
	if cf.Tool != "Path" || cf.Op != "mv" || string(cf.Example) != `{"op":"mv","path":"/docs/draft","to":"/docs/final"}` ||
		cf.Reference == nil || cf.Reference.Tool != "Context" || string(cf.Reference.Input) != `{"op":"help","topic":"Path/mv"}` ||
		cf.Operations != nil {
		t.Errorf("call format = %+v (reference %+v)", cf, cf.Reference)
	}
	if res.Error.Category != "" {
		t.Errorf("attaching a call format classified the failure as %q; it was unclassified", res.Error.Category)
	}
}

// When the op itself is what is wrong, the call format lists the ops the tool
// has and points at the tool's own article.
func TestExecute_UnknownOperationListsTheValidOnes(t *testing.T) {
	path := &failingStub{pointerStub{name: "Path", schema: `{"type":"object","properties":{"op":{"type":"string","enum":["ls","mv"]}}}`},
		Result{Text: `unknown op "list"`, IsError: true}}
	d := NewDispatcher([]Tool{path, newHelp("Path", "Path/mv")})
	for _, in := range []string{`{"op":"list"}`, `{"path":"/"}`} {
		res := d.Execute(context.Background(), "Path", json.RawMessage(in))
		if res.Error == nil || res.Error.CallFormat == nil {
			t.Fatalf("%s: no call format", in)
		}
		cf := res.Error.CallFormat
		if strings.Join(cf.Operations, ",") != "ls,mv" || cf.Op != "" ||
			cf.Reference == nil || string(cf.Reference.Input) != `{"op":"help","topic":"Path"}` {
			t.Errorf("%s: call format = %+v, want the valid ops and the tool article", in, cf)
		}
	}
}

// A business, permission or transient failure gets no call format: the shape
// was not the problem, and a correct example would read as if it were. A
// validation failure does get one.
func TestExecute_CallFormatOnlyWhereTheShapeMayBeTheCause(t *testing.T) {
	help := newHelp("Path", "Path/mv")
	help.examples["Path/mv"] = `{"op":"mv","path":"/a","to":"/b"}`
	for cat, want := range map[ErrorCategory]bool{
		CategoryValidation: true,
		CategoryBusiness:   false,
		CategoryPermission: false,
		CategoryTransient:  false,
	} {
		tl := &failingStub{pointerStub{name: "Path", schema: `{"type":"object"}`},
			Result{Text: "refused", IsError: true, Error: &ErrorInfo{Category: cat}}}
		res := NewDispatcher([]Tool{tl, help}).Execute(context.Background(), "Path", json.RawMessage(`{"op":"mv"}`))
		if got := res.Error != nil && res.Error.CallFormat != nil; got != want {
			t.Errorf("%s: call format present = %v, want %v", cat, got, want)
		}
		if res.Error == nil || res.Error.Category != cat {
			t.Errorf("%s: the classification changed: %+v", cat, res.Error)
		}
	}
}

// Successes, undocumented tools, dispatchers without Context and retryable
// failures are returned exactly as the tool produced them.
func TestExecute_NoPointerWhereItWouldNotHelp(t *testing.T) {
	fail := Result{Text: "boom", IsError: true}
	cases := []struct {
		name string
		res  Result
		help *pointerHelp
	}{
		{"success", Result{Text: "ok"}, newPointerHelp("Path")},
		{"undocumented tool", fail, newPointerHelp("Other")},
		{"no Context in the run", fail, nil},
		{"retryable failure", Result{Text: "upstream timed out", IsError: true, Error: &ErrorInfo{Category: "transient", Retryable: true}}, newPointerHelp("Path")},
	}
	for _, c := range cases {
		tl := &failingStub{pointerStub{name: "Path", schema: `{"type":"object"}`}, c.res}
		ts := []Tool{tl}
		if c.help != nil {
			ts = append(ts, c.help.stubHelp)
		}
		got := NewDispatcher(ts).Execute(context.Background(), "Path", json.RawMessage(`{"op":"ls"}`))
		if got.Text != c.res.Text {
			t.Errorf("%s: text = %q, want it untouched (%q)", c.name, got.Text, c.res.Text)
		}
		if got.Error != nil && got.Error.CallFormat != nil {
			t.Errorf("%s: carries a call format: %+v", c.name, got.Error.CallFormat)
		}
	}
}

type pointerHelp struct{ stubHelp *stubHelp }

func newPointerHelp(topics ...string) *pointerHelp { return &pointerHelp{newHelp(topics...)} }

// The off-run copy loses only the help call: the example and the valid
// operations are what such a caller can act on. The original is not written
// through, because it is the same value a run renders.
func TestOffRunCallFormat_DropsOnlyTheReference(t *testing.T) {
	in := &CallFormat{
		Tool: "Path", Op: "mv", Example: json.RawMessage(`{"op":"mv"}`), Operations: []string{"ls", "mv"},
		Reference: &CallRef{Tool: "Context", Input: json.RawMessage(`{"op":"help","topic":"Path/mv"}`)},
	}
	out := OffRunCallFormat(in)
	if out.Reference != nil {
		t.Errorf("reference = %+v; want none off-run", out.Reference)
	}
	if out.Tool != "Path" || out.Op != "mv" || string(out.Example) != `{"op":"mv"}` || len(out.Operations) != 2 {
		t.Errorf("off-run format = %+v; want everything but the reference", out)
	}
	if in.Reference == nil || in.Reference.Tool != "Context" {
		t.Errorf("the original was written through: %+v", in.Reference)
	}
	if OffRunCallFormat(nil) != nil {
		t.Error("nil produced a format")
	}
}

// A number enum on another property must not hide the op enum: Surface's
// scale is [1, 2], and decoding every enum as strings emptied its op list.
func TestSchemaEnum_ReadsOpBesideANumberEnum(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{
		"op":    {"type":"string","enum":["open","snapshot"]},
		"scale": {"type":"integer","enum":[1,2]}
	}}`)
	got := SchemaEnum(schema, "op")
	if len(got) != 2 || got[0] != "open" || got[1] != "snapshot" {
		t.Fatalf("SchemaEnum(op) = %v, want [open snapshot]", got)
	}
	if got := SchemaEnum(schema, "scale"); got != nil {
		t.Fatalf("SchemaEnum(scale) = %v, want nil for a number enum", got)
	}
}

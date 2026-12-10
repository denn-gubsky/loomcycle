package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// modalStub is a ModalTool whose op "get" reads and every other op writes. It
// counts its runs, so a test can tell a refusal before dispatch from a call
// the tool itself refused.
type modalStub struct {
	name string
	runs int
}

func (m *modalStub) Name() string                 { return m.name }
func (m *modalStub) Description() string          { return "" }
func (m *modalStub) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (m *modalStub) Execute(context.Context, json.RawMessage) (Result, error) {
	m.runs++
	return Result{Text: "ran"}, nil
}
func (m *modalStub) CallIsRead(in json.RawMessage) (string, bool, error) {
	var c struct {
		Op  string   `json:"op"`
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(in, &c); err != nil {
		return "", false, err
	}
	return c.Op, c.Op == "get", nil
}

func TestDispatcher_ReadModeRefusesAWriteBeforeTheToolRuns(t *testing.T) {
	doc := &modalStub{name: "Doc"}
	d := NewDispatcher([]Tool{doc})
	d.SetToolModes(map[string]string{"Doc": "read"})

	r := d.Execute(context.Background(), "Doc", json.RawMessage(`{"op":"put"}`))
	if !r.IsError || r.Error == nil || r.Error.Category != CategoryPermission {
		t.Fatalf("write in read mode = %+v, want a permission refusal", r)
	}
	for _, want := range []string{"op put", "read mode", "Nothing was changed"} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("refusal %q does not say %q", r.Text, want)
		}
	}
	if doc.runs != 0 {
		t.Fatalf("the tool ran %d times; the write must be refused before dispatch", doc.runs)
	}
	if r := d.Execute(context.Background(), "Doc", json.RawMessage(`{"op":"get"}`)); r.IsError || doc.runs != 1 {
		t.Fatalf("read in read mode = %+v (runs %d), want it to run", r, doc.runs)
	}
}

// A read call whose input does not decode is refused before the tool runs, with
// the decode error and as a validation error: the model sent a malformed call,
// not a write, and must be told what to fix. (A list sent as a JSON string was
// refused as "a call with no recognised op", a permission error.)
func TestDispatcher_ReadModeNamesTheDecodeErrorOfAnUndecodableCall(t *testing.T) {
	doc := &modalStub{name: "Doc"}
	d := NewDispatcher([]Tool{doc})
	d.SetToolModes(map[string]string{"Doc": "read"})

	r := d.Execute(context.Background(), "Doc", json.RawMessage(`{"op":"get","ids":"[\"a\",\"b\"]"}`))
	if !r.IsError || r.Error == nil || r.Error.Category != CategoryValidation {
		t.Fatalf("undecodable call = %+v, want a validation error", r)
	}
	for _, want := range []string{"invalid input JSON", "cannot unmarshal string", "Nothing was run"} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("refusal %q does not say %q", r.Text, want)
		}
	}
	if strings.Contains(r.Text, "no recognised op") || strings.Contains(r.Text, "read mode") {
		t.Errorf("refusal %q blames the mode for a malformed call", r.Text)
	}
	if doc.runs != 0 {
		t.Fatalf("the tool ran %d times; an undecodable call must not run", doc.runs)
	}
}

// A mode on a tool that cannot classify its calls refuses them all: the mode
// was meant to narrow, and running the call whole would widen it back.
func TestDispatcher_ReadModeOnAnUnclassifiableToolRefusesEveryCall(t *testing.T) {
	plain := &stubTool{name: "Plain"}
	d := NewDispatcher([]Tool{plain})
	d.SetToolModes(map[string]string{"Plain": "read"})
	if r := d.Execute(context.Background(), "Plain", json.RawMessage(`{"op":"get"}`)); !r.IsError {
		t.Fatalf("call = %+v, want refused", r)
	}
}

func TestDispatcher_AnUnknownModeRefusesEvenAReadCall(t *testing.T) {
	doc := &modalStub{name: "Doc"}
	d := NewDispatcher([]Tool{doc})
	d.SetToolModes(map[string]string{"Doc": "readonly"})
	if r := d.Execute(context.Background(), "Doc", json.RawMessage(`{"op":"get"}`)); !r.IsError || doc.runs != 0 {
		t.Fatalf("call = %+v (runs %d), want refused before dispatch", r, doc.runs)
	}
}

func TestDispatcher_NoModesHoldsEveryToolWhole(t *testing.T) {
	doc := &modalStub{name: "Doc"}
	d := NewDispatcher([]Tool{doc})
	d.SetToolModes(nil)
	if r := d.Execute(context.Background(), "Doc", json.RawMessage(`{"op":"put"}`)); r.IsError || doc.runs != 1 {
		t.Fatalf("write without modes = %+v (runs %d), want it to run", r, doc.runs)
	}
}

// The dispatcher keeps its own copy: a caller changing its map afterwards does
// not change what the run holds.
func TestDispatcher_SetToolModesKeepsItsOwnCopy(t *testing.T) {
	doc := &modalStub{name: "Doc"}
	d := NewDispatcher([]Tool{doc})
	modes := map[string]string{"Doc": "read"}
	d.SetToolModes(modes)
	delete(modes, "Doc")
	if r := d.Execute(context.Background(), "Doc", json.RawMessage(`{"op":"put"}`)); !r.IsError {
		t.Fatalf("write = %+v, want still refused", r)
	}
}

// A spawned child holds every read mode of its parent on top of its own, so a
// read-mode run cannot write through a child whose definition holds the tool
// whole; a parent with no modes leaves the child's own.
func TestRunPolicy_InheritKeepsTheParentsReadModes(t *testing.T) {
	parent := RunPolicy{ToolModes: map[string]string{"Document": "read"}}
	got := parent.Inherit(ChildGrant{Own: RunPolicy{ToolModes: map[string]string{"Path": "read"}}}).ToolModes
	if got["Document"] != "read" || got["Path"] != "read" || len(got) != 2 {
		t.Fatalf("child modes = %v, want Document and Path read", got)
	}
	if got := parent.Inherit(ChildGrant{}).ToolModes; got["Document"] != "read" {
		t.Fatalf("a child with no modes of its own = %v, want the parent's Document read", got)
	}
	own := map[string]string{"Path": "read"}
	if got := (RunPolicy{}).Inherit(ChildGrant{Own: RunPolicy{ToolModes: own}}).ToolModes; len(got) != 1 || got["Path"] != "read" {
		t.Fatalf("child of a parent with no modes = %v, want its own", got)
	}
}

// deleteStub classifies its calls by delete (tool_modes no_delete): op "drop"
// deletes, every other op does not.
type deleteStub struct {
	name string
	runs int
}

func (m *deleteStub) Name() string                 { return m.name }
func (m *deleteStub) Description() string          { return "" }
func (m *deleteStub) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (m *deleteStub) Execute(context.Context, json.RawMessage) (Result, error) {
	m.runs++
	return Result{Text: "ran"}, nil
}
func (m *deleteStub) CallDeletes(in json.RawMessage) (string, bool, error) {
	var c struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(in, &c); err != nil {
		return "", true, err
	}
	return c.Op, c.Op == "drop", nil
}

// no_delete refuses a call that deletes before the tool runs, names the op,
// and lets every other call — a write included — run.
func TestDispatcher_NoDeleteModeRefusesADeleteBeforeTheToolRuns(t *testing.T) {
	mem := &deleteStub{name: "Mem"}
	d := NewDispatcher([]Tool{mem})
	d.SetToolModes(map[string]string{"Mem": "no_delete"})
	r := d.Execute(context.Background(), "Mem", json.RawMessage(`{"op":"drop"}`))
	if !r.IsError || mem.runs != 0 {
		t.Fatalf("delete = %+v (runs %d), want refused before dispatch", r, mem.runs)
	}
	if !strings.Contains(r.Text, "no_delete") || !strings.Contains(r.Text, "drop") {
		t.Errorf("refusal does not name the mode and the op: %s", r.Text)
	}
	if r := d.Execute(context.Background(), "Mem", json.RawMessage(`{"op":"put"}`)); r.IsError || mem.runs != 1 {
		t.Fatalf("write = %+v (runs %d), want it to run", r, mem.runs)
	}
}

// no_delete on a tool that cannot say which of its calls delete refuses every
// call: an unclassified call is not shown to keep the data.
func TestDispatcher_NoDeleteModeOnAnUnclassifiableToolRefusesEveryCall(t *testing.T) {
	doc := &modalStub{name: "Doc"} // classifies reads, not deletes
	d := NewDispatcher([]Tool{doc})
	d.SetToolModes(map[string]string{"Doc": "no_delete"})
	if r := d.Execute(context.Background(), "Doc", json.RawMessage(`{"op":"get"}`)); !r.IsError || doc.runs != 0 {
		t.Fatalf("call = %+v (runs %d), want refused", r, doc.runs)
	}
}

// A no_delete mode is sticky down the spawn tree like a read mode, and the
// stricter of the parent's and the child's mode wins: read over no_delete.
func TestNarrowToolModes_TheStricterModeWinsAndNoDeleteIsSticky(t *testing.T) {
	for _, tc := range []struct {
		parent, child map[string]string
		want          map[string]string
	}{
		{map[string]string{"Memory": "no_delete"}, nil, map[string]string{"Memory": "no_delete"}},
		{map[string]string{"Document": "no_delete"}, map[string]string{"Document": "read"}, map[string]string{"Document": "read"}},
		{map[string]string{"Document": "read"}, map[string]string{"Document": "no_delete"}, map[string]string{"Document": "read"}},
		{map[string]string{"Document": "no_delete"}, map[string]string{"Path": "read"}, map[string]string{"Document": "no_delete", "Path": "read"}},
	} {
		got := NarrowToolModes(tc.parent, tc.child)
		if len(got) != len(tc.want) {
			t.Errorf("NarrowToolModes(%v, %v) = %v, want %v", tc.parent, tc.child, got, tc.want)
			continue
		}
		for k, v := range tc.want {
			if got[k] != v {
				t.Errorf("NarrowToolModes(%v, %v) = %v, want %v", tc.parent, tc.child, got, tc.want)
			}
		}
	}
}

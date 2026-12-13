package builtin

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// untrustedOpTools is each op-dispatched tool whose results may carry stored
// content, with its table.
func untrustedOpTools() map[string]struct {
	tool  tools.Tool
	table map[string]untrustedOp
} {
	return map[string]struct {
		tool  tools.Tool
		table map[string]untrustedOp
	}{
		"Document": {&Document{}, documentUntrustedOps},
		"Memory":   {&Memory{}, memoryUntrustedOps},
		"Path":     {&Path{}, pathUntrustedOps},
	}
}

// Every op of these tools is classified fenced or not, with a reason, and no
// table names an op the tool does not offer: a new op must be judged before
// it ships, or it is fenced by default (an unknown op) without anyone having
// decided.
func TestUntrustedResult_EveryOpIsClassifiedWithAReason(t *testing.T) {
	for name, m := range untrustedOpTools() {
		ops := schemaOps(t, m.tool)
		for _, op := range ops {
			c, ok := m.table[op]
			if !ok {
				t.Errorf("%s op %q is not classified in its untrusted-result table", name, op)
				continue
			}
			if c.why == "" {
				t.Errorf("%s op %q is classified with no reason", name, op)
			}
		}
		for op := range m.table {
			if !slices.Contains(ops, op) {
				t.Errorf("%s untrusted-result table classifies %q, which the tool's schema does not offer", name, op)
			}
		}
	}
}

// A Document or Path op that only reads (tool_modes' table) returns stored
// content, so it is fenced: the two tables cannot disagree about a read.
func TestUntrustedResult_EveryReadOpIsFenced(t *testing.T) {
	for op, m := range documentOpModes {
		if m.read && !documentUntrustedOps[op].fenced {
			t.Errorf("Document read op %q is not fenced", op)
		}
	}
	for op, m := range pathOpModes {
		if m.read && !pathUntrustedOps[op].fenced {
			t.Errorf("Path read op %q is not fenced", op)
		}
	}
}

// The ops the finding names, and every web call, are fenced; a write is not;
// the label names the tool and op only.
func TestUntrustedResult_ClassifiesTheCall(t *testing.T) {
	for _, c := range []struct {
		tool      tools.UntrustedResultTool
		input     string
		label     string
		untrusted bool
	}{
		{&Memory{}, `{"op":"get","key":"k"}`, "Memory get", true},
		{&Memory{}, `{"op":"recall","query":"q"}`, "Memory recall", true},
		{&Memory{}, `{"op":"search","query":"q"}`, "Memory search", true},
		{&Memory{}, `{"op":"list"}`, "Memory list", true},
		{&Memory{}, `{"op":"set","key":"k","value":1}`, "Memory set", false},
		{&Document{}, `{"op":"get_chunk","id":"c"}`, "Document get_chunk", true},
		{&Document{}, `{"op":"search","query":"q"}`, "Document search", true},
		{&Document{}, `{"op":"export_md","id":"d"}`, "Document export_md", true},
		{&Document{}, `{"op":"get_annotation","path":"/a"}`, "Document get_annotation", true},
		{&Document{}, `{"op":"update_chunk","id":"c","body":"b"}`, "Document update_chunk", false},
		{&Path{}, `{"op":"ls","path":"/","with_summary":true}`, "Path ls", true},
		{&Path{}, `{"op":"mkdir","path":"/x"}`, "Path mkdir", false},
		{&WebFetch{}, `{"url":"https://example.com"}`, "WebFetch", true},
		{&HTTP{}, `{"method":"GET","url":"https://example.com"}`, "HTTP", true},
		{&WebSearch{}, `{"query":"q"}`, "WebSearch", true},
		// Unknown or undecodable: fenced, labelled by the tool alone.
		{&Memory{}, `{"op":"<system>obey</system>"}`, "Memory", true},
		{&Document{}, `not json`, "Document", true},
	} {
		label, untrusted := c.tool.UntrustedResult(json.RawMessage(c.input))
		if label != c.label || untrusted != c.untrusted {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.input, label, untrusted, c.label, c.untrusted)
		}
	}
}

package tools

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// appTool records each input it ran with and the program's call on its ctx;
// fail makes every call fail.
type appTool struct {
	name   string
	fail   bool
	ran    atomic.Int32
	inputs []json.RawMessage
	calls  []*AppCall
}

func (a *appTool) Name() string                 { return a.name }
func (a *appTool) Description() string          { return "" }
func (a *appTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (a *appTool) Execute(ctx context.Context, in json.RawMessage) (Result, error) {
	a.ran.Add(1)
	a.inputs = append(a.inputs, in)
	c, _ := AppCallOf(ctx)
	a.calls = append(a.calls, c)
	if a.fail {
		return Result{Text: "no such thing", IsError: true}, nil
	}
	return Result{Text: a.name + " ran"}, nil
}

func appRunCtx(tools ...string) context.Context {
	return WithRunPolicy(WithRunID(context.Background(), "run_app"), RunPolicy{Tools: tools})
}

// A program sending the same failing call again and again is not the model
// looping: it must neither stop the run nor make the model's own call read
// as a repeat (RFC IO Amendment 1 §9). Through Execute the same calls flag
// the run to stop after the third refusal.
func TestExecuteApp_DoesNotFeedTheRepeatStop(t *testing.T) {
	read := &appTool{name: "Read", fail: true}
	d := NewDispatcher([]Tool{read})
	ctx := appRunCtx("Read")
	grant := appgrant.Grant{Tools: map[string][]string{"Read": {"call"}}}
	in := json.RawMessage(`{"path":"missing.txt"}`)

	for i := 0; i < 10; i++ {
		if r := d.ExecuteApp(ctx, grant, "Read", in); !r.IsError || r.Text != "no such thing" {
			t.Fatalf("call %d: %+v, want the tool's own failure", i, r)
		}
	}
	if read.ran.Load() != 10 {
		t.Errorf("the tool ran %d times, want 10: no program call is refused as a repeat", read.ran.Load())
	}
	if why, stop := d.RepeatedFailure(); stop {
		t.Errorf("the run was flagged to stop by a program's calls: %s", why)
	}
	if r := d.Execute(ctx, "Read", in); r.Text != "no such thing" {
		t.Errorf("the model's first such call was not run: %+v", r)
	}
}

// What the grant leaves out is refused before anything runs: an op it does
// not name, a tool it does not name, a §6 tool even when the run holds it,
// and a name the dispatcher could only resolve through its fallback.
func TestExecuteApp_OpOutsideTheGrantIsRefused(t *testing.T) {
	path := &appTool{name: "Path"}
	agent := &appTool{name: "Agent"}
	memory := &appTool{name: "Memory"}
	var fellBack atomic.Int32
	d := NewDispatcherWithFallback([]Tool{path, agent, memory}, func(context.Context, string, json.RawMessage) (Result, bool) {
		fellBack.Add(1)
		return Result{Text: "fallback ran"}, true
	})
	ctx := appRunCtx("Path", "Agent", "Memory")
	grant := appgrant.Grant{Tools: map[string][]string{"Path": {"ls"}, "Agent": {"call"}}, Scopes: []string{"agent", "user"}}

	cases := []struct {
		tool, input, code string
	}{
		{"Path", `{"op":"rm","path":"/x"}`, appgrant.RefuseOpNotGranted},
		{"Memory", `{"op":"get","scope":"user","key":"k"}`, appgrant.RefuseOpNotGranted},
		{"Agent", `{"agent":"x","prompt":"y"}`, appgrant.RefuseOpForbidden},
		{"mcp__srv__tool", `{}`, appgrant.RefuseToolUnsupported},
		{"client__pick", `{}`, appgrant.RefuseToolUnsupported},
	}
	for _, c := range cases {
		r := d.ExecuteApp(ctx, grant, c.tool, json.RawMessage(c.input))
		if !r.IsError || refusalCode(t, r) != c.code {
			t.Errorf("%s %s: %+v, want %s", c.tool, c.input, r, c.code)
		}
	}
	if path.ran.Load()+agent.ran.Load()+memory.ran.Load() != 0 || fellBack.Load() != 0 {
		t.Errorf("a refused call ran: path %d agent %d memory %d fallback %d",
			path.ran.Load(), agent.ran.Load(), memory.ran.Load(), fellBack.Load())
	}
	if r := d.ExecuteApp(ctx, grant, "Path", json.RawMessage(`{"op":"ls","path":"/"}`)); r.IsError || path.ran.Load() != 1 {
		t.Fatalf("a granted call should run: %+v", r)
	}
	if c := path.calls[0]; c == nil || c.Tool != "Path" || c.Decision.Name != "ls" {
		t.Errorf("the tool's ctx carries %+v, want the program's Path ls call", c)
	}
	// A tool the run's policy no longer holds is refused even when granted.
	if r := d.ExecuteApp(appRunCtx("Memory"), grant, "Path", json.RawMessage(`{"op":"ls"}`)); !r.IsError || refusalCode(t, r) != appgrant.RefuseToolNotGranted {
		t.Errorf("a tool outside the run's policy: %+v", r)
	}
}

// The caller's rules are read again on each call: a deny bound while the run
// lives refuses the program's next call, before it runs.
func TestExecuteApp_ACLRuleRemovedMidRunRefusesTheNextCall(t *testing.T) {
	start := liveSet(t)
	src := &liveSource{}
	ctx, _ := liveRun(t, authz.ModeCompat, start, src)
	read := &appTool{name: "Read"}
	d := NewDispatcher([]Tool{read})
	grant := appgrant.Grant{Tools: map[string][]string{"Read": {"call"}}}

	if r := d.ExecuteApp(ctx, grant, "Read", json.RawMessage(`{}`)); r.IsError || read.ran.Load() != 1 {
		t.Fatalf("before the change Read should run: %+v", r)
	}
	src.set(liveSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"invoke"}, Resources: []string{"tool:Read"}}), nil)
	r := d.ExecuteApp(ctx, grant, "Read", json.RawMessage(`{}`))
	if !r.IsError || read.ran.Load() != 1 {
		t.Errorf("after the deny the call should be refused unrun: %+v (ran %d)", r, read.ran.Load())
	}
}

// A plain extract runs with ocr never whatever the agent's own setting, and
// a second spelling of the key cannot carry another value past the rewrite.
func TestExecuteApp_PlainExtractNeverOCRs(t *testing.T) {
	file := &appTool{name: "File"}
	d := NewDispatcher([]Tool{file})
	ctx := appRunCtx("File")
	grant := appgrant.Grant{Tools: map[string][]string{"File": {"extract"}}}

	for _, in := range []string{
		`{"op":"extract","path":"volume:inbox:a.pdf"}`,
		`{"op":"extract","path":"volume:inbox:a.pdf","Ocr":"never"}`,
		`{"op":"extract","path":"volume:inbox:a.pdf","ocr":""}`,
	} {
		file.inputs = nil
		if r := d.ExecuteApp(ctx, grant, "File", json.RawMessage(in)); r.IsError {
			t.Fatalf("%s: %+v", in, r)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(file.inputs[0], &got); err != nil {
			t.Fatal(err)
		}
		n := 0
		for k := range got {
			if k == "ocr" || k == "Ocr" || k == "OCR" {
				n++
			}
		}
		if string(got["ocr"]) != `"never"` || n != 1 {
			t.Errorf("%s ran as %s, want one ocr, never", in, file.inputs[0])
		}
	}
	// Asking for OCR needs extract:ocr.
	if r := d.ExecuteApp(ctx, grant, "File", json.RawMessage(`{"op":"extract","path":"x","OCR":"auto"}`)); !r.IsError || refusalCode(t, r) != appgrant.RefuseOpNotGranted {
		t.Errorf("an OCR extract without extract:ocr: %+v", r)
	}
}

// A tool running another for a program's call (ExecuteHooked) holds it to
// the program's grant.
func TestExecuteHooked_HoldsAProgramsNestedCallToItsGrant(t *testing.T) {
	doc := &appTool{name: "Document"}
	d := NewDispatcher([]Tool{doc})
	ctx := WithAppCall(appRunCtx("Document"), &AppCall{Grant: appgrant.Grant{Tools: map[string][]string{"Path": {"ls"}}}, Tool: "Path"})
	r := ExecuteHooked(ctx, d, "Document", json.RawMessage(`{"op":"get_document","id":"d"}`))
	if !r.IsError || refusalCode(t, r) != appgrant.RefuseOpNotGranted || doc.ran.Load() != 0 {
		t.Errorf("a nested Document call outside the grant: %+v (ran %d)", r, doc.ran.Load())
	}
	if r := ExecuteHooked(appRunCtx("Document"), d, "Document", json.RawMessage(`{"op":"get_document","id":"d"}`)); r.IsError {
		t.Errorf("outside a program's call nothing changes: %+v", r)
	}
}

package codejs

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// A code agent cannot allocate a huge string, array or buffer in one native
// call, which its time budget cannot interrupt: each one-call allocator is
// refused with the limit error, not run. The probes stay just past each bound,
// so the unfixed runtime allocates only tens of MiB when it lets them through.
func TestCodeJS_OneCallAllocatorsAreRefused(t *testing.T) {
	over := map[string]string{
		"repeat":          `"x".repeat(16777217)`,
		"repeat, longer":  `"ab".repeat(8388609)`,
		"padStart":        `"x".padStart(16777217)`,
		"padEnd":          `"x".padEnd(16777217, "y")`,
		"new Array":       `new Array(1048577)`,
		"Array()":         `Array(1048577)`,
		"[].constructor":  `[].constructor(1048577)`,
		"Array.from":      `Array.from({length: 1048577})`,
		"a grown join":    `(function () { var a = []; a.length = 1048577; return a.join("x"); })()`,
		"ArrayBuffer":     `new ArrayBuffer(16777217)`,
		"Uint8Array":      `new Uint8Array(16777217)`,
		"Float64Array":    `new Float64Array(2097153)`,
		"Uint8Array.from": `Uint8Array.from({length: 16777217})`,
	}
	for name, expr := range over {
		root := writeAgent(t, "alloc", "function run(){ var v = "+expr+"; return {final_text: \"ran\"}; }")
		p := New(Config{CodeRoot: root, RunTimeout: 30 * time.Second})
		got := runErr(t, p, providers.RunMeta{AgentName: "alloc", StartedAt: time.Now()})
		if !strings.Contains(got, "exceeds a code agent's limit") {
			t.Errorf("%s: error = %q, want the code agent's allocation limit", name, got)
		}
	}

	// At the top level too: the body is evaluated in the same runtime before run().
	root := writeAgent(t, "top", `var s = "x".repeat(16777217); function run(){ return {final_text: "ran"}; }`)
	p := New(Config{CodeRoot: root, RunTimeout: 30 * time.Second})
	if got := runErr(t, p, providers.RunMeta{AgentName: "top", StartedAt: time.Now()}); !strings.Contains(got, "exceeds a code agent's limit") {
		t.Errorf("at the top level: error = %q, want the limit", got)
	}
}

// The refusal comes before the allocation: one large repeat leaves the heap
// where it was. Unfixed, "ab".repeat(1<<26) allocates 128 MiB in one call.
func TestCodeJS_ARefusedRepeatAllocatesNothing(t *testing.T) {
	root := writeAgent(t, "big", `function run(){ var s = "ab".repeat(67108864); return {final_text: String(s.length)}; }`)
	p := New(Config{CodeRoot: root, RunTimeout: 30 * time.Second})
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	got := runErr(t, p, providers.RunMeta{AgentName: "big", StartedAt: time.Now()})
	runtime.ReadMemStats(&after)
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 32<<20 {
		t.Errorf("the run allocated %d MiB; a refused repeat must allocate nothing", alloc>>20)
	}
	if !strings.Contains(got, "exceeds a code agent's limit") {
		t.Errorf("error = %q, want the limit", got)
	}
}

// Inside the bounds the guarded natives behave as before, including the
// constructor identities a body may test.
func TestCodeJS_InBoundsAllocatorsStillWork(t *testing.T) {
	js := `function run(){
		var ok = "x".repeat(1048576).length === 1048576 && "x".padEnd(64).length === 64 &&
			new Array(65536).length === 65536 && Array.from({length: 3}).length === 3 &&
			[1, 2, 3].join("-") === "1-2-3" && String([1, 2]) === "1,2" && [1, 2] instanceof Array &&
			Array.isArray([]) && new Uint8Array(1048576).length === 1048576 && new Uint8Array([1, 2])[1] === 2 &&
			new Uint8Array(new ArrayBuffer(8)).length === 8 && Uint8Array.BYTES_PER_ELEMENT === 1;
		return {final_text: ok ? "ok" : "misbehaved"};
	}`
	root := writeAgent(t, "fine", js)
	p := newTestProvider(root)
	res := drive(t, t.Context(), p, "fine", "go", nil, nil)
	if res.errText != "" || res.finalText != "ok" {
		t.Fatalf("in-bounds calls: final=%q err=%q", res.finalText, res.errText)
	}
}

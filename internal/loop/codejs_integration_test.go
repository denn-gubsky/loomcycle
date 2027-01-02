package loop_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers/codejs"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// echoTool is a minimal real tool registered in a real Dispatcher. It records
// each dispatch so the test can prove the JS tool calls flowed through the
// loop's Dispatcher.Execute (NOT a provider-internal dispatcher).
type echoTool struct {
	mu    sync.Mutex
	calls []json.RawMessage
}

func (e *echoTool) Name() string                 { return "mcp__test__echo" }
func (e *echoTool) Description() string          { return "echoes its input" }
func (e *echoTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (e *echoTool) Execute(_ context.Context, raw json.RawMessage) (tools.Result, error) {
	e.mu.Lock()
	e.calls = append(e.calls, raw)
	e.mu.Unlock()
	return tools.Result{Text: `{"echoed": true}`}, nil
}

func (e *echoTool) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls)
}

// writeAgent stores js as the code agent "orch" and returns its code root.
func writeAgent(t *testing.T, js string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "orch"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "orch", "index.js"), []byte(js), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// runCode runs js as a code agent through the real loop, with the trusted
// prompt "go" and a 5s budget unless tweak (may be nil) says otherwise, and
// returns how long the run lived too.
func runCode(t *testing.T, ctx context.Context, js string, tweak func(*codejs.Config, *loop.RunOptions), ts ...tools.Tool) (loop.RunResult, time.Duration, error) {
	t.Helper()
	cfg := codejs.Config{CodeRoot: writeAgent(t, js), RunTimeout: 5 * time.Second}
	opts := loop.RunOptions{
		Model:      "code-js",
		AgentName:  "orch",
		Tools:      ts,
		Dispatcher: tools.NewDispatcher(ts),
		Segments:   userContent(loop.PromptContentBlock{Type: "trusted-text", Text: "go"}),
	}
	if tweak != nil {
		tweak(&cfg, &opts)
	}
	opts.Provider = codejs.New(cfg)
	start := time.Now()
	res, err := loop.Run(ctx, opts)
	return res, time.Since(start), err
}

func userContent(blocks ...loop.PromptContentBlock) []loop.PromptSegment {
	return []loop.PromptSegment{{Role: "user", Content: blocks}}
}

// runScript is runCode for a run that must succeed, with the given user content.
func runScript(t *testing.T, js string, content []loop.PromptContentBlock, ts ...tools.Tool) loop.RunResult {
	t.Helper()
	res, _, err := runCode(t, context.Background(), js, func(_ *codejs.Config, o *loop.RunOptions) {
		o.Segments = userContent(content...)
	}, ts...)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return res
}

// The end-to-end proof: the REAL agent loop (internal/loop) drives the code-js
// provider through two JS tool calls, each dispatched via the loop's own
// Dispatcher.Execute, with the result returned synchronously into the JS. This
// exercises the full loop-driven suspend/resume handshake against the actual
// loop — not the in-package drive harness — closing the load-bearing path.
func TestCodeJS_RealLoop_DispatchesThroughLoop(t *testing.T) {
	echo := &echoTool{}
	res, _, err := runCode(t, context.Background(), `
function run(input) {
  var a = mcp__test__echo({ n: 1, who: input.metadata.user_id });
  var b = mcp__test__echo({ n: 2 });
  return { final_text: "echoed=" + a.echoed + "," + b.echoed };
}`, nil, echo)
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if res.StopReason != "end_turn" || res.FinalText != "echoed=true,true" {
		t.Errorf("result = %q %q, want end_turn with both tool results", res.StopReason, res.FinalText)
	}
	if echo.count() != 2 {
		t.Fatalf("echo tool dispatched %d times via the loop, want 2", echo.count())
	}
}

// echoChild answers at once with its prompt, reporting the outcome a real
// sub-run reports when the caller asked for the object.
func echoChild(ctx context.Context, _, prompt, _ string) (string, error) {
	if out := tools.ChildOutcomeSink(ctx); out != nil {
		out.AgentID, out.RunID, out.Status = "kid", "r_"+prompt, "completed"
	}
	return "child:" + prompt, nil
}

// untrustedChild answers with the untrusted blocks it was given, kind:text.
func untrustedChild(ctx context.Context, _, _, _ string) (string, error) {
	var parts []string
	for _, u := range tools.SpawnUntrusted(ctx) {
		parts = append(parts, u.Kind+":"+u.Text)
	}
	return strings.Join(parts, ","), nil
}

// What a script reads from its input, and what the Agent tool gets from it.
func TestCodeJS_ScriptInputAndAgentOps(t *testing.T) {
	trusted := func(s string) loop.PromptContentBlock {
		return loop.PromptContentBlock{Type: "trusted-text", Text: s}
	}
	untrusted := func(kind, s string) loop.PromptContentBlock {
		return loop.PromptContentBlock{Type: "untrusted-block", Kind: kind, Text: s}
	}
	for _, tc := range []struct {
		name    string
		content []loop.PromptContentBlock
		child   func(ctx context.Context, name, prompt, defID string) (string, error) // default echoChild
		js      string                                                                // the body of run(input)
		want    string
	}{
		{name: "input.untrusted is an array with no untrusted block, so .length needs no guard",
			js:   `return { final_text: Array.isArray(input.untrusted) + ":" + input.untrusted.length };`,
			want: "true:0"},
		{name: "input.trusted_prompt is the prompt when nothing is untrusted",
			content: []loop.PromptContentBlock{trusted("Score it. "), trusted("Then explain.")},
			js:      `return { final_text: String(input.trusted_prompt === input.prompt) + "|" + input.trusted_prompt };`,
			want:    "true|Score it. Then explain."},
		{name: "input.untrusted keeps a valid x- kind only (RFC HO D5)",
			content: []loop.PromptContentBlock{trusted("Route these."), untrusted("x-articles", "a"), untrusted("x-Articles", "b"), untrusted("articles", "c")},
			js:      `return { final_text: input.untrusted.map(function (u) { return u.kind; }).join(",") };`,
			want:    "x-articles,untrusted,untrusted"},

		// RFC HO D4: every Agent op is a method of Agent.
		{name: "Agent.parallel_spawn returns {results} whose rows carry the child's object",
			js: `var r = Agent.parallel_spawn({spawns: [{name: "kid", prompt: "a"}, {name: "kid", prompt: "b"}], result: "object"});
  return { final_text: r.results.map(function (x) { return x.result.status + ":" + x.result.final_text; }).join(",") };`,
			want: "completed:child:a,completed:child:b"},
		{name: "Agent.poll reads a poll-mode batch",
			js: `var b = Agent.parallel_spawn({mode: "poll", spawns: [{name: "kid", prompt: "a"}, {name: "kid", prompt: "b"}]});
  var p = Agent.poll({batch_id: b.batch_id, wait: "all", wait_ms: 30000});
  return { final_text: p.children.map(function (x) { return x.output; }).join(",") };`,
			want: "child:a,child:b"},
		{name: "an op in Agent.spawn's object still wins; without one it is a spawn",
			js: `var r = Agent.spawn({op: "parallel_spawn", spawns: [{name: "kid", prompt: "a"}]});
  var s = Agent.spawn({name: "kid", prompt: "b", result: "object"});
  return { final_text: r.results[0].output + "|" + s.final_text };`,
			want: "child:a|child:b"},

		// A program hands its child text as data through the same call.
		{name: "untrusted reaches the child as written, an array or one string", child: untrustedChild,
			js: `var a = Agent.spawn({name: "kid", prompt: "judge", untrusted: [{text: "a transcript", kind: "user_input"}]});
  var b = Agent.spawn({name: "kid", prompt: "judge", untrusted: "a page"});
  return { final_text: String(a) + "|" + String(b) };`,
			want: "user_input:a transcript|:a page"},
		{name: "an x- kind reaches the child; an invalid one is dropped", child: untrustedChild,
			js: `return { final_text: String(Agent.spawn({name: "kid", prompt: "judge",
    untrusted: [{text: "t", kind: "x-articles"}, {text: "u", kind: "x-` + strings.Repeat("a", 33) + `"}]})) };`,
			want: "x-articles:t,:u"},
		// The recorded argument is the reference, which is the same on every
		// re-execution, so the second spawn — reached only by replaying the
		// first — is matched and not a divergence. The children get the text
		// itself, in the order written, mixed with the script's own entries; a
		// bare string "input" is still five characters of text.
		{name: "untrusted input is forwarded by reference across replay", child: untrustedChild,
			content: []loop.PromptContentBlock{trusted("go"), untrusted("user_input", "evidence <one>"), untrusted("", "evidence two")},
			js: `var a = Agent.spawn({name: "kid", prompt: "judge", untrusted: [{text: "first", kind: "tool_output"}, {ref: "input"}, "last"]});
  var b = Agent.spawn({name: "kid", prompt: "judge", untrusted: "input"});
  var c = Agent.spawn({name: "kid", prompt: "judge", untrusted: [{ref: "input"}]});
  return { final_text: String(a) + "|" + String(b) + "|" + String(c) };`,
			want: "tool_output:first,user_input:evidence <one>,untrusted:evidence two,:last" +
				"|:input|user_input:evidence <one>,untrusted:evidence two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.content == nil {
				tc.content = []loop.PromptContentBlock{trusted("go")}
			}
			if tc.child == nil {
				tc.child = echoChild
			}
			res := runScript(t, "function run(input) {\n  "+tc.js+"\n}", tc.content, &builtin.AgentTool{Run: tc.child})
			if res.FinalText != tc.want {
				t.Errorf("final text = %q\nwant         %q", res.FinalText, tc.want)
			}
		})
	}
}

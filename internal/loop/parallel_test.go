package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// slowTool sleeps for delay ms and reports its start/finish times so
// tests can assert real concurrency from wall-clock data. ms is read
// from input as `{"ms": <int>}`.
type slowTool struct {
	mu       sync.Mutex
	starts   map[string]time.Time
	finishes map[string]time.Time
	maxLive  int // peak concurrent in-flight calls observed
	live     int
}

func newSlowTool() *slowTool {
	return &slowTool{
		starts:   make(map[string]time.Time),
		finishes: make(map[string]time.Time),
	}
}

func (t *slowTool) Name() string                 { return "Slow" }
func (t *slowTool) Description() string          { return "" }
func (t *slowTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }

func (t *slowTool) Execute(ctx context.Context, input json.RawMessage) (tools.Result, error) {
	var args struct {
		ID string `json:"id"`
		MS int    `json:"ms"`
	}
	_ = json.Unmarshal(input, &args)

	t.mu.Lock()
	t.live++
	if t.live > t.maxLive {
		t.maxLive = t.live
	}
	t.starts[args.ID] = time.Now()
	t.mu.Unlock()

	delay := time.Duration(args.MS) * time.Millisecond
	select {
	case <-time.After(delay):
	case <-ctx.Done():
	}

	t.mu.Lock()
	t.finishes[args.ID] = time.Now()
	t.live--
	t.mu.Unlock()

	return tools.Result{Text: "done:" + args.ID}, nil
}

// scriptedProvider drives one assistant turn with N tool_calls, then a
// terminal end_turn turn. Caller controls how many tool_calls are
// emitted and what their inputs are.
type scriptedProvider struct {
	toolCalls []providers.ToolUse
	calls     int
	// requests captures every providers.Request the loop hands to
	// Call(), in order. Used by TestParallelDispatch_PreservesMessageOrdering
	// to inspect the messages array on turn 2 (the one that carries the
	// tool_result content blocks) and assert tool_call ordering survives
	// the parallel dispatch.
	requests []providers.Request
	mu       sync.Mutex
}

func (p *scriptedProvider) ID() string                    { return "scripted" }
func (p *scriptedProvider) Probe(_ context.Context) error { return nil }
func (p *scriptedProvider) ListModels(_ context.Context) ([]string, error) {
	return []string{"scripted-model"}, nil
}
func (p *scriptedProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (p *scriptedProvider) Call(_ context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	turn := p.calls
	p.calls++
	p.requests = append(p.requests, req)
	ch := make(chan providers.Event, len(p.toolCalls)+2)
	if turn == 0 {
		ch <- providers.Event{Type: providers.EventText, Text: "spawning"}
		for _, tu := range p.toolCalls {
			tu := tu
			ch <- providers.Event{Type: providers.EventToolCall, ToolUse: &tu}
		}
		ch <- providers.Event{
			Type:       providers.EventDone,
			StopReason: "tool_use",
			Usage:      &providers.Usage{},
		}
	} else {
		ch <- providers.Event{Type: providers.EventText, Text: "all done"}
		ch <- providers.Event{
			Type:       providers.EventDone,
			StopReason: "end_turn",
			Usage:      &providers.Usage{},
		}
	}
	close(ch)
	return ch, nil
}

func makePending(n int, delayMs int) []providers.ToolUse {
	out := make([]providers.ToolUse, n)
	for i := 0; i < n; i++ {
		out[i] = providers.ToolUse{
			ID:    "call_" + strconv.Itoa(i),
			Name:  "Slow",
			Input: json.RawMessage(fmt.Sprintf(`{"id":"call_%d","ms":%d}`, i, delayMs)),
		}
	}
	return out
}

// runSlow runs one turn of pending Slow calls under the given parallelism and
// returns the tool, the provider and how long the run took.
func runSlow(t *testing.T, ctx context.Context, pending []providers.ToolUse, parallelism int) (*slowTool, *scriptedProvider, time.Duration, error) {
	t.Helper()
	tool := newSlowTool()
	prov := &scriptedProvider{toolCalls: pending}
	start := time.Now()
	_, err := Run(ctx, RunOptions{
		Provider:        prov,
		Model:           "x",
		Tools:           []tools.Tool{tool},
		Dispatcher:      tools.NewDispatcher([]tools.Tool{tool}),
		Segments:        []PromptSegment{{Role: "user", Content: []PromptContentBlock{{Type: "trusted-text", Text: "go"}}}},
		ToolParallelism: parallelism,
	})
	return tool, prov, time.Since(start), err
}

// The calls of one turn run side by side, up to the cap; a cap of one is
// strictly serial, for debugging and for users who want deterministic order.
func TestParallelDispatch_RunsUpToTheCapAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name        string
		parallelism int
		calls, peak int
		took        time.Duration
	}{
		{"all at once under the cap", 8, 3, 3, 100 * time.Millisecond},
		{"no more than the cap", 2, 4, 2, 200 * time.Millisecond},
		{"one at a time", 1, 3, 1, 300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tool, _, took, err := runSlow(t, t.Context(), makePending(tc.calls, 100), tc.parallelism)
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
				if tool.maxLive != tc.peak || took != tc.took {
					t.Errorf("%d calls of 100ms: peak %d in %s, want peak %d in %s", tc.calls, tool.maxLive, took, tc.peak, tc.took)
				}
			})
		})
	}
}

// TestParallelDispatch_PreservesMessageOrdering pins the contract
// that the message handed back to the model lists tool_results in
// tool_call order, even when tools finish out of order. The
// assertion is on the ACTUAL request the loop hands to the provider
// on turn 2 (the one carrying the tool_result content blocks),
// captured by scriptedProvider.requests.
func TestParallelDispatch_PreservesMessageOrdering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Tool 0 medium, tool 1 slowest, tool 2 fastest → completion
		// order [2, 0, 1] differs from tool_call order [0, 1, 2]. The
		// indexed-slot write in executePendingTools must restore the
		// original ordering before the message is appended.
		pending := []providers.ToolUse{
			{ID: "call_0", Name: "Slow", Input: json.RawMessage(`{"id":"call_0","ms":50}`)},
			{ID: "call_1", Name: "Slow", Input: json.RawMessage(`{"id":"call_1","ms":80}`)},
			{ID: "call_2", Name: "Slow", Input: json.RawMessage(`{"id":"call_2","ms":10}`)},
		}
		tool, prov, _, err := runSlow(t, t.Context(), pending, 8)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		// The premise: the calls did end out of order.
		if f := tool.finishes; !f["call_2"].Before(f["call_0"]) || !f["call_0"].Before(f["call_1"]) {
			t.Fatalf("finish times %v, want call_2, call_0, call_1", f)
		}

		// Pull turn 2's request — that's the one carrying the user
		// message with all three tool_result blocks.
		prov.mu.Lock()
		defer prov.mu.Unlock()
		if len(prov.requests) < 2 {
			t.Fatalf("turn 2 not captured (got %d Call invocations)", len(prov.requests))
		}
		turn2 := prov.requests[1]

		// Find the user message containing tool_results and pull their
		// IDs in wire order. We expect three blocks correlated to
		// call_0/call_1/call_2 in that exact order.
		var ids []string
		for _, msg := range turn2.Messages {
			for _, c := range msg.Content {
				if c.Type == "tool_result" {
					ids = append(ids, c.ToolUseID)
				}
			}
		}
		want := []string{"call_0", "call_1", "call_2"}
		if len(ids) != len(want) {
			t.Fatalf("tool_result block count = %d, want %d (got %v)", len(ids), len(want), ids)
		}
		for i, got := range ids {
			if got != want[i] {
				t.Errorf("tool_result[%d] = %q, want %q (full order %v; reorder bug — "+
					"results slice was written in completion order, not tool_call order)",
					i, got, want[i], ids)
			}
		}
	})
}

// A cancelled run tears down all in-flight tool goroutines, not just the next
// one to start. Without ctx-aware semaphore acquisition, goroutines waiting on
// a saturated cap would leak past cancel.
func TestParallelDispatch_ContextCancelPropagates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		// Eight 500ms calls, two at a time, would take 2s.
		if _, _, took, _ := runSlow(t, ctx, makePending(8, 500), 2); took != 50*time.Millisecond {
			t.Errorf("the run ended after %s, want at its cancel after 50ms", took)
		}
	})
}

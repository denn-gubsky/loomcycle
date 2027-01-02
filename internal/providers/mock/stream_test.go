package mock

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

func userTurn(blocks ...providers.ContentBlock) providers.Message {
	return providers.Message{Role: "user", Content: blocks}
}

func callAll(t *testing.T, d *Driver, model string, msgs ...providers.Message) []providers.Event {
	t.Helper()
	ch, err := d.Call(t.Context(), providers.Request{Model: model, Messages: msgs})
	if err != nil {
		t.Fatal(err)
	}
	var out []providers.Event
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

func streamDriver(t *testing.T, tokens, rate string) *Driver {
	t.Helper()
	t.Setenv("LOOMCYCLE_MOCK_LATENCY_MS", "0")
	t.Setenv("LOOMCYCLE_MOCK_LATENCY_JITTER_MS", "0")
	t.Setenv("LOOMCYCLE_MOCK_STREAM_TOKENS", tokens)
	t.Setenv("LOOMCYCLE_MOCK_STREAM_RATE", rate)
	return New()
}

func TestMockStream_NumbersEveryDeltaAndPacesThem(t *testing.T) {
	started := time.Now()
	evs := callAll(t, streamDriver(t, "10", "100"), "mock-chat", userTurn(providers.ContentBlock{Type: "text", Text: "hi"}))
	took := time.Since(started)
	if len(evs) != 11 || evs[10].Type != providers.EventDone || evs[10].Usage.OutputTokens != 10 {
		t.Fatalf("got %d events, last %+v; want 10 deltas and a done with 10 tokens", len(evs), evs[len(evs)-1])
	}
	for i, ev := range evs[:10] {
		if !strings.HasPrefix(ev.Text, fmt.Sprintf("%d:", i)) || !strings.HasSuffix(ev.Text, ";") {
			t.Errorf("delta %d = %q", i, ev.Text)
		}
	}
	// Nine pauses of 10 ms. A lower bound holds on a slow machine too.
	if took < 90*time.Millisecond {
		t.Errorf("10 deltas at 100/s took %s, want at least 90ms", took)
	}
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && took > 2*time.Second {
		t.Errorf("10 deltas at 100/s took %s", took)
	}
}

func TestMockStream_StopsWhenTheCallIsCancelled(t *testing.T) {
	d := streamDriver(t, "1000", "1")
	ctx, cancel := context.WithCancel(t.Context())
	ch, err := d.Call(ctx, providers.Request{Model: "mock-chat"})
	if err != nil {
		t.Fatal(err)
	}
	<-ch
	cancel()
	n := 0
	for ev := range ch {
		if n++; ev.Type == providers.EventDone {
			t.Error("a cancelled answer ended as a finished one")
		}
	}
	if n > 3 {
		t.Errorf("%d events after the cancel", n)
	}
}

// The tool call comes first on every turn of a continued chat, not only on the
// first one.
func TestMockStream_CallsItsToolOnEachTurn(t *testing.T) {
	d := streamDriver(t, "2", "0")
	ask := userTurn(providers.ContentBlock{Type: "text", Text: "go"})
	result := userTurn(providers.ContentBlock{Type: "tool_result", ToolUseID: "a", Text: "ok"})
	for model, tool := range map[string]string{"mock-fanout": "Agent", "mock-docwrite": "Document"} {
		for name, c := range map[string]struct {
			msgs []providers.Message
			tool bool
		}{
			"first turn":            {[]providers.Message{ask}, true},
			"after its tool":        {[]providers.Message{ask, result}, false},
			"second turn":           {[]providers.Message{ask, result, ask}, true},
			"second turn, its tool": {[]providers.Message{ask, result, ask, result}, false},
		} {
			evs := callAll(t, d, model, c.msgs...)
			called := evs[0].ToolUse != nil
			if called != c.tool {
				t.Errorf("%s, %s: called a tool = %v, want %v", model, name, called, c.tool)
			}
			if called && (evs[0].ToolUse.Name != tool || !json.Valid(evs[0].ToolUse.Input)) {
				t.Errorf("%s calls %s %s", model, evs[0].ToolUse.Name, evs[0].ToolUse.Input)
			}
		}
	}
}

// The write must be one the Document tool takes: create_document refuses a
// text, and a refused write left the load test measuring none.
func TestMockStream_WritesADocumentWithItsText(t *testing.T) {
	d := streamDriver(t, "2", "0")
	evs := callAll(t, d, "mock-docwrite", userTurn(providers.ContentBlock{Type: "text", Text: "go"}))
	if evs[0].ToolUse == nil {
		t.Fatal("no tool call")
	}
	var in map[string]string
	if err := json.Unmarshal(evs[0].ToolUse.Input, &in); err != nil {
		t.Fatal(err)
	}
	if in["op"] != "import_md" || in["scope"] != "user" || in["markdown"] == "" || len(in) != 3 {
		t.Errorf("the document write is %v, want import_md with a scope and its markdown", in)
	}
}

package usageest

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

func TestTokens_RoundsUpAtThreeBytesAToken(t *testing.T) {
	for _, c := range []struct {
		bytes int
		want  int64
	}{{0, 0}, {-4, 0}, {1, 1}, {3, 1}, {4, 2}, {300, 100}} {
		if got := Tokens(c.bytes); got != c.want {
			t.Errorf("Tokens(%d) = %d, want %d", c.bytes, got, c.want)
		}
	}
}

func TestCall_AFinishedCallEstimatesNothing(t *testing.T) {
	req := providers.Request{Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hello"}}}}}
	c := Start(&req)
	c.Note(providers.Event{Type: providers.EventText, Text: "answer"})
	c.Note(providers.Event{Type: providers.EventDone, Usage: &providers.Usage{InputTokens: 3}})
	if got := c.Estimate(); got != 0 {
		t.Errorf("Estimate() = %d for a call that reached done, want 0", got)
	}
}

func TestCall_ACutOffCallEstimatesFromItsSizes(t *testing.T) {
	req := providers.Request{Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hello"}}}}}
	c := Start(&req)
	c.Note(providers.Event{Type: providers.EventText, Text: "twelve bytes"})
	c.Note(providers.Event{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{Name: "Read", Input: []byte(`{}`)}})
	want := Tokens(RequestBytes(req)) + Tokens(12+4+2)
	if got := c.Estimate(); got != want {
		t.Errorf("Estimate() = %d, want %d (request size + bytes streamed back)", got, want)
	}
}

func TestCall_APartialReportReplacesTheInputGuess(t *testing.T) {
	req := providers.Request{}
	c := Start(&req)
	if req.OnPartialUsage == nil {
		t.Fatal("Start did not set Request.OnPartialUsage")
	}
	req.OnPartialUsage(providers.Usage{InputTokens: 100, CacheReadTokens: 20, OutputTokens: 9})
	c.Note(providers.Event{Type: providers.EventText, Text: "abc"}) // 1 token, below the driver's 9
	if got := c.Estimate(); got != 129 {
		t.Errorf("Estimate() = %d, want 129 (120 measured input + the larger output count, 9)", got)
	}
}

func TestCall_NilIsANoOp(t *testing.T) {
	var c *Call
	c.Note(providers.Event{Type: providers.EventText, Text: "x"})
	if got := c.Estimate(); got != 0 {
		t.Errorf("nil Estimate() = %d, want 0", got)
	}
}

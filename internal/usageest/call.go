package usageest

import (
	"sync"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// Call follows one model call so that, if it ends before its done event, the
// tokens it spent can be estimated. Start it before the provider is called,
// Note every event read from the stream, and ask Estimate once the stream is
// drained. A nil *Call is a call nobody accounts for: every method is a no-op.
type Call struct {
	// req is kept, not measured, at Start: measuring marshals the whole
	// prompt, and almost every call finishes and never needs it. The loop does
	// not change a request's slices once it is sent.
	req      providers.Request
	outBytes int
	finished bool

	// partial is the usage the driver reported before the call ended
	// (Request.OnPartialUsage). Written from the driver's goroutine.
	mu          sync.Mutex
	partial     providers.Usage
	partialSeen bool
}

// Start begins following the call req is about to make, and sets
// req.OnPartialUsage so a driver that learns usage mid-stream reports it here.
func Start(req *providers.Request) *Call {
	c := &Call{}
	req.OnPartialUsage = c.notePartial
	c.req = *req
	return c
}

func (c *Call) notePartial(u providers.Usage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.partial, c.partialSeen = u, true
}

// Note records one event read from the call's stream.
func (c *Call) Note(ev providers.Event) {
	if c == nil {
		return
	}
	if ev.Type == providers.EventDone {
		c.finished = true
	}
	c.outBytes += EventBytes(ev)
}

// Estimate is the tokens to charge for a call that ended before its done
// event, 0 for one that finished (its done event carries the provider's own
// report). Input is what the driver reported mid-stream when it reported any
// (Anthropic's message_start, Gemini's usageMetadata), else an estimate from
// the request's size; output is the larger of the driver's partial output
// count and an estimate from the bytes streamed back.
func (c *Call) Estimate() int64 {
	if c == nil || c.finished {
		return 0
	}
	c.mu.Lock()
	partial, seen := c.partial, c.partialSeen
	c.mu.Unlock()
	in := int64(0)
	if seen {
		in = int64(partial.InputTokens + partial.CacheCreationTokens + partial.CacheReadTokens)
	}
	if in == 0 {
		in = Tokens(RequestBytes(c.req))
	}
	out := Tokens(c.outBytes)
	if seen && int64(partial.OutputTokens) > out {
		out = int64(partial.OutputTokens)
	}
	return in + out
}

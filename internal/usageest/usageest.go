// Package usageest estimates the tokens of a model call the provider did not
// report on: one that ended before its done event (the caller hung up, the run
// or turn was cancelled, the provider failed mid-stream) or whose report said
// nothing. The LLM gateway and the run loop both count such a call against the
// caller's budget with it, so the two cannot disagree about what a cut-off call
// costs.
//
// The estimate is from sizes, not a tokenizer: the JSON size of the prompt sent
// and the bytes streamed back. It errs high on purpose, because it is only ever
// used to count an unreported call against a budget, where too little is the
// unsafe direction.
package usageest

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// bytesPerToken turns a byte count into a token estimate. Three, not the usual
// four, so the estimate errs high.
const bytesPerToken = 3

// Tokens is the token estimate for n bytes, rounded up.
func Tokens(n int) int64 {
	if n <= 0 {
		return 0
	}
	return int64((n + bytesPerToken - 1) / bytesPerToken)
}

// RequestBytes is the JSON size of the prompt req sends: its system blocks,
// messages and tool specs. Not a token count, but it grows with one.
func RequestBytes(req providers.Request) int {
	b, err := json.Marshal(struct {
		System   []providers.ContentBlock `json:"system"`
		Messages []providers.Message      `json:"messages"`
		Tools    []providers.ToolSpec     `json:"tools"`
	}{req.System, req.Messages, req.Tools})
	if err != nil {
		return 0
	}
	return len(b)
}

// EventBytes is what one streamed event carried back: its text (answer or
// reasoning) and any tool call.
func EventBytes(ev providers.Event) int {
	n := len(ev.Text)
	if ev.ToolUse != nil {
		n += len(ev.ToolUse.Name) + len(ev.ToolUse.Input)
	}
	return n
}

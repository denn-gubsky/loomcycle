// Package conformance plays recorded provider responses through a test server
// into the real drivers, and says what a driver must make of each one: the
// stream contract of RFC JL §2.2.
//
// It is test support, in a package of its own because two modules use it: the
// drivers' own tests here, and the tests in internal/loop that run the same
// responses through both agent loops (this module cannot import the loop).
//
// The successful answers are files under testdata, listed in recordings.json
// with where each came from. The failures are cut from them (body): the bytes
// up to the point of failure are the provider's, only the ending is made.
package conformance

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// Case is one way a response can go.
type Case string

const (
	// Whole answers, each a recording.
	Text         Case = "text"          // a plain answer
	ToolCall     Case = "tool_call"     // the model chose to call a tool
	ForcedTool   Case = "forced_tool"   // the request named the tool to call
	ThinkingTool Case = "thinking_tool" // reasoning, then a tool call
	OutputLimit  Case = "output_limit"  // stopped at max_tokens

	// Failures.
	ErrorFirst     Case = "error_first"      // an error frame and nothing else
	ErrorAfterText Case = "error_after_text" // an error frame after some text
	EOFAfterText   Case = "eof_after_text"   // a clean end before the finish marker
	EOFAfterTool   Case = "eof_after_tool"   // the same, after a complete tool call
	EOFInTool      Case = "eof_in_tool"      // the same, inside a tool call
	Reset          Case = "reset"            // the connection is reset
	Idle           Case = "idle"             // the provider goes silent
)

// Recorded are the cases that are recordings.
func Recorded() []Case { return []Case{Text, ToolCall, ForcedTool, ThinkingTool, OutputLimit} }

// Failures are the cases in which the call did not finish.
func Failures() []Case {
	return []Case{ErrorFirst, ErrorAfterText, EOFAfterText, EOFAfterTool, EOFInTool, Reset, Idle}
}

// Fails reports whether c is a call that did not finish.
func (c Case) Fails() bool { return slices.Contains(Failures(), c) }

// Gap is a case a driver does not handle yet.
type Gap struct {
	// Why says what the driver does instead, and what removes the gap.
	Why string
	// Sometimes: the driver gets it right on some runs, so passing does not
	// prove the gap closed.
	Sometimes bool
}

// Entry is one registered chat driver.
type Entry struct {
	Driver  string
	Dialect Dialect
	Model   string
	// Dirs are the testdata directories its recordings are looked up in, the
	// first that has the case winning.
	Dirs []string
	// ErrorFrame is an error the backend reports inside a 200 stream, and
	// ErrorStatus the HTTP status it stands for.
	ErrorFrame  string
	ErrorStatus int
	// Reasoning: the driver surfaces the reasoning in ThinkingTool.
	Reasoning bool
	Gaps      map[Case]Gap
}

// NoWire are the registered drivers with no provider stream to conform to.
var NoWire = map[string]string{
	"code-js": "runs JavaScript in the process",
	"mock":    "makes its events itself",
}

// Applies reports whether c can happen to e: a dialect that sends a tool call
// in one frame cannot be cut inside one, nor after one that is the last frame.
func (e Entry) Applies(c Case) bool {
	switch c {
	case EOFInTool:
		return e.Dialect.partOfTool != nil
	case EOFAfterTool:
		return e.Dialect.tool != nil || e.Dialect.partOfTool != nil
	}
	return true
}

// tools of the recorded requests.
const (
	// ActionTool is the tool ToolCall and ThinkingTool call.
	ActionTool = "get_weather"
	// StateTool is the tool ForcedTool calls: the one the stateful loop forces,
	// so the recording also drives that loop.
	StateTool = "emit_state"
)

// Request is the request c's recording answers.
func (e Entry) Request(c Case) providers.Request {
	req := providers.Request{Model: e.Model, MaxTokens: 2048}
	say := func(s string) {
		req.Messages = []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: s}}}}
	}
	weather := providers.ToolSpec{Name: ActionTool, Description: "The current weather in a city.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`)}
	switch c {
	case ToolCall:
		say("What is the weather in Paris now? Use the tool.")
		req.Tools = []providers.ToolSpec{weather}
	case ThinkingTool:
		say("Which city is the capital of France? Work it out, then look up the weather there with the tool.")
		req.Tools = []providers.ToolSpec{weather}
		req.Effort = "medium"
		req.MaxTokens = 16384
	case ForcedTool:
		say(`Report that the work is done: patch {"count": 1}, done true, final "finished".`)
		req.Tools = []providers.ToolSpec{{Name: StateTool, Description: "Report the new state.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"patch":{"type":"object"},"done":{"type":"boolean"},"final":{"type":"string"}},"required":["patch","done","final"]}`)}}
		req.ToolChoice = providers.ToolChoice{Mode: providers.ToolChoiceTool, Name: StateTool}
	case OutputLimit:
		say("Count from one to one hundred in words.")
		req.MaxTokens = 24
	default:
		say("Name three colours, one per line.")
	}
	return req
}

// Check says how events, everything one call of e sent, break the contract in
// case c. Nothing means they keep it.
func (e Entry) Check(c Case, events []providers.Event) []string {
	var bad []string
	add := func(format string, args ...any) { bad = append(bad, fmt.Sprintf(format, args...)) }

	var text, thinking string
	var calls []*providers.ToolUse
	var terminal []providers.Event
	for _, ev := range events {
		if len(terminal) > 0 {
			add("%s event after the terminal %s event", ev.Type, terminal[0].Type)
		}
		switch ev.Type {
		case providers.EventText:
			text += ev.Text
		case providers.EventThinking:
			thinking += ev.Text
		case providers.EventToolCall:
			calls = append(calls, ev.ToolUse)
		case providers.EventDone, providers.EventError:
			terminal = append(terminal, ev)
		}
	}
	for _, call := range calls {
		if call.Name == "" || !json.Valid(call.Input) {
			add("incomplete tool call sent: name %q, input %q", call.Name, call.Input)
		}
	}
	if len(terminal) == 0 {
		add("the stream closed without a terminal event")
		return bad
	}
	if c.Fails() {
		if (c == EOFInTool || c == ErrorFirst || c == ErrorAfterText) && len(calls) > 0 {
			add("a tool call was sent from a stream that had not completed one")
		}
		if (c == ErrorAfterText || c == EOFAfterText) && text == "" {
			add("the text that arrived before the failure was dropped")
		}
		return append(bad, e.checkFailure(c, terminal[0])...)
	}
	done := terminal[0]
	if done.Type != providers.EventDone {
		add("ended with %s (%q), want done", done.Type, done.Error)
		return bad
	}
	want := map[Case]string{Text: "end_turn", OutputLimit: "max_tokens"}[c]
	if want == "" {
		want = "tool_use"
		if len(calls) == 0 {
			add("no tool call")
		}
	} else if text == "" && c == Text {
		add("no text")
	}
	if done.StopReason != want {
		add("stop reason %q, want %q", done.StopReason, want)
	}
	if done.Usage == nil || done.Usage.OutputTokens == 0 {
		add("no usage")
	}
	if c == ThinkingTool && e.Reasoning && thinking == "" {
		add("no reasoning")
	}
	return bad
}

// checkFailure checks the terminal event of a call that did not finish.
func (e Entry) checkFailure(c Case, ev providers.Event) []string {
	if ev.Type != providers.EventError {
		return []string{fmt.Sprintf("a call that did not finish ended with %s", ev.Type)}
	}
	var se *providers.StreamError
	if !errors.As(ev.Err, &se) {
		return []string{fmt.Sprintf("the error event %q carries no StreamError", ev.Error)}
	}
	var bad []string
	kind, status := providers.StreamTruncated, 0
	switch c {
	case ErrorFirst, ErrorAfterText:
		kind, status = providers.StreamProviderError, e.ErrorStatus
	case Reset:
		kind = providers.StreamTransport
	case Idle:
		kind = providers.StreamIdle
	}
	if se.Kind != kind || se.Status != status {
		bad = append(bad, fmt.Sprintf("failed as %s, status %d; want %s, status %d", se.Kind, se.Status, kind, status))
	}
	if se.Provider != e.Driver {
		bad = append(bad, fmt.Sprintf("the error names provider %q, want %q", se.Provider, e.Driver))
	}
	if ev.Error == "" || ev.Error != se.Msg {
		bad = append(bad, fmt.Sprintf("event text %q differs from the error's %q", ev.Error, se.Msg))
	}
	return bad
}

package anthropic

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// breakpoint is one cache_control in a built request body: "system[i]" or
// "msg[i][j]", with its ttl ("" for the 5m default).
type breakpoint struct {
	at  string
	ttl string
}

func breakpointsOf(t *testing.T, req providers.Request) []breakpoint {
	t.Helper()
	body, err := buildRequestBody(req)
	if err != nil {
		t.Fatalf("buildRequestBody: %v", err)
	}
	var w struct {
		System []struct {
			CacheControl *struct {
				TTL string `json:"ttl"`
			} `json:"cache_control"`
		} `json:"system"`
		Messages []struct {
			Content []struct {
				CacheControl *struct {
					TTL string `json:"ttl"`
				} `json:"cache_control"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &w); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	var out []breakpoint
	for i, s := range w.System {
		if s.CacheControl != nil {
			out = append(out, breakpoint{fmt.Sprintf("system[%d]", i), s.CacheControl.TTL})
		}
	}
	for i, m := range w.Messages {
		for j, b := range m.Content {
			if b.CacheControl != nil {
				out = append(out, breakpoint{fmt.Sprintf("msg[%d][%d]", i, j), b.CacheControl.TTL})
			}
		}
	}
	return out
}

func at(bs []breakpoint) []string {
	out := make([]string, len(bs))
	for i, b := range bs {
		out[i] = b.at
	}
	return out
}

func text(s string) providers.ContentBlock { return providers.ContentBlock{Type: "text", Text: s} }

func toolUse(id string) providers.ContentBlock {
	return providers.ContentBlock{Type: "tool_use", ToolUseID: id, ToolName: "read_section", ToolInput: json.RawMessage(`{}`)}
}

func toolResult(id string) providers.ContentBlock {
	return providers.ContentBlock{Type: "tool_result", ToolUseID: id, Text: "section " + id}
}

var cachedSystem = []providers.ContentBlock{{Type: "text", Text: "you are an editor", Cacheable: true}}

// toolLoop is the P0 workload's shape (RFC IL §8): a task, then one tool call
// and its result per turn; the result of turn `wide` carries 24 text blocks
// more, 25 positions in all. turns is the number of calls made, so the request
// returned is the turns-th call's.
func toolLoop(turns, wide int) []providers.Message {
	msgs := []providers.Message{{Role: "user", Content: []providers.ContentBlock{text("Revise the document's sections.")}}}
	for turn := 2; turn <= turns; turn++ {
		id := fmt.Sprintf("toolu_%02d", turn)
		msgs = append(msgs, providers.Message{Role: "assistant", Content: []providers.ContentBlock{toolUse(id)}})
		result := []providers.ContentBlock{toolResult(id)}
		if turn == wide {
			for i := 0; i < 24; i++ {
				result = append(result, text(fmt.Sprintf("paragraph %d", i)))
			}
		}
		msgs = append(msgs, providers.Message{Role: "user", Content: result})
	}
	return msgs
}

func conversationOn() providers.PromptCacheOptions {
	return providers.PromptCacheOptions{Conversation: true}
}

func TestPromptCache_ShortConversationBreaksAtSystemAndLastBlock(t *testing.T) {
	got := breakpointsOf(t, providers.Request{
		Model: "claude-sonnet-5-5", System: cachedSystem, Messages: toolLoop(3, 0), PromptCache: conversationOn(),
	})
	want := []breakpoint{{"system[0]", ""}, {"msg[4][0]", ""}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("breakpoints = %v, want %v", got, want)
	}
}

// Without the conversation option the request is the one sent before RFC IL:
// the system prompt alone is cached, and no message carries a breakpoint.
func TestPromptCache_ConversationOffBreaksAtSystemOnly(t *testing.T) {
	msgs := toolLoop(12, 8)
	msgs[3].Content[0].Cacheable = true // a caller's flag is dropped too, as before
	for _, opts := range []providers.PromptCacheOptions{{}, {Conversation: false}} {
		got := breakpointsOf(t, providers.Request{Model: "claude-sonnet-5-5", System: cachedSystem, Messages: msgs, PromptCache: opts})
		if want := []string{"system[0]"}; !reflect.DeepEqual(at(got), want) {
			t.Fatalf("opts %+v: breakpoints = %v, want %v", opts, at(got), want)
		}
	}
}

// The body with the option off is byte for byte the body built before RFC IL
// for the common request: one cacheable system block.
func TestPromptCache_ConversationOffBodyIsUnchanged(t *testing.T) {
	body, err := buildRequestBody(providers.Request{Model: "claude-sonnet-5-5", System: cachedSystem, Messages: toolLoop(2, 0)})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"model":"claude-sonnet-5-5","max_tokens":8192,` +
		`"system":[{"type":"text","text":"you are an editor","cache_control":{"type":"ephemeral"}}],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"Revise the document's sections."}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_02","name":"read_section","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_02","content":"section toolu_02"}]}],` +
		`"stream":true}`
	if string(body) != want {
		t.Fatalf("body =\n%s\nwant\n%s", body, want)
	}
}

// A turn that adds more than 15 positions gets a lookback breakpoint 15
// positions past the previous call's, so this call still reads what the
// previous one wrote (RFC IL §8, arm C: the same place, 13 text blocks in).
func TestPromptCache_WideTurnGetsLookbackBreakpoint(t *testing.T) {
	msgs := toolLoop(8, 8)
	last := len(msgs) - 1
	got := breakpointsOf(t, providers.Request{Model: "claude-sonnet-5-5", System: cachedSystem, Messages: msgs, PromptCache: conversationOn()})
	// Positions after the previous breakpoint (the end of msgs[last-2]): the
	// tool_use (+1), the tool_result (+2), then text block k at +(k+1).
	want := []string{"system[0]", fmt.Sprintf("msg[%d][13]", last), fmt.Sprintf("msg[%d][24]", last)}
	if !reflect.DeepEqual(at(got), want) {
		t.Fatalf("breakpoints = %v, want %v", at(got), want)
	}

	// The next call adds two positions: no lookback, the conversation
	// breakpoint's own reaches the wide turn's end.
	got = breakpointsOf(t, providers.Request{Model: "claude-sonnet-5-5", System: cachedSystem, Messages: toolLoop(9, 8), PromptCache: conversationOn()})
	if want := []string{"system[0]", "msg[16][0]"}; !reflect.DeepEqual(at(got), want) {
		t.Fatalf("next call breakpoints = %v, want %v", at(got), want)
	}
}

// A run of tool_use blocks, or of tool_result blocks, is one position: twenty
// parallel calls and their results add two, which needs no lookback.
func TestPromptCache_ToolRunsCountAsOnePosition(t *testing.T) {
	msgs := []providers.Message{{Role: "user", Content: []providers.ContentBlock{text("go")}}}
	var uses, results []providers.ContentBlock
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("toolu_%02d", i)
		uses = append(uses, toolUse(id))
		results = append(results, toolResult(id))
	}
	msgs = append(msgs, providers.Message{Role: "assistant", Content: uses}, providers.Message{Role: "user", Content: results})
	got := breakpointsOf(t, providers.Request{Model: "claude-sonnet-5-5", System: cachedSystem, Messages: msgs, PromptCache: conversationOn()})
	if want := []string{"system[0]", "msg[2][19]"}; !reflect.DeepEqual(at(got), want) {
		t.Fatalf("breakpoints = %v, want %v", at(got), want)
	}

	// Eighteen text blocks after the results: 1 + 1 + 18 = 20 positions, so
	// the lookback lands on the 13th text block (position 15).
	for i := 0; i < 18; i++ {
		msgs[2].Content = append(msgs[2].Content, text(fmt.Sprintf("note %d", i)))
	}
	got = breakpointsOf(t, providers.Request{Model: "claude-sonnet-5-5", System: cachedSystem, Messages: msgs, PromptCache: conversationOn()})
	if want := []string{"system[0]", "msg[2][32]", "msg[2][37]"}; !reflect.DeepEqual(at(got), want) {
		t.Fatalf("breakpoints with notes = %v, want %v", at(got), want)
	}
}

// A first call (no assistant turn yet) counts from the start of the messages:
// a resumed run's replayed history, or one long prompt.
func TestPromptCache_FirstCallCountsFromTheStart(t *testing.T) {
	var blocks []providers.ContentBlock
	for i := 0; i < 20; i++ {
		blocks = append(blocks, text(fmt.Sprintf("part %d", i)))
	}
	got := breakpointsOf(t, providers.Request{
		Model: "claude-sonnet-5-5", System: cachedSystem,
		Messages: []providers.Message{{Role: "user", Content: blocks}}, PromptCache: conversationOn(),
	})
	if want := []string{"system[0]", "msg[0][14]", "msg[0][19]"}; !reflect.DeepEqual(at(got), want) {
		t.Fatalf("breakpoints = %v, want %v", at(got), want)
	}
}

// The API takes four breakpoints. A caller's cacheable flags fill the slots the
// driver's own leave, latest first, and the rest are dropped.
func TestPromptCache_CallerFlagsFillFreeSlotsUpToFour(t *testing.T) {
	msgs := toolLoop(8, 8)
	for _, i := range []int{0, 2, 4, 6, 8} {
		msgs[i].Content[0].Cacheable = true
	}
	got := breakpointsOf(t, providers.Request{Model: "claude-sonnet-5-5", System: cachedSystem, Messages: msgs, PromptCache: conversationOn()})
	if len(got) != 4 {
		t.Fatalf("got %d breakpoints %v, want 4", len(got), at(got))
	}
	// system, the latest caller flag (msgs[8][0]), the lookback, the end.
	if want := []string{"system[0]", "msg[8][0]", "msg[14][13]", "msg[14][24]"}; !reflect.DeepEqual(at(got), want) {
		t.Fatalf("breakpoints = %v, want %v", at(got), want)
	}

	// With no lookback needed, two caller flags fit.
	msgs = toolLoop(6, 0)
	for _, i := range []int{0, 2, 4} {
		msgs[i].Content[0].Cacheable = true
	}
	got = breakpointsOf(t, providers.Request{Model: "claude-sonnet-5-5", System: cachedSystem, Messages: msgs, PromptCache: conversationOn()})
	if want := []string{"system[0]", "msg[2][0]", "msg[4][0]", "msg[10][0]"}; !reflect.DeepEqual(at(got), want) {
		t.Fatalf("breakpoints = %v, want %v", at(got), want)
	}
}

// One breakpoint covers the whole system group: the last cacheable block. A
// non-cacheable block after it (an injected note) stays out of the cache.
func TestPromptCache_SystemGroupGetsOneBreakpointOnItsLastCacheableBlock(t *testing.T) {
	system := []providers.ContentBlock{
		{Type: "text", Text: "You are Claude Code, Anthropic's official CLI for Claude.", Cacheable: true},
		{Type: "text", Text: "you are an editor", Cacheable: true},
		{Type: "text", Text: "today's note"},
	}
	got := breakpointsOf(t, providers.Request{Model: "claude-sonnet-5-5", System: system, Messages: toolLoop(1, 0)})
	if want := []string{"system[1]"}; !reflect.DeepEqual(at(got), want) {
		t.Fatalf("breakpoints = %v, want %v", at(got), want)
	}
}

func TestPromptCache_OneHourTTLOnEveryBreakpoint(t *testing.T) {
	got := breakpointsOf(t, providers.Request{
		Model: "claude-sonnet-5-5", System: cachedSystem, Messages: toolLoop(8, 8),
		PromptCache: providers.PromptCacheOptions{Conversation: true, TTL: "1h"},
	})
	if len(got) != 3 {
		t.Fatalf("breakpoints = %v, want 3", got)
	}
	for _, b := range got {
		if b.ttl != "1h" {
			t.Errorf("%s ttl = %q, want 1h", b.at, b.ttl)
		}
	}
	// With the conversation off, the system breakpoint is 1h too.
	got = breakpointsOf(t, providers.Request{
		Model: "claude-sonnet-5-5", System: cachedSystem, Messages: toolLoop(2, 0),
		PromptCache: providers.PromptCacheOptions{TTL: "1h"},
	})
	if want := []breakpoint{{"system[0]", "1h"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("breakpoints = %v, want %v", got, want)
	}
}

// A position that cannot carry a breakpoint (a thinking or redacted_thinking
// block, an empty text block) is stepped back from, for the lookback and for
// the end alike. The loop always sends thinking first in its assistant turn,
// so the request is built by hand to put one exactly where each mark lands.
func TestPromptCache_UnmarkablePositionsAreSteppedBackFrom(t *testing.T) {
	texts := func(n int) []wireContentBlock {
		var out []wireContentBlock
		for i := 0; i < n; i++ {
			out = append(out, wireContentBlock{Type: "text", Text: fmt.Sprintf("t%d", i)})
		}
		return out
	}
	for _, kind := range []string{"thinking", "redacted_thinking"} {
		// Previous breakpoint: the end of msgs[0] (position 0). The latest
		// assistant turn holds 14 text blocks (positions 1..14), then the
		// unmarkable block at position 15, the lookback's target; the last
		// message adds 5 more and ends on an empty text block.
		assistant := append(texts(14), wireContentBlock{Type: kind, Thinking: "x", Signature: "s"}, wireContentBlock{Type: "text", Text: "after"})
		last := append(texts(4), wireContentBlock{Type: "text"})
		w := wireRequest{
			System: []wireSystemBlock{{Type: "text", Text: "sys"}},
			Messages: []wireMessage{
				{Role: "user", Content: texts(1)},
				{Role: "assistant", Content: assistant},
				{Role: "user", Content: last},
			},
		}
		placeBreakpoints(&w, []bool{true}, providers.PromptCacheOptions{Conversation: true})

		var got []string
		for i, m := range w.Messages {
			for j, b := range m.Content {
				if b.CacheControl != nil {
					got = append(got, fmt.Sprintf("msg[%d][%d]", i, j))
				}
			}
		}
		// The lookback steps back from msg[1][14] to msg[1][13]; the end steps
		// back from the empty msg[2][4] to msg[2][3].
		if want := []string{"msg[1][13]", "msg[2][3]"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: breakpoints = %v, want %v", kind, got, want)
		}
	}
}

// suggestionRequest is a suggestion call's messages (RFC IS §4.3): the next
// turn's conversation, ending on the assistant's reply, with one instruction
// appended as a user turn.
func suggestionRequest() []providers.Message {
	return []providers.Message{
		{Role: "user", Content: []providers.ContentBlock{text("Plan the migration.")}},
		{Role: "assistant", Content: []providers.ContentBlock{text("Here is a plan.")}},
		{Role: "user", Content: []providers.ContentBlock{text("[Suggestion request — not from the user] ...")}},
	}
}

// With UncachedTail the conversation breakpoint is on the assistant's reply,
// so the call writes the prefix the next turn reads and not the instruction.
func TestPromptCache_UncachedTailBreaksOnTheMessageBeforeTheLast(t *testing.T) {
	opts := providers.PromptCacheOptions{Conversation: true, UncachedTail: true}
	got := breakpointsOf(t, providers.Request{Model: "claude-sonnet-5-5", System: cachedSystem, Messages: suggestionRequest(), PromptCache: opts})
	if want := []string{"system[0]", "msg[1][0]"}; !reflect.DeepEqual(at(got), want) {
		t.Fatalf("breakpoints = %v, want %v", at(got), want)
	}
}

// Unset, the breakpoint stays on the last block, as before RFC IS.
func TestPromptCache_UncachedTailUnsetBreaksOnTheLastBlock(t *testing.T) {
	got := breakpointsOf(t, providers.Request{Model: "claude-sonnet-5-5", System: cachedSystem, Messages: suggestionRequest(), PromptCache: conversationOn()})
	if want := []string{"system[0]", "msg[2][0]"}; !reflect.DeepEqual(at(got), want) {
		t.Fatalf("breakpoints = %v, want %v", at(got), want)
	}
}

// A reply that is a thinking block alone cannot carry a breakpoint: the
// hint steps back to the turn before it, never onto the instruction.
func TestPromptCache_UncachedTailStepsBackFromAnUnmarkableReply(t *testing.T) {
	w := wireRequest{
		System: []wireSystemBlock{{Type: "text", Text: "sys"}},
		Messages: []wireMessage{
			{Role: "user", Content: []wireContentBlock{{Type: "text", Text: "task"}}},
			{Role: "assistant", Content: []wireContentBlock{{Type: "thinking", Thinking: "x", Signature: "s"}}},
			{Role: "user", Content: []wireContentBlock{{Type: "text", Text: "instruction"}}},
		},
	}
	placeBreakpoints(&w, []bool{true}, providers.PromptCacheOptions{Conversation: true, UncachedTail: true})
	if w.Messages[0].Content[0].CacheControl == nil {
		t.Error("the task carries no breakpoint, want the conversation breakpoint stepped back onto it")
	}
	if w.Messages[2].Content[0].CacheControl != nil {
		t.Error("the appended instruction carries a breakpoint, want it left out of the cached prefix")
	}
}

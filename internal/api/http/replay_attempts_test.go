package http

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func userRow(text string) store.Event {
	return mkEvent("user_input", []loop.PromptSegment{
		{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: text}}},
	})
}

func evRow(ev providers.Event) store.Event { return mkEvent(string(ev.Type), ev) }

func toolCallRow(id string) store.Event {
	return evRow(providers.Event{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: "Read", Input: []byte(`{}`)}})
}

// TestReplayTranscript_AVoidedAttemptIsLeftOut: the live run kept nothing of a
// call that broke and was sent again. The rebuild merged its text and its tool
// calls into the next attempt's turn.
func TestReplayTranscript_AVoidedAttemptIsLeftOut(t *testing.T) {
	msgs := replayTranscript([]store.Event{
		userRow("go"),
		evRow(providers.Event{Type: providers.EventText, Text: "I will re"}),
		toolCallRow("cut"),
		evRow(providers.Event{Type: providers.EventRetry, Retry: &providers.RetryInfo{Provider: "p", Attempt: 1, DiscardsAttempt: true}}),
		evRow(providers.Event{Type: providers.EventText, Text: "I will read it."}),
		toolCallRow("whole"),
		evRow(providers.Event{Type: providers.EventUsage, Usage: &providers.Usage{InputTokens: 1}}),
		evRow(providers.Event{Type: providers.EventToolResult, ToolUse: &providers.ToolUse{ID: "whole", Name: "Read"}, Text: "x"}),
	})
	if len(msgs) != 3 {
		t.Fatalf("got %d messages, want prompt, turn and result: %+v", len(msgs), msgs)
	}
	turn := msgs[1].Content
	if len(turn) != 2 || turn[0].Text != "I will read it." || turn[1].ToolUseID != "whole" {
		t.Errorf("turn = %+v, want only the second attempt's text and call", turn)
	}
}

// TestReplayTranscript_AFailedCallLeavesNoOpenToolCall: a run that failed while
// its model streamed keeps the text it had shown, but a tool call it streamed
// never ran. Without a result it made every later message of the session a 400.
func TestReplayTranscript_AFailedCallLeavesNoOpenToolCall(t *testing.T) {
	msgs := replayTranscript([]store.Event{
		userRow("go"),
		evRow(providers.Event{Type: providers.EventText, Text: "I will re"}),
		toolCallRow("cut"),
		evRow(providers.Event{Type: providers.EventError, Error: "stream read: connection reset"}),
		userRow("again"),
	})
	if len(msgs) != 3 {
		t.Fatalf("got %d messages, want 3: %+v", len(msgs), msgs)
	}
	if c := msgs[1].Content; len(c) != 1 || c[0].Text != "I will re" {
		t.Errorf("failed turn = %+v, want its text and no tool call", c)
	}
}

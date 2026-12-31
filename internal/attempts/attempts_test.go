package attempts

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func text(s string) providers.Event { return providers.Event{Type: providers.EventText, Text: s} }

func retry(discards bool) providers.Event {
	return providers.Event{Type: providers.EventRetry, Retry: &providers.RetryInfo{Provider: "p", Attempt: 1, DiscardsAttempt: discards}}
}

func fallback() providers.Event {
	return providers.Event{Type: providers.EventProviderFallback, Fallback: &providers.FallbackInfo{DiscardsAttempt: true}}
}

func call(id string) providers.Event {
	return providers.Event{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: "Read"}}
}

func typed(t providers.EventType) providers.Event { return providers.Event{Type: t} }

func rows(t *testing.T, runID string, evs ...providers.Event) []store.Event {
	t.Helper()
	var out []store.Event
	for _, ev := range evs {
		p, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, store.Event{RunID: runID, Type: string(ev.Type), Payload: p})
	}
	return out
}

func keptText(t *testing.T, evs []store.Event) string {
	t.Helper()
	var b strings.Builder
	for _, ev := range Kept(evs) {
		var pe providers.Event
		if err := json.Unmarshal(ev.Payload, &pe); err != nil {
			t.Fatal(err)
		}
		if pe.Type == providers.EventText {
			b.WriteString(pe.Text)
		}
	}
	return b.String()
}

// TestVoidedAttempts_AreLeftOut: the live collector and the stored rows agree
// on what the model answered.
func TestVoidedAttempts_AreLeftOut(t *testing.T) {
	for name, tc := range map[string]struct {
		evs  []providers.Event
		want string
	}{
		"a cut attempt":            {[]providers.Event{text("par"), text("tial"), retry(true), text("whole")}, "whole"},
		"each of two":              {[]providers.Event{text("a"), retry(true), text("b"), fallback(), text("whole")}, "whole"},
		"only the turn it cut":     {[]providers.Event{text("one "), typed(providers.EventUsage), text("tw"), retry(true), text("two")}, "one two"},
		"a turn with no usage":     {[]providers.Event{text("one "), call("a"), typed(providers.EventToolResult), text("tw"), retry(true), text("two")}, "one two"},
		"an event during a stream": {[]providers.Event{text("par"), typed(providers.EventLimit), text("tial"), retry(true), text("whole")}, "whole"},
		"a refused call":           {[]providers.Event{text("one "), typed(providers.EventUsage), retry(false), text("two")}, "one two"},
		"a refusal after a cut":    {[]providers.Event{text("one "), typed(providers.EventUsage), text("x"), retry(true), retry(false), fallback(), text("two")}, "one two"},
	} {
		t.Run(name, func(t *testing.T) {
			var live Text
			for _, ev := range tc.evs {
				live.Observe(ev)
			}
			if live.String() != tc.want {
				t.Errorf("live = %q, want %q", live.String(), tc.want)
			}
			if got := keptText(t, rows(t, "r", tc.evs...)); got != tc.want {
				t.Errorf("stored = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestKept_TouchesOnlyTheRunThatRetried: a session's rows are of several runs.
func TestKept_TouchesOnlyTheRunThatRetried(t *testing.T) {
	evs := rows(t, "a", text("A"))
	evs = append(evs, rows(t, "b", text("b"), retry(true), text("B"))...)
	if got := keptText(t, evs); got != "AB" {
		t.Errorf("kept %q, want AB", got)
	}
}

func TestKept_DropsThinkingAndToolCalls(t *testing.T) {
	evs := rows(t, "r", providers.Event{Type: providers.EventThinking, Text: "hm"}, call("a"), retry(true), call("b"))
	kept := Kept(evs)
	if len(kept) != 2 || !strings.Contains(string(kept[1].Payload), `"b"`) {
		t.Errorf("kept %d rows, want the retry and the second call", len(kept))
	}
}

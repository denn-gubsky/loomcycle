// Package attempts tells what the model answered from what it streamed.
//
// A model call that breaks while it streams is asked again, and what it had
// streamed by then is already on the wire and in the transcript. The event that
// announces the next try voids it (providers.Event.DiscardsAttempt). Whoever
// reads a run's text back has to leave the voided part out, or it reads the
// answer's start twice; this package is the one place that knows which part
// that is (RFC JL §3.1).
package attempts

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// streamed reports whether t is part of a model's answer as it streams.
func streamed(t providers.EventType) bool {
	return t == providers.EventText || t == providers.EventThinking || t == providers.EventToolCall
}

// settles reports whether an event of type t comes only once the model calls
// before it are over, so a later discard cannot reach past it. An accepted turn
// is followed by its usage, and one a provider reported none for by its tool
// results or by whatever the run does next. An event that can arrive while a
// model streams (a limit, a channel delivery) settles nothing.
func settles(t providers.EventType) bool {
	switch t {
	case "user_input", providers.EventUsage, providers.EventTurnReasoning, providers.EventToolResult, providers.EventDone, providers.EventError,
		providers.EventRetry, providers.EventProviderFallback, providers.EventTurnCancelled, providers.EventSteer,
		providers.EventAwaitingInput, providers.EventAwaitingReview, providers.EventAwaitingChildren,
		providers.EventChildrenNote, providers.EventHookDecision, providers.EventContextCompaction, providers.EventContextRecap:
		return true
	}
	return false
}

// EndsThinking reports whether an event of type t means the thinking before it
// is complete. An event that can arrive while a model thinks does not.
func EndsThinking(t providers.EventType) bool {
	return t != providers.EventThinking && (streamed(t) || settles(t))
}

// Text collects the text a run's model answered with, from its events in
// order. The zero value is ready to use.
type Text struct {
	b       strings.Builder
	settled int // the length before the current model call's text
}

// Observe folds one event in.
func (t *Text) Observe(ev providers.Event) {
	switch {
	case ev.Type == providers.EventText:
		t.b.WriteString(ev.Text)
	case ev.DiscardsAttempt():
		kept := t.b.String()[:t.settled]
		t.b.Reset()
		t.b.WriteString(kept)
	case settles(ev.Type):
		t.settled = t.b.Len()
	}
}

// Reset forgets everything collected.
func (t *Text) Reset() { *t = Text{} }

// String is the text so far.
func (t *Text) String() string { return t.b.String() }

// Kept returns a transcript's rows without those of a voided attempt: its
// text, thinking and tool calls. The rows may be of several runs. It returns
// events itself when nothing was voided, and never changes it.
func Kept(events []store.Event) []store.Event {
	var drop map[int]bool
	for i, ev := range events {
		if !discards(ev) {
			continue
		}
		for j := i - 1; j >= 0; j-- {
			prev := events[j]
			if prev.RunID != ev.RunID {
				continue
			}
			typ := providers.EventType(prev.Type)
			if settles(typ) {
				break
			}
			if streamed(typ) {
				if drop == nil {
					drop = map[int]bool{}
				}
				drop[j] = true
			}
		}
	}
	if drop == nil {
		return events
	}
	out := make([]store.Event, 0, len(events)-len(drop))
	for i, ev := range events {
		if !drop[i] {
			out = append(out, ev)
		}
	}
	return out
}

func discards(ev store.Event) bool {
	switch providers.EventType(ev.Type) {
	case providers.EventRetry, providers.EventProviderFallback:
	default:
		return false
	}
	if !bytes.Contains(ev.Payload, []byte(`"discards_attempt"`)) {
		return false
	}
	var pe providers.Event
	return json.Unmarshal(ev.Payload, &pe) == nil && pe.DiscardsAttempt()
}

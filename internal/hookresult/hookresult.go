// Package hookresult builds the `result` an on_complete channel.publish hook
// with include_result adds to its message (RFC HR §3.4.1, D17): the run's
// final output, so a scheduled or webhook-started agent feeds every consumer
// of the channel without calling the Channel tool itself.
//
// The scheduler and the webhook receiver each dispatch their own hooks (they
// mirror one another rather than share a dispatcher); this package is the one
// place both read the answer and shape it, so the two cannot drift.
package hookresult

import (
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// MaxBytes bounds the output a message carries. Past it the text is cut, at a
// UTF-8 boundary, and the message says so with result_truncated.
const MaxBytes = 64 << 10

// RunReader reads a run row. store.Store satisfies it.
type RunReader interface {
	GetRun(ctx context.Context, runID string) (store.Run, error)
}

// FinalText is the run's final answer as its row keeps it (runs.result,
// RFC DI). It is read from the row rather than carried from the loop because
// the hooks fire from places that never held the loop's result (the scheduler's
// reconciler finishes runs another replica ran). The row's text is already
// redacted, as every stored copy of a run's answer is, and a no-trace run's row
// keeps no answer: both are what a channel reader should see. "" when the row
// holds no text or cannot be read.
//
// Only a completed run has an answer to hand on. A webhook fires on_complete
// for every run it launched, and a rejected run's row keeps the answer its
// reviewer refused, a failed or cancelled one partial text.
func FinalText(ctx context.Context, r RunReader, runID string) (string, error) {
	run, err := r.GetRun(ctx, runID)
	if err != nil {
		return "", err
	}
	if run.Status != store.RunCompleted || len(run.Result) == 0 {
		return "", nil
	}
	var rec struct {
		FinalText string `json:"final_text"`
	}
	if err := json.Unmarshal(run.Result, &rec); err != nil {
		return "", err
	}
	return rec.FinalText, nil
}

// Add sets msg["result"] from text: the parsed value when the whole text
// (outer whitespace aside) is one JSON value, else the text as a string. Text
// over MaxBytes is cut and sent as a string, with msg["result_truncated"] =
// true — a cut JSON document is no longer JSON. No text gives a null result,
// so a consumer can tell "no answer" from an empty string answer it never got.
func Add(msg map[string]any, text string) {
	if text == "" {
		msg["result"] = nil
		return
	}
	if len(text) > MaxBytes {
		n := MaxBytes
		for n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		msg["result"] = text[:n]
		msg["result_truncated"] = true
		return
	}
	if trimmed := strings.TrimSpace(text); json.Valid([]byte(trimmed)) {
		msg["result"] = json.RawMessage(trimmed)
		return
	}
	msg["result"] = text
}

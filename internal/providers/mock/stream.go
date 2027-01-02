package mock

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// The streaming models answer as a chat model does: many small deltas at a
// steady rate, instead of the other models' one burst. test/load/scale drives
// them.
//
//	mock-chat     — streams its answer.
//	mock-fanout   — parallel_spawn of three "load-child" agents, then streams.
//	mock-docwrite — creates a document in the user scope, then streams.
//
//	LOOMCYCLE_MOCK_STREAM_TOKENS — deltas in an answer (default 500).
//	LOOMCYCLE_MOCK_STREAM_RATE   — deltas per second (default 20; 0 = no pause).
//
// Each delta is "<index>:<microseconds>;". For delta 0 the number is how long
// the model took to answer, for the others the time since delta 0. A client can
// so tell a lost or repeated delta, and subtract the model's own time from what
// it measured, without its clock agreeing with the server's.
const (
	defaultStreamTokens = 500
	defaultStreamRate   = 20
)

type streamConfig struct {
	tokens int
	every  time.Duration
}

func streamConfigFromEnv() streamConfig {
	tokens := parsePositive(os.Getenv("LOOMCYCLE_MOCK_STREAM_TOKENS"), defaultStreamTokens)
	c := streamConfig{tokens: max(1, tokens)}
	if rate := parsePositive(os.Getenv("LOOMCYCLE_MOCK_STREAM_RATE"), defaultStreamRate); rate > 0 {
		c.every = time.Second / time.Duration(rate)
	}
	return c
}

func parsePositive(s string, def int) int {
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil || n < 0 {
		return def
	}
	return n
}

// streamScript is the tool call a streaming model makes first, or nil when it
// goes straight to its answer.
func streamScript(req providers.Request) []providers.Event {
	if turnToolResults(req.Messages) > 0 {
		return nil
	}
	switch req.Model {
	case "mock-fanout":
		spawns := make([]map[string]any, 3)
		for i := range spawns {
			spawns[i] = map[string]any{"name": "load-child", "prompt": fmt.Sprintf("part %d", i)}
		}
		return []providers.Event{
			toolEvent("Agent", map[string]any{"op": "parallel_spawn", "spawns": spawns}),
			{Type: providers.EventDone, StopReason: "tool_use"},
		}
	case "mock-docwrite":
		return []providers.Event{
			toolEvent("Document", map[string]any{
				// Not create_document, which takes no text. The tool-use id is
				// unique, so the title, and the path made from it, is too.
				"op": "import_md", "scope": "user",
				"markdown": "# load " + mintToolUseID() + "\n\nWritten by the load test.",
			}),
			{Type: providers.EventDone, StopReason: "tool_use"},
		}
	}
	return nil
}

// turnToolResults counts the tool results since the user last spoke. Unlike
// countToolResults it starts again on each turn of a continued chat.
func turnToolResults(messages []providers.Message) int {
	n := 0
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		results := 0
		for _, b := range messages[i].Content {
			if b.Type == "tool_result" {
				results++
			}
		}
		if results == 0 {
			return n
		}
		n += results
	}
	return n
}

// streamAnswer emits the answer at the configured rate. The channel holds the
// whole answer, so a slow reader never slows the model: what it adds stays
// visible as delay. asked is when the call came in.
func (d *Driver) streamAnswer(ctx context.Context, req providers.Request, asked time.Time) <-chan providers.Event {
	ch := make(chan providers.Event, d.stream.tokens+1)
	go func() {
		defer close(ch)
		first := time.Now()
		for i := range d.stream.tokens {
			mark := time.Since(first)
			if i == 0 {
				mark = first.Sub(asked)
			} else if d.stream.every > 0 {
				// Paced from the first delta, so a late timer is made up for.
				if !sleepUntil(ctx, first.Add(time.Duration(i)*d.stream.every)) {
					ch <- providers.Event{Type: providers.EventError, Error: ctx.Err().Error()}
					return
				}
				mark = time.Since(first)
			}
			ch <- textEvent(fmt.Sprintf("%d:%d;", i, mark.Microseconds()))
		}
		ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{
			InputTokens: estimateTokens(req), OutputTokens: d.stream.tokens, Model: req.Model,
		}}
	}()
	return ch
}

func sleepUntil(ctx context.Context, at time.Time) bool {
	t := time.NewTimer(time.Until(at))
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

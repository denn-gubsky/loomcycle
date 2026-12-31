package http

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// cutThenAnswer cuts its first turn inside a tool call and answers the second.
type cutThenAnswer struct{ requests [][]providers.Message }

func (*cutThenAnswer) ID() string                                   { return "cut" }
func (*cutThenAnswer) Probe(context.Context) error                  { return nil }
func (*cutThenAnswer) ListModels(context.Context) ([]string, error) { return nil, nil }
func (*cutThenAnswer) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (p *cutThenAnswer) Call(_ context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.requests = append(p.requests, append([]providers.Message(nil), req.Messages...))
	ch := make(chan providers.Event, 3)
	if len(p.requests) == 1 {
		ch <- providers.Event{Type: providers.EventText, Text: "reading"}
		ch <- providers.Event{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "t1", Name: "Read", Input: json.RawMessage(`{"path":"b`)}}
		ch <- providers.Event{Type: providers.EventDone, StopReason: "max_tokens", Usage: &providers.Usage{}}
	} else {
		ch <- providers.Event{Type: providers.EventText, Text: "done"}
		ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{}}
	}
	close(ch)
	return ch, nil
}

// TestReplayTranscript_ACutToolCallReplaysAsTheLiveRunSentIt: the history
// rebuilt from the stored events holds the same calls and answers the live run
// sent after the operator's next message.
func TestReplayTranscript_ACutToolCallReplaysAsTheLiveRunSentIt(t *testing.T) {
	segs := []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}}
	var events []store.Event
	record := func(typ string, v any) {
		payload, err := json.Marshal(v)
		if err != nil {
			t.Errorf("%s event would not be stored: %v", typ, err)
			return
		}
		events = append(events, store.Event{Type: typ, Payload: payload})
	}
	record("user_input", segs)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := make(chan steer.Message, 1)
	prov := &cutThenAnswer{}
	ends := 0
	_, _ = loop.Run(ctx, loop.RunOptions{
		Provider: prov, Model: "m", Segments: segs, Interactive: true, SteerQueue: q,
		OnEvent: func(ev providers.Event) {
			if len(prov.requests) == 1 {
				record(string(ev.Type), ev)
			}
		},
		OnTurnEnd: func(string) {
			if ends++; ends == 1 {
				q <- steer.Message{Text: "go on"}
				return
			}
			cancel()
		},
	})
	if len(prov.requests) != 2 {
		t.Fatalf("model calls = %d, want 2", len(prov.requests))
	}

	type block struct {
		Role, Type, ID, Text, Input string
		IsError                     bool
	}
	flat := func(msgs []providers.Message) (out []block) {
		for _, m := range msgs {
			for _, c := range m.Content {
				out = append(out, block{m.Role, c.Type, c.ToolUseID, c.Text, string(c.ToolInput), c.IsError})
			}
		}
		return out
	}
	live := flat(prov.requests[1])
	replayed := flat(replayTranscript(events))
	if len(live) != len(replayed)+1 { // the live request ends on the operator's message
		t.Fatalf("live %+v\nreplayed %+v", live, replayed)
	}
	if !reflect.DeepEqual(live[:len(replayed)], replayed) {
		t.Errorf("replayed history differs\nlive     %+v\nreplayed %+v", live[:len(replayed)], replayed)
	}
}

package http

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/redact"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// thinkingTurn is a turn that thinks in several deltas and then does next.
func thinkingTurn(signature string, next providers.Event, stop string, thoughts ...string) []providers.Event {
	var out []providers.Event
	for _, s := range thoughts {
		out = append(out, providers.Event{Type: providers.EventThinking, Text: s})
	}
	return append(out, next, providers.Event{Type: providers.EventDone, StopReason: stop, Usage: &providers.Usage{InputTokens: 1},
		Reasoning: strings.Join(thoughts, ""), ReasoningSignature: signature})
}

func say(s string) providers.Event { return providers.Event{Type: providers.EventText, Text: s} }

func callEcho(id string) providers.Event {
	return providers.Event{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: "Echo", Input: json.RawMessage(`{}`)}}
}

type echoTool struct{}

func (echoTool) Name() string                 { return "Echo" }
func (echoTool) Description() string          { return "echo" }
func (echoTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (echoTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	return tools.Result{Text: "echoed"}, nil
}

// storedRun runs scripts through the loop into a store, as a server does, and
// returns the requests it made, its transcript and its live events.
func storedRun(t *testing.T, redactor *redact.Redactor, scripts ...[]providers.Event) ([]providers.Request, []store.Event, []providers.Event) {
	t.Helper()
	srv, raw, runID, ctx := deltaFixture(t)
	srv.redactor = redactor
	var live []providers.Event
	emit := srv.makeRecordingEmit(ctx, runID, tools.RunIdentityValue{}, "", runStateMeta{}, func(ev providers.Event) { live = append(live, ev) })
	segs := []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}}
	appendResumeEvent(t, srv, runID, "user_input", segs)
	prov := &recordingScriptedProvider{scripts: scripts}
	ts := []tools.Tool{echoTool{}}
	if _, err := loop.Run(ctx, loop.RunOptions{Provider: prov, Model: "m", MaxIterations: 5, Segments: segs,
		Tools: ts, Dispatcher: tools.NewDispatcher(ts), OnEvent: emit}); err != nil {
		t.Fatal(err)
	}
	prov.mu.Lock()
	defer prov.mu.Unlock()
	return prov.reqs, storedRows(t, raw, runID), live
}

// A continued or resumed run is given the conversation the live run had, with
// each turn's reasoning and its seal. The signature was never stored, so a
// resumed Anthropic run lost its reasoning and a DeepSeek one was refused.
func TestReplayTranscript_GivesEachTurnItsReasoningBack(t *testing.T) {
	for name, redactor := range map[string]*redact.Redactor{"redaction on": redact.New(nil, true), "redaction off": nil} {
		t.Run(name, func(t *testing.T) {
			reqs, rows, live := storedRun(t, redactor,
				thinkingTurn("seal-1", callEcho("t1"), "tool_use", "I should\nlook", " at it é"),
				thinkingTurn("", callEcho("t2"), "tool_use", "once ", "more"),
				thinkingTurn("seal-3", say("done"), "end_turn", "that is all"))
			if len(reqs) != 3 {
				t.Fatalf("%d model calls, want 3", len(reqs))
			}
			rebuilt := replayTranscript(rows)
			if len(rebuilt) != len(reqs[2].Messages)+1 {
				t.Fatalf("rebuilt %d messages, want %d", len(rebuilt), len(reqs[2].Messages)+1)
			}
			if last := rebuilt[len(rebuilt)-1]; last.Reasoning != "that is all" || last.ReasoningSignature != "seal-3" {
				t.Errorf("the last turn = %+v, want its reasoning and seal", last)
			}
			for i, want := range reqs[2].Messages {
				got := rebuilt[i]
				if got.Role != want.Role {
					t.Fatalf("message %d is a %s turn, want %s", i, got.Role, want.Role)
				}
				if got.Role != "assistant" {
					continue
				}
				if got.ReasoningFrom != "scripted/m" {
					t.Errorf("message %d names %q as its writer, want scripted/m", i, got.ReasoningFrom)
				}
				if got.Reasoning != want.Reasoning || got.ReasoningSignature != want.ReasoningSignature || !reflect.DeepEqual(got.Content, want.Content) {
					t.Errorf("message %d rebuilt as %+v\nlive it was %+v", i, got, want)
				}
			}
			for _, ev := range live {
				if ev.Type == providers.EventTurnReasoning {
					t.Error("a turn_reasoning event reached the live stream")
				}
			}
		})
	}
}

// A provider refuses a thinking block with a byte changed.
func TestReplayTranscript_AMaskedTurnHasNoReasoning(t *testing.T) {
	r := redact.New(map[string]string{"LOOMCYCLE_GITEA_TOKEN": emitSecret}, true)
	_, rows, live := storedRun(t, r,
		thinkingTurn("seal-1", callEcho("t1"), "tool_use", "the token is "+emitSecret[:5], emitSecret[5:]),
		thinkingTurn("seal-2", say("done"), "end_turn", "nothing secret"))
	for _, ev := range rows {
		if strings.Contains(string(ev.Payload), emitSecret) || strings.Contains(string(ev.Payload), emitSecret[5:]) {
			t.Errorf("the secret is stored in a %s row: %s", ev.Type, ev.Payload)
		}
		if strings.Contains(string(ev.Payload), "seal-1") {
			t.Errorf("the seal of a masked turn is stored: %s", ev.Payload)
		}
	}
	var seen strings.Builder
	for _, ev := range live {
		if ev.Type == providers.EventThinking {
			seen.WriteString(ev.Text)
		}
	}
	if !strings.Contains(seen.String(), emitSecret) {
		t.Error("the live stream was masked; only the stored copy is to be")
	}
	rebuilt := replayTranscript(rows)
	if rebuilt[1].Reasoning != "" || rebuilt[1].ReasoningSignature != "" {
		t.Errorf("the masked turn was rebuilt with reasoning: %+v", rebuilt[1])
	}
	if last := rebuilt[len(rebuilt)-1]; last.Reasoning != "nothing secret" || last.ReasoningSignature != "seal-2" {
		t.Errorf("the turn after it = %+v, want its own reasoning", last)
	}
}

func TestReplayTranscript_ReasoningOfUnknownOriginIsLeftOut(t *testing.T) {
	row := func(ev providers.Event) store.Event {
		b, _ := json.Marshal(ev)
		return store.Event{Type: string(ev.Type), Payload: b}
	}
	wrote := func(n int) store.Event {
		return row(providers.Event{Type: providers.EventTurnReasoning, TurnReasoning: &providers.TurnReasoningInfo{Provider: "p", Model: "m", Bytes: n}})
	}
	think := row(providers.Event{Type: providers.EventThinking, Text: "hmm"})
	done := row(providers.Event{Type: providers.EventDone, StopReason: "end_turn"})
	for name, tc := range map[string]struct {
		rows []store.Event
		want string
	}{
		"an older run":                     {[]store.Event{think, row(say("a")), done}, ""},
		"a part of the text was not saved": {[]store.Event{think, row(say("a")), wrote(9), done}, ""},
		"the whole text":                   {[]store.Event{think, row(say("a")), wrote(3), done}, "hmm"},
		"a voided attempt before it": {[]store.Event{think, row(providers.Event{Type: providers.EventRetry, Retry: &providers.RetryInfo{DiscardsAttempt: true}}),
			think, row(say("a")), wrote(3), done}, "hmm"},
	} {
		t.Run(name, func(t *testing.T) {
			msgs := replayTranscript(tc.rows)
			if len(msgs) != 1 || msgs[0].Reasoning != tc.want {
				t.Errorf("rebuilt %+v, want one turn with reasoning %q", msgs, tc.want)
			}
		})
	}
}

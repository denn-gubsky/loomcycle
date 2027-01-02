package loop

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// capsProvider is a route target with the capabilities a case needs.
type capsProvider struct {
	*tieredProvider
	caps providers.Capabilities
}

func (p *capsProvider) Capabilities() providers.Capabilities { return p.caps }

func anthropicLike() providers.Provider {
	return &capsProvider{&tieredProvider{id: "anthropic"}, providers.Capabilities{SupportsVision: true, NativePromptCache: true}}
}

func deepseekLike(responses ...[]providers.Event) *downgradingRecorder {
	return &downgradingRecorder{&recordingProvider{tieredProvider: &tieredProvider{id: "deepseek", responses: responses}}}
}

func historyUser(s string) providers.Message {
	return providers.Message{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: s}}}
}

// historyToolTurn is an assistant turn that called a tool, and its result.
func historyToolTurn(reasoning, signature string) []providers.Message {
	return []providers.Message{
		{Role: "assistant", Reasoning: reasoning, ReasoningSignature: signature,
			Content: []providers.ContentBlock{{Type: "tool_use", ToolUseID: "c1", ToolName: "noop", ToolInput: []byte(`{}`)}}},
		{Role: "user", Content: []providers.ContentBlock{{Type: "tool_result", ToolUseID: "c1", Text: "ok"}}},
	}
}

// writtenBy names the model a stored turn's reasoning came from.
func writtenBy(from string, turn []providers.Message) []providers.Message {
	turn[0].ReasoningFrom = from
	return turn
}

// retune runs one operator turn of a run on from, retuned to to.
func retune(t *testing.T, from, to route, messages []providers.Message, withTools bool) (now route, adopted bool, events []providers.Event) {
	t.Helper()
	opts := RunOptions{ReResolveOnOperatorTurn: func(context.Context) (*OperatorRoute, error) {
		return &OperatorRoute{Provider: to.provider, Model: to.model, Effort: to.effort, Adopted: func(context.Context) { adopted = true }}, nil
	}}
	opts.setRoute(from)
	if withTools {
		opts.Tools = []tools.Tool{noopTool{}}
		opts.Dispatcher = tools.NewDispatcher(opts.Tools)
	}
	reResolveForOperatorTurn(context.Background(), &opts, messages, func(ev providers.Event) { events = append(events, ev) })
	return opts.route(), adopted, events
}

func eventTypes(events []providers.Event) (out []providers.EventType) {
	for _, ev := range events {
		out = append(out, ev.Type)
	}
	return out
}

func TestRetune_ToAThinkingModelAfterAToolTurnIsMadeSafe(t *testing.T) {
	messages := append([]providers.Message{historyUser("go")}, historyToolTurn("claude thought", "sig")...)
	now, adopted, events := retune(t, route{anthropicLike(), "claude", "high"}, route{deepseekLike(), "deepseek-reasoner", "high"}, messages, true)

	if now.name() != "deepseek/deepseek-chat" || now.effort != "" {
		t.Errorf("the run is on %s effort %q, want deepseek/deepseek-chat with no effort", now.name(), now.effort)
	}
	if messages[1].Reasoning != "" || messages[1].ReasoningSignature != "" {
		t.Errorf("the other provider's reasoning is still in the history: %+v", messages[1])
	}
	if !adopted {
		t.Error("the run's row was not told of the change")
	}
	want := []providers.EventType{providers.EventCacheInvalidated, providers.EventReasoningInvalidated, providers.EventModelDowngraded, providers.EventOverride}
	if got := eventTypes(events); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v (an override, never a provider_fallback)", got, want)
	}
	if o := events[3].Override; o.FromModel != "anthropic/claude" || o.ToModel != "deepseek/deepseek-chat" {
		t.Errorf("override pair = %s → %s, want the model the run is really on", o.FromModel, o.ToModel)
	}
}

// DeepSeek wants the reasoning back only in a request that carries tools.
func TestRetune_APlainChatKeepsTheThinkingModelAskedFor(t *testing.T) {
	messages := []providers.Message{historyUser("hi"), {Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: "hello"}}}}
	now, _, _ := retune(t, route{anthropicLike(), "claude", ""}, route{deepseekLike(), "deepseek-reasoner", "high"}, messages, false)
	if now.name() != "deepseek/deepseek-reasoner" || now.effort != "high" {
		t.Errorf("the run is on %s effort %q, want what the operator chose", now.name(), now.effort)
	}
}

func TestRetune_BetweenModelsOfOneProviderKeepsUnsignedReasoning(t *testing.T) {
	p := deepseekLike()
	messages := append([]providers.Message{historyUser("go")}, historyToolTurn("its own thought", "")...)
	now, _, _ := retune(t, route{p, "deepseek-v4-pro", "high"}, route{p, "deepseek-reasoner", "high"}, messages, true)
	if now.model != "deepseek-reasoner" || messages[1].Reasoning == "" {
		t.Errorf("model %q, reasoning %q; want deepseek-reasoner with the reasoning kept", now.model, messages[1].Reasoning)
	}

	signed := append([]providers.Message{historyUser("go")}, historyToolTurn("sealed", "sig")...)
	a := anthropicLike()
	retune(t, route{a, "opus", ""}, route{a, "sonnet", ""}, signed, true)
	if signed[1].ReasoningSignature != "" {
		t.Error("a signed block went to a model that did not write it")
	}
}

func TestRetune_AnImageKeepsTheRunOffATextOnlyModel(t *testing.T) {
	messages := []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "image", MediaType: "image/png"}}}}
	from := route{anthropicLike(), "claude", ""}
	now, adopted, events := retune(t, from, route{deepseekLike(), "deepseek-chat", ""}, messages, true)
	if !now.is(from) || adopted {
		t.Errorf("the run moved to %s (row written: %v), want it kept on %s", now.name(), adopted, from.name())
	}
	if len(events) != 1 || events[0].Type != providers.EventOverride || !strings.Contains(events[0].Text, "not applied") {
		t.Fatalf("events = %+v, want one override that says the change was not applied", events)
	}
	if o := events[0].Override; o.FromModel != "" || o.ToModel != "" {
		t.Errorf("the refusal carries the pair %q → %q, which means the run uses it", o.FromModel, o.ToModel)
	}
}

func TestRetune_OfTheEffortOrTheProviderAloneIsAdopted(t *testing.T) {
	p := anthropicLike()
	now, adopted, events := retune(t, route{p, "m", "low"}, route{p, "m", "high"}, nil, false)
	if now.effort != "high" || !adopted {
		t.Errorf("effort = %q (row written: %v), want high", now.effort, adopted)
	}
	if len(events) != 1 || !slices.Equal(events[0].Override.Fields, []string{"effort"}) {
		t.Errorf("events = %+v, want one override naming effort", events)
	}

	now, _, _ = retune(t, route{p, "m", ""}, route{deepseekLike(), "m", ""}, nil, false)
	if now.name() != "deepseek/m" {
		t.Errorf("the run is on %s, want deepseek/m", now.name())
	}

	if _, adopted, events = retune(t, route{p, "m", "low"}, route{p, "m", "low"}, nil, false); adopted || len(events) != 0 {
		t.Errorf("an unchanged route was reported: %+v", events)
	}
}

// An effort hint alone puts a DeepSeek model in thinking mode.
func TestRetune_AnEffortTheHistoryCannotCarryIsDropped(t *testing.T) {
	p := deepseekLike()
	messages := append([]providers.Message{historyUser("go")}, historyToolTurn("", "")...)
	from := route{p, "deepseek-chat", ""}
	now, _, events := retune(t, from, route{p, "deepseek-chat", "high"}, messages, true)
	if !now.is(from) {
		t.Errorf("the run is on %s effort %q, want no effort", now.name(), now.effort)
	}
	if got := eventTypes(events); !slices.Equal(got, []providers.EventType{providers.EventModelDowngraded}) {
		t.Errorf("events = %v, want the downgrade alone", got)
	}

	now, _, _ = retune(t, route{p, "deepseek-reasoner", "low"}, route{p, "deepseek-reasoner", "high"}, messages, true)
	if now.model != "deepseek-reasoner" || now.effort != "high" {
		t.Errorf("a model that was thinking already went to %s effort %q", now.name(), now.effort)
	}
}

func TestRun_AContinuedConversationWithoutReasoningIsDowngraded(t *testing.T) {
	for name, tc := range map[string]struct {
		prior []providers.Message
		tools bool
		want  string
	}{
		"tools, no reasoning stored":       {append([]providers.Message{historyUser("a")}, historyToolTurn("", "")...), true, "deepseek-chat"},
		"tools, reasoning kept":            {append([]providers.Message{historyUser("a")}, writtenBy("deepseek/deepseek-reasoner", historyToolTurn("thought", ""))...), true, "deepseek-reasoner"},
		"no tools":                         {append([]providers.Message{historyUser("a")}, historyToolTurn("", "")...), false, "deepseek-reasoner"},
		"a fresh run":                      {nil, true, "deepseek-reasoner"},
		"tools, another model's reasoning": {append([]providers.Message{historyUser("a")}, writtenBy("anthropic/claude", historyToolTurn("thought", "sig"))...), true, "deepseek-chat"},
	} {
		t.Run(name, func(t *testing.T) {
			p := deepseekLike(successResponse())
			opts := RunOptions{Provider: p, Model: "deepseek-reasoner", MaxIterations: 2, PriorMessages: tc.prior,
				Segments: []PromptSegment{{Role: "user", Content: []PromptContentBlock{{Type: "trusted-text", Text: "next"}}}}}
			if tc.tools {
				opts.Tools = []tools.Tool{noopTool{}}
				opts.Dispatcher = tools.NewDispatcher(opts.Tools)
			}
			if _, err := Run(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			if got := p.snapshotRequests(); len(got) != 1 || got[0].Model != tc.want {
				t.Errorf("requests = %+v, want one on %s", got, tc.want)
			}
		})
	}
}

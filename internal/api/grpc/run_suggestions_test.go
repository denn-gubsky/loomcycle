package grpc

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// A run's own suggestions block (RFC IS) crosses gRPC into the RunInput on
// Run and on Continue; absent stays nil, which is "the agent's block". The
// values are passed on as sent: RunOnce validates them and applies the Q2
// rule, so a refused one is InvalidArgument there rather than dropped here.
func TestRunAndContinue_CarryTheRunsSuggestions(t *testing.T) {
	fr := &fakeRunner{
		registered: registrationFrame{AgentID: "a_top", RunID: "r_top", SessionID: "s_top"},
		events:     []proverevent{{typ: "done", stopReason: "end_turn"}},
	}
	client, cleanup := startTestServerWithRunner(t, fr)
	defer cleanup()

	drain := func(recv func() (*loomcyclepb.Event, error), err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("call: %v", err)
		}
		if _, err := recv(); err != nil {
			t.Fatalf("Recv: %v", err)
		}
	}

	off := false
	run, err := client.Run(context.Background(), &loomcyclepb.RunRequest{
		Agent:       "default",
		Suggestions: &loomcyclepb.Suggestions{Enabled: &off, MaxWords: ptrInt32(6)},
	})
	drain(func() (*loomcyclepb.Event, error) { return run.Recv() }, err)
	if got := fr.lastInput.Suggestions; got == nil || got.Enabled == nil || *got.Enabled || got.MaxWords != 6 {
		t.Errorf("Run: RunInput.Suggestions = %+v, want enabled false, max_words 6", got)
	}

	cont, err := client.Continue(context.Background(), &loomcyclepb.ContinueRequest{
		SessionId:   "s_top",
		Suggestions: &loomcyclepb.Suggestions{MaxWords: ptrInt32(20)},
	})
	drain(func() (*loomcyclepb.Event, error) { return cont.Recv() }, err)
	if got := fr.lastInput.Suggestions; got == nil || got.Enabled != nil || got.MaxWords != 20 {
		t.Errorf("Continue: RunInput.Suggestions = %+v, want only max_words 20 (enabled inherits)", got)
	}

	plain, err := client.Run(context.Background(), &loomcyclepb.RunRequest{Agent: "default"})
	drain(func() (*loomcyclepb.Event, error) { return plain.Recv() }, err)
	if got := fr.lastInput.Suggestions; got != nil {
		t.Errorf("Run with no block: RunInput.Suggestions = %+v, want nil (the agent's own)", got)
	}
}

// configuredRunCapture records the request CreateConfiguredRun was given.
type configuredRunCapture struct {
	mockConnector
	got connector.ConfiguredRunRequest
}

func (c *configuredRunCapture) CreateConfiguredRun(_ context.Context, req connector.ConfiguredRunRequest) (connector.ConfiguredRun, error) {
	c.got = req
	return connector.ConfiguredRun{}, nil
}

// A configured run keeps the block for when it starts.
func TestCreateConfiguredRun_CarriesTheRunsSuggestions(t *testing.T) {
	c := &configuredRunCapture{}
	on := true
	if _, err := New(Config{Connector: c}).CreateConfiguredRun(context.Background(), &loomcyclepb.RunRequest{
		Agent: "default", Suggestions: &loomcyclepb.Suggestions{Enabled: &on},
	}); err != nil {
		t.Fatal(err)
	}
	if got := c.got.Suggestions; got == nil || got.Enabled == nil || !*got.Enabled {
		t.Errorf("ConfiguredRunRequest.Suggestions = %+v, want enabled true", got)
	}
}

// suggestionSteerCapture records the suggestion flags a RunInput steered with.
type suggestionSteerCapture struct {
	mockConnector
	sg connector.SteerSuggestion
}

func (c *suggestionSteerCapture) SteerRun(_ context.Context, _, _, _ string, sg connector.SteerSuggestion) (bool, error) {
	c.sg = sg
	return true, nil
}

func (c *suggestionSteerCapture) SteerRunContent(_ context.Context, _ string, _ []loop.PromptContentBlock, _ string, sg connector.SteerSuggestion) (bool, error) {
	c.sg = sg
	return true, nil
}

// RunInput hands suggestion_used and skip_suggestion to the steer, for a
// text turn and a content turn alike.
func TestGrpcRunInput_CarriesTheSuggestionFlags(t *testing.T) {
	c := &suggestionSteerCapture{}
	s := New(Config{Connector: c})
	if _, err := s.RunInput(context.Background(), &loomcyclepb.RunInputRequest{
		RunId: "r1", Text: "go on", SuggestionUsed: true, SkipSuggestion: true,
	}); err != nil {
		t.Fatal(err)
	}
	if c.sg != (connector.SteerSuggestion{Used: true, Skip: true}) {
		t.Errorf("text turn: %+v, want used and skip", c.sg)
	}
	c.sg = connector.SteerSuggestion{}
	if _, err := s.RunInput(context.Background(), &loomcyclepb.RunInputRequest{
		RunId: "r1", SkipSuggestion: true,
		Content: []*loomcyclepb.PromptContentBlock{{Type: "trusted-text", Text: "check this"}},
	}); err != nil {
		t.Fatal(err)
	}
	if c.sg != (connector.SteerSuggestion{Skip: true}) {
		t.Errorf("content turn: %+v, want skip only", c.sg)
	}
}

// The prompt_suggestion frame carries its payload; PR 1 sent the type alone.
func TestEventToProto_CarriesThePromptSuggestion(t *testing.T) {
	got := eventToProto(providers.Event{
		Type:             providers.EventPromptSuggestion,
		PromptSuggestion: &providers.PromptSuggestionEventInfo{Text: "Run the tests now", SinceTurn: 3},
	})
	if got.GetType() != "prompt_suggestion" || got.GetPromptSuggestion().GetText() != "Run the tests now" || got.GetPromptSuggestion().GetSinceTurn() != 3 {
		t.Errorf("eventToProto = %+v", got)
	}
	if eventToProto(providers.Event{Type: providers.EventText, Text: "hi"}).PromptSuggestion != nil {
		t.Error("a text frame carries a prompt_suggestion payload")
	}
}

func ptrInt32(v int32) *int32 { return &v }

package grpc

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// A run's own prompt_cache (RFC IL) crosses gRPC into the RunInput on Run and
// on Continue; absent stays nil, which is "the agent's block". The values are
// passed on as sent: RunOnce validates them, so a bad one is InvalidArgument
// there rather than dropped here.
func TestRunAndContinue_CarryTheRunsPromptCache(t *testing.T) {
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

	run, err := client.Run(context.Background(), &loomcyclepb.RunRequest{
		Agent:       "default",
		PromptCache: &loomcyclepb.PromptCache{Conversation: "off", Ttl: "1h"},
	})
	drain(func() (*loomcyclepb.Event, error) { return run.Recv() }, err)
	if got := fr.lastInput.PromptCache; got == nil || *got != (config.PromptCache{Conversation: "off", TTL: "1h"}) {
		t.Errorf("Run: RunInput.PromptCache = %+v, want {off 1h}", got)
	}

	cont, err := client.Continue(context.Background(), &loomcyclepb.ContinueRequest{
		SessionId:   "s_top",
		PromptCache: &loomcyclepb.PromptCache{Ttl: "5m"},
	})
	drain(func() (*loomcyclepb.Event, error) { return cont.Recv() }, err)
	if got := fr.lastInput.PromptCache; got == nil || *got != (config.PromptCache{TTL: "5m"}) {
		t.Errorf("Continue: RunInput.PromptCache = %+v, want only ttl 5m (conversation inherits)", got)
	}

	plain, err := client.Run(context.Background(), &loomcyclepb.RunRequest{Agent: "default"})
	drain(func() (*loomcyclepb.Event, error) { return plain.Recv() }, err)
	if got := fr.lastInput.PromptCache; got != nil {
		t.Errorf("Run with no block: RunInput.PromptCache = %+v, want nil (the agent's own)", got)
	}
}

// A configured run and every batch child are built by spawnRequestFromProto.
func TestSpawnRequestFromProto_CarriesTheRunsPromptCache(t *testing.T) {
	got := spawnRequestFromProto(&loomcyclepb.RunRequest{PromptCache: &loomcyclepb.PromptCache{Conversation: "auto"}})
	if got.PromptCache == nil || *got.PromptCache != (config.PromptCache{Conversation: "auto"}) {
		t.Errorf("PromptCache = %+v, want conversation auto", got.PromptCache)
	}
}

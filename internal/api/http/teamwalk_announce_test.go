package http

import (
	"context"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// A walk is announced as waiting on a person only once the question can be
// read: a client that reads the pending interrupts on that frame must find it.
// The hold used to be announced before the ask created its row, and such a
// client polled for it. An ask that never creates one is no wait at all.
func TestWalkAsk_IsAnnouncedOnlyOnceItsQuestionExists(t *testing.T) {
	h := newWalkHarness(t)
	walkCtx, walkID, finish, err := h.srv.openTeamWalkRun(substrateAdminCtx(alicePrincipal(context.Background())), builtin.WalkRunSpec{Name: "triage", Detach: true})
	if err != nil {
		t.Fatal(err)
	}
	defer finish(builtin.WalkEnd{})
	awaitedNow := func() string {
		run, err := h.st.GetRun(context.Background(), walkID)
		if err != nil {
			t.Fatal(err)
		}
		return h.srv.singleRunResponse(context.Background(), run, true).AwaitedState
	}

	var before, after string
	events := streamRunStates(t, h.srv, connector.StreamUserRunStatesRequest{TenantID: "acme", WalkID: walkID})
	waitForSubscribers(t, h.bus, 1)
	ask := h.srv.walkAwareAsk(func(ctx context.Context, _ string) (string, error) {
		before = awaitedNow()
		// What the Interruption tool emits right after its row is stored.
		tools.EventEmitter(ctx)(providers.Event{Type: providers.EventInterruptionPending})
		after = awaitedNow()
		return "continue", nil
	})
	if _, err := ask(walkCtx, "go on?"); err != nil {
		t.Fatal(err)
	}
	if before != "" || after != "interrupted" {
		t.Errorf("awaited state = %q before the row and %q after, want none then interrupted", before, after)
	}
	if got := awaitedNow(); got != "" {
		t.Errorf("awaited state after the answer = %q, want none", got)
	}

	refused := h.srv.walkAwareAsk(func(context.Context, string) (string, error) {
		return "", errors.New("max_pending reached")
	})
	if _, err := refused(walkCtx, "go on?"); err == nil {
		t.Fatal("the refusal was swallowed")
	}
	finish(builtin.WalkEnd{})
	waits := 0
	for _, f := range walkFrames(t, events, walkID, hasStatus("completed")) {
		if f.AwaitedState != "" {
			waits++
		}
	}
	if waits != 1 {
		t.Errorf("%d waits announced, want 1: the refused ask was never one", waits)
	}
}

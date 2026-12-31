package http

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// proseCutProvider answers every call in prose that the provider cut at the
// output limit, never calling emit_state: a stateful step whose retries run
// out takes that prose as its turn's answer.
type proseCutProvider struct{ cutProvider }

func (proseCutProvider) Call(_ context.Context, _ providers.Request) (<-chan providers.Event, error) {
	ch := make(chan providers.Event, 2)
	ch <- providers.Event{Type: providers.EventText, Text: "a stateful half"}
	ch <- providers.Event{Type: providers.EventDone, StopReason: "max_tokens", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 8192}}
	close(ch)
	return ch, nil
}

// A stateful resident child's turn parks through the stateful loop's own
// park; a turn whose answer the provider cut is handed back marked there too.
func TestResidentCut_AStatefulChildsCutTurnIsMarked(t *testing.T) {
	mode := config.ContextModeStateful
	cfg := makeBaseConfig()
	cfg.Agents = map[string]config.AgentDef{
		"statefulcut": {Model: "stub-model", Tools: []string{}, SystemPrompt: "you are stateful", Context: &config.Context{Mode: &mode}},
	}
	srv, _ := makeServer(t, proseCutProvider{}, cfg)
	srv.SetSteerRegistry(steer.NewRegistry(0))
	ctx, _ := lockedParentCtx(t, srv)
	res, err := agentToolOf(t, srv).Execute(ctx, json.RawMessage(`{"op":"open","name":"statefulcut","prompt":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Errorf("open of a stateful child whose turn was cut = %q, reads as a finished turn", res.Text)
	}
	assertCut(t, "stateful open of a cut turn", res.Text, "a stateful half")
}

// A resident child whose run ended on an unfinished stop is read back marked
// — from its kept ending on this replica, and from its row where no replica
// holds it — as a live hand-back marks it.
func TestResidentCut_AnEndedChildsCutEndingIsMarkedFromItsTombstoneAndRow(t *testing.T) {
	srv := cutServer(t)
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)

	rc := &residentChild{runID: "r_gone", agentName: "cutpartial", state: "completed", turnStop: "max_tokens"}
	rc.buf.Observe(providers.Event{Type: providers.EventText, Text: "left half"})
	_, _, err := srv.handBackEnding(ctx, "r_gone", rc.tombstone(time.Now()))
	var cut *builtin.ChildCutError
	if !errors.As(err, &cut) || cut.Reason() != "max_tokens" || !strings.Contains(cut.Output, "left half") {
		t.Errorf("tombstone hand-back = %v, want a ChildCutError for max_tokens with the text", err)
	}

	v := storedResident{run: store.Run{ID: "r_row", Agent: "cutpartial", Status: store.RunCompleted, StopReason: "safety"}, output: "row half"}
	_, _, err = srv.handBackEnding(ctx, "r_row", v.ending())
	if !errors.As(err, &cut) || cut.Reason() != "safety" || !strings.Contains(cut.Output, "row half") {
		t.Errorf("stored hand-back = %v, want a ChildCutError for safety with the text", err)
	}

	v.run.StopReason = "end_turn"
	if _, _, err := srv.handBackEnding(ctx, "r_row", v.ending()); err != nil {
		t.Errorf("stored hand-back of a child that finished = %v, want none", err)
	}
}

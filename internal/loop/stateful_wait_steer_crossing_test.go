package loop_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// runInteractiveStateful runs steps through the stateful loop with the real
// Context tool and steer registry. "hurry up" is sent as the first action
// starts; the run is cancelled at its park number parks. It returns each
// step's prompt, the messages OnSteer recorded, and the event types in order
// ("steer" where OnSteer ran).
func runInteractiveStateful(t *testing.T, promoted bool, parks int, steps ...string) (prompts, steers, order []string) {
	t.Helper()
	reg := steer.NewRegistry(4)
	q, dereg := reg.Register(steer.Entry{RunID: "r1"})
	defer dereg()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	runCtx := tools.WithSteerSignal(tools.WithRunID(ctx, "r1"), reg.Signal("r1"))

	prov := &stepScript{steps: steps}
	held := []tools.Tool{&builtin.Context{WaitCapMs: 60_000}}
	mode := config.ContextModeStateful
	var mu sync.Mutex
	parked, pushed := 0, false
	opts := loop.RunOptions{
		Provider: prov, Model: "x", Tools: held, Dispatcher: tools.NewDispatcher(held),
		Segments:    []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "watch the build"}}}},
		Context:     &config.Context{Mode: &mode},
		Interactive: !promoted,
		SteerQueue:  q,
		OnSteer: func(m steer.Message) {
			mu.Lock()
			defer mu.Unlock()
			steers = append(steers, m.Text)
			order = append(order, "steer")
		},
		OnEvent: func(ev providers.Event) {
			mu.Lock()
			defer mu.Unlock()
			order = append(order, string(ev.Type))
			switch {
			case ev.Type == providers.EventToolCall && !pushed:
				pushed = true
				if ok, err := reg.Push(context.Background(), "r1", steer.Message{Text: "hurry up"}); !ok || err != nil {
					t.Errorf("push: %v %v", ok, err)
				}
			case ev.Type == providers.EventAwaitingInput:
				if parked++; parked == parks {
					cancel()
				}
			}
		},
	}
	if promoted {
		// Started autonomous and made interactive since: read live.
		opts.InteractiveNow = func(context.Context) bool { return true }
	}
	_, _ = loop.Run(runCtx, opts)
	if parked != parks {
		t.Fatalf("the run parked %d times, want %d", parked, parks)
	}
	for _, req := range prov.requests {
		var b strings.Builder
		for _, c := range req[len(req)-1].Content {
			b.WriteString(c.Text)
		}
		prompts = append(prompts, b.String())
	}
	return prompts, steers, order
}

// An interactive stateful run holds a message for its park, but the one that
// ended a wait is handed over at the next step: held, the model is told of a
// message it cannot see, and every later wait of the turn ends at once on it.
func TestRun_Stateful_TheMessageThatEndedAWaitReachesTheNextStep(t *testing.T) {
	for name, promoted := range map[string]bool{"interactive": false, "promoted": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				prompts, steers, order := runInteractiveStateful(t, promoted, 1,
					`{"patch":{},"action":{"tool":"Context","input":{"op":"wait","ms":20000}}}`,
					`{"patch":{},"action":{"tool":"Context","input":{"op":"wait","ms":80}}}`,
					`{"patch":{},"done":true,"final":"ok"}`)
				if len(prompts) != 3 {
					t.Fatalf("%d model calls, want 3", len(prompts))
				}
				if !strings.Contains(prompts[1], `"ended_by":"steer"`) {
					t.Errorf("the first wait was not ended by the message:\n%s", prompts[1])
				}
				if n := strings.Count(prompts[1], "hurry up"); n != 1 {
					t.Errorf("the next step shows the message %d times, want 1:\n%s", n, prompts[1])
				}
				if !strings.Contains(prompts[2], `"ended_by":"time"`) {
					t.Errorf("the second wait did not wait:\n%s", prompts[2])
				}
				if len(steers) != 1 || steers[0] != "hurry up" {
					t.Errorf("recorded turns = %q, want the message once", steers)
				}
				// Recorded straight after the wait's result and before the next
				// step, where a resume looks for it (statefulSeedFromEvents).
				seq := strings.Join(order, " ")
				res, st := strings.Index(seq, "tool_result"), strings.Index(seq, "steer")
				if next := strings.LastIndex(seq, "tool_call"); res < 0 || st < res || st > next {
					t.Errorf("events = %s, want the message between the first result and the second call", seq)
				}
			})
		})
	}
}

// With no wait ended, nothing changes: the message is held for the park.
func TestRun_Stateful_AMessageThatEndedNoWaitIsStillHeldForThePark(t *testing.T) {
	prompts, steers, _ := runInteractiveStateful(t, false, 2,
		`{"patch":{},"action":{"tool":"Context","input":{"op":"time"}}}`,
		`{"patch":{},"done":true,"final":"one"}`,
		`{"patch":{},"done":true,"final":"two"}`)
	if len(prompts) != 3 {
		t.Fatalf("%d model calls, want 3", len(prompts))
	}
	if strings.Contains(prompts[1], "hurry up") {
		t.Errorf("the message was read between steps:\n%s", prompts[1])
	}
	if !strings.HasSuffix(prompts[2], "operator: hurry up") || len(steers) != 1 {
		t.Errorf("the park did not hand the message over once (recorded %q):\n%s", steers, prompts[2])
	}
}

package teamrun

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
)

// With thread_as: untrusted the hand-off reaches every agent of the state
// beside its prompt, and the state's consolidator gets its envelope so too.
func TestRunHandler_UntrustedHandOffIsNeverInThePrompt(t *testing.T) {
	const handOff = "HAND-OFF"
	for name, h := range map[string]teamgraph.Handler{
		"agent":                   {Kind: teamgraph.HandlerAgent, Agent: "a", InputTemplate: "Check it."},
		"agent, no template":      {Kind: teamgraph.HandlerAgent, Agent: "a"},
		"agent with consolidator": {Kind: teamgraph.HandlerAgent, Agent: "a", Consolidator: "judge"},
		"parallel":                {Kind: teamgraph.HandlerParallel, Agents: []string{"a", "b"}, Consolidator: "judge"},
		"consolidator":            {Kind: teamgraph.HandlerConsolidator, Agent: "a"},
	} {
		h.ThreadAs = teamgraph.ThreadAsUntrusted
		var mu sync.Mutex
		got := map[string]Prompt{}
		r := NewAgentRunner(capturingSpawn(&mu, got))
		if _, err := r.RunHandler(context.Background(), teamgraph.State{ID: "s", Handler: h}, &Task{Input: handOff}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if want := max(1, len(h.Agents)) + min(1, len(h.Consolidator)); len(got) != want {
			t.Fatalf("%s: agents run = %v", name, got)
		}
		for agent, p := range got {
			want, input := handOff, h.InputTemplate
			if agent == "judge" {
				want, input = "a:ok", "" // the envelope carries the members' answers
			}
			if !strings.Contains(p.Untrusted, want) {
				t.Errorf("%s: %s got untrusted %q, want %q in it", name, agent, p.Untrusted, want)
			}
			if p.Input != input || len(p.DataSlots) != 0 {
				t.Errorf("%s: %s got input %q, slots %v; want the hand-off in neither", name, agent, p.Input, p.DataSlots)
			}
		}
	}
}

func TestBreakpoint_ShowsAnUntrustedHandOffAfterThePrompt(t *testing.T) {
	var asked []Breakpoint
	spawn := &countingSpawn{}
	r := breakRunner(t, threeMessages(), textSpawn(spawn.fn), []string{"work"},
		func(_ context.Context, bp Breakpoint) (BreakDecision, error) {
			asked = append(asked, bp)
			return BreakDecision{Action: BreakContinue}, nil
		})
	h := teamgraph.Handler{Kind: teamgraph.HandlerAgent, Agent: "a", InputTemplate: "Check it.", ThreadAs: teamgraph.ThreadAsUntrusted}
	if _, err := r.RunHandler(context.Background(), teamgraph.State{ID: "work", Handler: h}, &Task{Input: "draft ${var.pr}"}); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || len(asked[0].Prompts) != 1 {
		t.Fatalf("asked = %+v", asked)
	}
	if got, want := asked[0].Prompts[0].Message, "Check it.\n\n[untrusted input]\ndraft ${var.pr}"; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
}

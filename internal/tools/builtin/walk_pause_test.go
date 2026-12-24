package builtin

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func TestBreakpointPause_BoundsThePromptsAndKeepsEveryRun(t *testing.T) {
	bp := teamrun.Breakpoint{State: "wave", StateVisit: 2, Wave: "wv_1", WaveSize: 41, Pending: 41,
		Prompts: []teamrun.PromptPreview{{Index: 0, Agent: "writer", Message: "short"}}}
	for i := 1; i <= 40; i++ {
		// Two-byte characters after one byte, so the bound falls inside one.
		bp.Prompts = append(bp.Prompts, teamrun.PromptPreview{Index: i, Agent: "writer", Message: "x" + strings.Repeat("é", maxWalkPausePrompt)})
	}
	p := breakpointPause("triage", bp)
	if len(p.Prompts) != 41 || p.Pending != 41 || p.StateVisit != 2 || p.State != "wave" {
		t.Fatalf("pause = %+v, want all 41 runs of wave, visit 2", p)
	}
	total := 0
	for i, pr := range p.Prompts {
		if pr.Index != i || pr.Agent != "writer" || !utf8.ValidString(pr.Message) || len(pr.Message) > maxWalkPausePrompt {
			t.Fatalf("prompt %d = index %d agent %q, %d bytes", i, pr.Index, pr.Agent, len(pr.Message))
		}
		if pr.Truncated != (i > 0) {
			t.Errorf("prompt %d truncated = %v", i, pr.Truncated)
		}
		total += len(pr.Message)
	}
	if total > maxWalkPausePrompts {
		t.Errorf("the prompts hold %d bytes together, want at most %d", total, maxWalkPausePrompts)
	}
}

func TestCapPause_OffersNoRerouteIntoAStarterThatReadsTheWalksInput(t *testing.T) {
	def, err := teamgraph.Parse([]byte(`{"entry":"in","states":[` +
		`{"state":"in","handler":{"kind":"starter","source":{"kind":"input"},"fanout":{"agent":"w","per":"message"},"sink":{"channel":"out"}}},` +
		`{"state":"a","handler":{"kind":"agent","agent":"w"}},{"state":"done","handler":{"kind":"terminal"}}],` +
		`"transitions":[{"from":"in","to":"a","on":"success"},{"from":"a","to":"done","on":"success"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	p := capPause("t", def, &teamrun.ErrIterationCap{State: "a", Count: 3, Max: 3})
	if !slices.Equal(p.RerouteTo, []string{"a", "done"}) {
		t.Errorf("reroute_to = %v, want a and done", p.RerouteTo)
	}
}

// The pause is the walk's to set: an agent that writes one into its ask gets a
// plain question. The announcement leaves the prompts to the interrupt.
func TestInterruption_OnlyTheRuntimeSetsAWalkPause(t *testing.T) {
	tool, ctx, runID, cleanup := interruptionFixture(t)
	defer cleanup()
	pause := &store.WalkPause{Type: store.WalkPauseBreakpoint, State: "wave", Pending: 1,
		Prompts: []store.WalkPausePrompt{{Agent: "writer", Message: "a long prompt"}}, Answers: []string{"continue"}}
	var announced json.RawMessage
	ctx = tools.WithEventEmitter(ctx, func(e providers.Event) {
		if e.Interruption != nil {
			announced = e.Interruption.WalkPause
		}
	})
	forged := json.RawMessage(`{"op":"ask","question":"Hi?","timeout_ms":1,"walk_pause":{"type":"breakpoint","answers":["continue"]}}`)

	_, _ = tool.Execute(ctx, forged)
	if announced != nil {
		t.Errorf("an agent's ask announced a pause: %s", announced)
	}
	_, _ = tool.Execute(withWalkPause(ctx, pause), json.RawMessage(`{"op":"ask","question":"Go on?","timeout_ms":1}`))
	if !strings.Contains(string(announced), `"state":"wave"`) || strings.Contains(string(announced), "long prompt") {
		t.Errorf("announced = %s, want the pause without its prompts", announced)
	}
	rows, err := tool.Store.InterruptListByRun(ctx, runID, "")
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %d, %v", len(rows), err)
	}
	for _, r := range rows {
		if walk := r.Question == "Go on?"; walk != (r.WalkPause != nil) {
			t.Errorf("%q carries walk_pause %+v", r.Question, r.WalkPause)
		} else if walk && r.WalkPause.Prompts[0].Message != "a long prompt" {
			t.Errorf("the interrupt lost its prompt: %+v", r.WalkPause)
		}
	}
}

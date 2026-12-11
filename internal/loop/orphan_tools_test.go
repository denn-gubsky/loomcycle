package loop

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

func toolUseTurn(ids ...string) providers.Message {
	m := providers.Message{Role: "assistant", Content: []providers.ContentBlock{providers.DialogueText("let me look")}}
	for _, id := range ids {
		m.Content = append(m.Content, providers.ContentBlock{Type: "tool_use", ToolUseID: id, ToolName: "Agent", ToolInput: json.RawMessage(`{}`)})
	}
	return m
}

func resultTurn(ids ...string) providers.Message {
	m := providers.Message{Role: "user"}
	for _, id := range ids {
		m.Content = append(m.Content, providers.ContentBlock{Type: "tool_result", ToolUseID: id, Text: "real"})
	}
	return m
}

func plainUserTurn(s string) providers.Message {
	return providers.Message{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: s}}}
}

// resultIDs lists the tool_result ids of m, in order.
func resultIDs(m providers.Message) []string {
	var ids []string
	for _, c := range m.Content {
		if c.Type == "tool_result" {
			ids = append(ids, c.ToolUseID)
		}
	}
	return ids
}

func TestAnswerOrphanToolUses_AnswersEveryCallOfACutTurn(t *testing.T) {
	for _, ids := range [][]string{{"tu_1"}, {"tu_1", "tu_2", "tu_3"}} {
		in := []providers.Message{plainUserTurn("go"), toolUseTurn(ids...), plainUserTurn("next")}
		got := answerOrphanToolUses(in)
		if len(got) != 4 {
			t.Fatalf("%d calls: got %d messages, want 4", len(ids), len(got))
		}
		if got[2].Role != "user" || !reflect.DeepEqual(resultIDs(got[2]), ids) {
			t.Fatalf("%d calls: message after the turn = %+v, want results for %v", len(ids), got[2], ids)
		}
		for _, c := range got[2].Content {
			if !c.IsError || c.Text != orphanToolResultText || c.ToolName != "Agent" {
				t.Errorf("synthetic result %+v: want an error naming its tool, with the cancelled text", c)
			}
		}
		// Its own message, never merged into the user's text: the OpenAI
		// driver writes a message's text before its tool messages.
		if len(got[2].Content) != len(ids) || !reflect.DeepEqual(got[3], plainUserTurn("next")) {
			t.Errorf("%d calls: the user's next turn was changed: %+v", len(ids), got[2:])
		}
	}
}

func TestAnswerOrphanToolUses_AnswersATrailingCutTurn(t *testing.T) {
	got := answerOrphanToolUses([]providers.Message{plainUserTurn("go"), toolUseTurn("tu_1", "tu_2")})
	if len(got) != 3 || !reflect.DeepEqual(resultIDs(got[2]), []string{"tu_1", "tu_2"}) {
		t.Fatalf("got %+v, want a results turn for tu_1, tu_2 appended", got)
	}
}

func TestAnswerOrphanToolUses_AddsOnlyTheMissingResultsToAPartialTurn(t *testing.T) {
	partial := resultTurn("tu_2")
	partial.Content = append(partial.Content, providers.ContentBlock{Type: "text", Text: "note"})
	got := answerOrphanToolUses([]providers.Message{plainUserTurn("go"), toolUseTurn("tu_1", "tu_2", "tu_3"), partial})
	if len(got) != 3 {
		t.Fatalf("got %d messages, want 3 (the partial turn completed in place)", len(got))
	}
	if ids := resultIDs(got[2]); !reflect.DeepEqual(ids, []string{"tu_2", "tu_1", "tu_3"}) {
		t.Errorf("results = %v, want the stored one then the missing ones", ids)
	}
	if got[2].Content[0].Text != "real" {
		t.Errorf("the stored result was replaced: %+v", got[2].Content[0])
	}
	if last := got[2].Content[len(got[2].Content)-1]; last.Type != "text" {
		t.Errorf("the turn's text must stay after its results, got %+v", got[2].Content)
	}
	if len(partial.Content) != 2 {
		t.Errorf("the caller's message was modified: %+v", partial.Content)
	}
}

// A history every call of which is answered — including a resumed fan-out
// parent's, whose reconciled envelope the caller appends before the run
// starts — comes back as it was: no call gets a second answer.
func TestAnswerOrphanToolUses_LeavesAnAnsweredHistoryAlone(t *testing.T) {
	in := []providers.Message{
		plainUserTurn("go"), toolUseTurn("tu_1", "tu_2"), resultTurn("tu_1", "tu_2"),
		toolUseTurn("tu_fanout"), resultTurn("tu_fanout"),
	}
	got := answerOrphanToolUses(in)
	if &got[0] != &in[0] || !reflect.DeepEqual(got, in) {
		t.Errorf("an answered history was rebuilt: %+v", got)
	}
}

func TestAnswerOrphanToolUses_RepairsEachCutTurn(t *testing.T) {
	in := []providers.Message{
		plainUserTurn("a"), toolUseTurn("tu_1"), plainUserTurn("b"),
		toolUseTurn("tu_2"), resultTurn("tu_2"),
		plainUserTurn("c"), toolUseTurn("tu_3"),
	}
	got := answerOrphanToolUses(in)
	if len(got) != len(in)+2 {
		t.Fatalf("got %d messages, want %d", len(got), len(in)+2)
	}
	if !reflect.DeepEqual(resultIDs(got[2]), []string{"tu_1"}) || !reflect.DeepEqual(resultIDs(got[len(got)-1]), []string{"tu_3"}) {
		t.Errorf("got %+v", got)
	}
	if !reflect.DeepEqual(got[4:6], in[3:5]) {
		t.Errorf("the answered turn between them changed: %+v", got[4:6])
	}
}

// Run sends the provider the repaired history: PriorMessages rebuilt from a
// transcript cut mid-tool-call, followed by the new user turn.
func TestRun_PriorMessagesWithCutToolTurn_ProviderGetsEveryCallAnswered(t *testing.T) {
	prov := &capturingProvider{id: "llm"}
	prior := []providers.Message{plainUserTurn("go"), toolUseTurn("tu_1", "tu_2")}
	_, err := Run(context.Background(), RunOptions{
		Provider:      prov,
		Model:         "x",
		PriorMessages: prior,
		Segments: []PromptSegment{{Role: "user", Content: []PromptContentBlock{
			{Type: "trusted-text", Text: "continue"},
		}}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	prov.mu.Lock()
	msgs := prov.gotMsgs
	prov.mu.Unlock()
	if len(msgs) != 4 {
		t.Fatalf("provider got %d messages, want 4: %+v", len(msgs), msgs)
	}
	if !reflect.DeepEqual(resultIDs(msgs[2]), []string{"tu_1", "tu_2"}) {
		t.Errorf("message after the cut turn = %+v, want results for tu_1, tu_2", msgs[2])
	}
	if msgs[3].Role != "user" || len(resultIDs(msgs[3])) != 0 {
		t.Errorf("the new turn = %+v, want the user's text", msgs[3])
	}
	if len(prior) != 2 {
		t.Errorf("the caller's PriorMessages were modified")
	}
}

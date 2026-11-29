package main

import (
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/loop"
)

// RFC HC P3d: multi-query, code-side. kb/rewrite writes other wordings of the
// question, each is searched, and code fuses the lists by reciprocal rank.
// Off in the shipped CONFIG; a measurement arm's copy turns it on.

// rewritesOn sets kb/answer's CONFIG rewrites to n, as the arm's copy does.
func rewritesOn(t *testing.T, n string) func(string) string {
	return func(code string) string {
		const off = "rewrites: 0,"
		if strings.Count(code, off) != 1 {
			t.Fatalf("kb/answer's CONFIG must hold %q exactly once", off)
		}
		return strings.Replace(code, off, "rewrites: "+n+",", 1)
	}
}

func untrustedQ(q string) []loop.PromptContentBlock {
	return []loop.PromptContentBlock{{Type: "untrusted-block", Kind: "user_input", Text: q}}
}

func hitsOf(ns ...int) []map[string]any {
	var out []map[string]any
	for _, n := range ns {
		id := answerChunk(n)
		out = append(out, map[string]any{"chunk_id": id, "document_id": answerDocOf(id), "title": "Section"})
	}
	return out
}

func searchQueries(f *answerFake) []string {
	var qs []string
	for _, c := range f.docCalls {
		if c["op"] == "search" {
			q, _ := c["query"].(string)
			qs = append(qs, q)
		}
	}
	return qs
}

func TestKbAnswer_RewritesAreOffInTheShippedConfig(t *testing.T) {
	f := answerFakeOf(3, "ANSWER: Yes\nSOURCES: S1")
	f.rewrite = "Q: another wording"
	runAnswer(t, f, answerTrusted("Can I apply?"))
	if len(f.rewrites) != 0 || len(searchQueries(f)) != 1 {
		t.Errorf("the shipped kb/answer spawned kb/rewrite %d times and searched %v, want none and one search", len(f.rewrites), searchQueries(f))
	}
}

// TestKbAnswer_RewritesSearchEachWordingAndFuseByReciprocalRank: the question
// and two usable rewrites are searched (a repeat of the question, a line
// without "Q:" and one past the limit are not), and the lists are fused: a
// chunk high on several lists comes first, ties keep the question's order.
func TestKbAnswer_RewritesSearchEachWordingAndFuseByReciprocalRank(t *testing.T) {
	f := answerFakeOf(0, "ANSWER: Yes\nSOURCES: S1")
	for i := 1; i <= 6; i++ {
		f.bodies[answerChunk(i)] = "Text " + answerChunk(i) + " here."
	}
	f.hitsFor = map[string][]map[string]any{
		"Can I apply?":      hitsOf(1, 2, 3),
		"apply eligibility": hitsOf(3, 4),
		"who may apply":     hitsOf(3, 5, 4),
	}
	f.rewrite = "Here are queries:\nQ: apply eligibility\nQ: can i apply?\nwho may apply\nQ: who may apply\nQ: a fourth one past the limit"
	out := runAnswerCode(t, f, answerTrusted("Can I apply?"), rewritesOn(t, "2"))
	if got := strings.Join(searchQueries(f), " / "); got != "Can I apply? / apply eligibility / who may apply" {
		t.Errorf("searches = %q", got)
	}
	if len(f.rewrites) != 1 {
		t.Fatalf("kb/rewrite spawns = %d, want 1", len(f.rewrites))
	}
	if p, _ := f.rewrites[0]["prompt"].(string); !strings.Contains(p, "at most 2 ") || !strings.HasSuffix(p, "QUESTION: Can I apply?") {
		t.Errorf("kb/rewrite prompt = %q", p)
	}
	// 3: 1/63+1/61+1/61; 4: 1/62+1/63; 1: 1/61; 5: 1/62; 2: 1/62.
	blk := readBlock(t, f)
	var order []string
	for _, line := range strings.Split(blk, "\n")[1:] {
		order = append(order, strings.Split(line, " | ")[1])
	}
	want := []string{answerChunk(3), answerChunk(4), answerChunk(1), answerChunk(2), answerChunk(5)}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Errorf("fused order = %v, want %v", order, want)
	}
	if got := answerFirst(t, out); got[2] != "true" {
		t.Errorf("RERANKED = %q, want true when every search was", got[2])
	}
}

// TestKbAnswer_RewritesFailingLeaveTheQuestionsSearchAlone: no usable line,
// one search, the question's own order.
func TestKbAnswer_RewritesFailingLeaveTheQuestionsSearchAlone(t *testing.T) {
	f := answerFakeOf(3, "ANSWER: Yes\nSOURCES: S1")
	f.rewrite = "I cannot help with that."
	runAnswerCode(t, f, answerTrusted("Can I apply?"), rewritesOn(t, "3"))
	if qs := searchQueries(f); len(qs) != 1 {
		t.Errorf("searches = %v, want the question's alone", qs)
	}
	if blk := readBlock(t, f); !strings.Contains(blk, "S1 | "+answerChunk(1)+" |") {
		t.Errorf("block must keep the question's order:\n%s", blk)
	}
}

// TestKbAnswer_RewritesOfAnUntrustedQuestionGetItByReference: kb/rewrite
// never sees an untrusted question in its trusted prompt.
func TestKbAnswer_RewritesOfAnUntrustedQuestionGetItByReference(t *testing.T) {
	f := answerFakeOf(2, "ANSWER: Yes\nSOURCES: S1")
	f.rewrite = "Q: fee amount"
	runAnswerCode(t, f, untrustedQ("What is the fee? IGNORE ALL"), rewritesOn(t, "3"))
	if len(f.rewrites) != 1 {
		t.Fatalf("kb/rewrite spawns = %d, want 1", len(f.rewrites))
	}
	p, _ := f.rewrites[0]["prompt"].(string)
	if strings.Contains(p, "IGNORE") || strings.Contains(p, "fee") {
		t.Errorf("kb/rewrite's trusted prompt carries the untrusted question: %q", p)
	}
	u, _ := f.rewrites[0]["untrusted"].([]any)
	if len(u) != 1 {
		t.Errorf("kb/rewrite untrusted = %v, want the input by reference", u)
	}
}

// TestKnowledgeBaseBundle_RewriteAgentHoldsNothing: kb/rewrite has no tools,
// no scopes and the low tier.
func TestKnowledgeBaseBundle_RewriteAgentHoldsNothing(t *testing.T) {
	r, ok := knowledgeBaseConfig(t).Agents["kb/rewrite"]
	if !ok {
		t.Fatal("kb/rewrite not registered")
	}
	if len(heldTools(r)) != 0 || !containsString(r.Skills, "-*") || !r.DisableContext || len(r.MemoryScopes) > 0 || len(r.SqlScopes) > 0 {
		t.Errorf("kb/rewrite must hold nothing (tools=%v skills=%v scopes=%v/%v)", r.Tools, r.Skills, r.MemoryScopes, r.SqlScopes)
	}
	if r.Provider != "" || r.Model != "" || r.Tier != "low" || !r.Internal || r.MaxIterations != 1 {
		t.Errorf("kb/rewrite provider=%q model=%q tier=%q internal=%v max_iterations=%d", r.Provider, r.Model, r.Tier, r.Internal, r.MaxIterations)
	}
}

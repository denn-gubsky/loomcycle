package builtin

import (
	"context"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// RFC GQ P7.4b — run_questions on the ontology's writes: the run before the write, the
// run after it, and the questions that stopped passing.

func questionRun(results map[string]string, order ...string) connector.OntologyQuestionsRun {
	run := connector.OntologyQuestionsRun{Questions: []connector.OntologyQuestionResult{}}
	for _, id := range order {
		run.Questions = append(run.Questions, connector.OntologyQuestionResult{ChunkID: id, Question: "q " + id, Result: results[id]})
	}
	return run
}

// TestCompareOntologyQuestions_ListsWhatPassedBeforeAndNotAfter: a question that passed
// before and fails, is unresolved, was not run or is gone after is listed with its result
// after; one that still passes, or did not pass before, is not.
func TestCompareOntologyQuestions_ListsWhatPassedBeforeAndNotAfter(t *testing.T) {
	pass, fail := connector.OntologyQuestionPass, connector.OntologyQuestionFail
	before := questionRun(map[string]string{"a": pass, "b": pass, "c": pass, "d": pass, "e": pass, "f": fail},
		"a", "b", "c", "d", "e", "f")
	after := questionRun(map[string]string{"a": pass, "b": fail, "c": connector.OntologyQuestionUnresolved,
		"d": connector.OntologyQuestionNotRun, "f": pass}, "a", "b", "c", "d", "f")
	got := CompareOntologyQuestions(before, after, nil, false)
	want := []connector.OntologyQuestionChange{
		{ChunkID: "b", Question: "q b", Result: fail},
		{ChunkID: "c", Question: "q c", Result: connector.OntologyQuestionUnresolved},
		{ChunkID: "d", Question: "q d", Result: connector.OntologyQuestionNotRun},
		{ChunkID: "e", Question: "q e", Result: connector.OntologyQuestionAbsent},
	}
	if len(got.StoppedPassing) != len(want) {
		t.Fatalf("stopped_passing = %+v, want %+v", got.StoppedPassing, want)
	}
	for i := range want {
		if got.StoppedPassing[i] != want[i] {
			t.Errorf("stopped_passing[%d] = %+v, want %+v", i, got.StoppedPassing[i], want[i])
		}
	}
	if got.After == nil || len(got.After.Questions) != 5 || got.Unavailable != "" || got.Note != "" {
		t.Errorf("compare = %+v, want the after run, no unavailable and no note", got)
	}
}

// TestCompareOntologyQuestions_FailedRunAfterListsNothing: a run after the write that
// failed leaves no after and lists nothing, saying why, so a run that did not happen
// never reads as one that found every question still passing.
func TestCompareOntologyQuestions_FailedRunAfterListsNothing(t *testing.T) {
	before := questionRun(map[string]string{"a": connector.OntologyQuestionPass}, "a")
	got := CompareOntologyQuestions(before, connector.OntologyQuestionsRun{}, errors.New("store down"), true)
	if got.After != nil || got.StoppedPassing == nil || len(got.StoppedPassing) != 0 || got.Unavailable == "" {
		t.Errorf("compare = %+v, want no after, an empty list and unavailable", got)
	}
	if got.Note != questionsAfterJobNote || len(got.Before.Questions) != 1 {
		t.Errorf("compare = %+v, want the before kept and the job note", got)
	}
}

// TestOntologyQuestionsAfter_SeesTheWriteBetweenTheRuns: the run before passes, a write
// removes the expected document, and the run after it answers the question unresolved,
// listed as stopped passing. Both tiers.
func TestOntologyQuestionsAfter_SeesTheWriteBetweenTheRuns(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r3"))
		ids := f.ranked(3)
		before, err := d.RunOntologyQuestions(f.ctx)
		if err != nil {
			t.Fatalf("run before: %v", err)
		}
		if q := questionResult(t, &before, "Alpha beta"); q.Result != connector.OntologyQuestionPass {
			t.Fatalf("before = %+v, want pass", q)
		}
		f.exec(map[string]any{"op": "delete_document", "scope": "tenant", "id": ids[2]})

		got := d.OntologyQuestionsAfter(f.ctx, before)
		if got.After == nil {
			t.Fatalf("no after: %+v", got)
		}
		if q := questionResult(t, got.After, "Alpha beta"); q.Result != connector.OntologyQuestionUnresolved {
			t.Errorf("after = %+v, want unresolved", q)
		}
		if len(got.StoppedPassing) != 1 || got.StoppedPassing[0].Question != "Alpha beta" ||
			got.StoppedPassing[0].Result != connector.OntologyQuestionUnresolved {
			t.Errorf("stopped_passing = %+v, want the question, unresolved", got.StoppedPassing)
		}
		if got.Note != "" {
			t.Errorf("note = %q with no job", got.Note)
		}
	})
}

// TestOntologyQuestionsAfter_UnfinishedJobIsNamedInTheNote: when an ontology job is
// unfinished once the write returned, the note says the run after shows the state before
// the job's remaining work. Both tiers.
func TestOntologyQuestionsAfter_UnfinishedJobIsNamedInTheNote(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r1"))
		f.ranked(1)
		before, err := d.RunOntologyQuestions(f.ctx)
		if err != nil {
			t.Fatalf("run before: %v", err)
		}
		if err := d.createRenameJob(f.ctx, mustTenantKey(t, d, f.ctx),
			&renameJobStart{entry: f.entry("Memo"), from: []string{"Memo"}, to: "Note"}); err != nil {
			t.Fatalf("job: %v", err)
		}
		got := d.OntologyQuestionsAfter(f.ctx, before)
		if got.Note != questionsAfterJobNote || got.After == nil || len(got.StoppedPassing) != 0 {
			t.Errorf("compare = %+v, want the job note, an after and nothing stopped", got)
		}
	})
}

// TestRunOntologyQuestions_CountsNoChangeAndStoresNothing: the run of the ontology as it
// stands answers every question with nothing out of force and no note, and leaves the
// plan fingerprint as it was.
func TestRunOntologyQuestions_CountsNoChangeAndStoresNothing(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r1"))
		f.ranked(2)
		fp := func() string {
			res, err := d.PlanOntologyWith(f.ctx, nil, PlanOntologyOptions{RunQuestions: true})
			if err != nil {
				t.Fatalf("plan: %v", err)
			}
			return res.Fingerprint
		}
		was := fp()
		run, err := d.RunOntologyQuestions(f.ctx)
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		q := questionResult(t, &run, "Alpha beta")
		if q.Result != connector.OntologyQuestionPass || q.OutOfForce || q.WouldFail || run.Note != "" || !run.Complete {
			t.Errorf("run = %+v, want a pass with nothing out of force", run)
		}
		if now := fp(); now != was {
			t.Errorf("fingerprint moved from %s to %s", was, now)
		}
	})
}

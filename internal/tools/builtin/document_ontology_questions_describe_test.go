package builtin

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC GQ P7.3 — describe_ontology with_questions: the operator plane reads the parsed
// questions; a run and a member are refused; without the flag nothing of them shows.

func (f changeFixture) describe(ctx context.Context, v map[string]any) (map[string]any, tools.Result) {
	f.t.Helper()
	v["op"], v["scope"] = "describe_ontology", "tenant"
	return f.do(ctx, v)
}

// questionSectionWithIssue adds a proposed chunk under the Questions section, which the
// reader reports as a section issue (QuestionIssues), filed by the operator.
func (f changeFixture) questionSectionWithIssue() {
	f.t.Helper()
	read := f.read()
	f.must(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": read.DocumentID,
		"parent_id": read.SectionChunks[memrank.SectionQuestions], "title": "Is this proposed?",
		"body": "@expect key policy:proposed", "status": memrank.OntologyStatusProposed})
	if len(f.read().QuestionIssues) == 0 {
		f.t.Fatal("premise: a proposed chunk under the section should be a section issue")
	}
}

func TestDescribeOntology_WithQuestionsOnTheOperatorPlaneListsThem(t *testing.T) {
	f := newQuestionsFixture(t)
	f.questionSectionWithIssue()
	out, r := f.describe(f.ctx, map[string]any{"with_questions": true})
	if r.IsError {
		t.Fatalf("describe_ontology with_questions as the operator: %s", refusalText(r))
	}
	var got struct {
		Sections       []string                   `json:"sections"`
		Questions      []memrank.OntologyQuestion `json:"questions"`
		QuestionIssues []string                   `json:"question_issues"`
		Issues         []string                   `json:"issues"`
	}
	b, _ := json.Marshal(out)
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	read := f.read()
	if !reflect.DeepEqual(got.Questions, read.Questions) || len(got.Questions) != 4 {
		t.Fatalf("questions = %+v\nwant the read's %+v", got.Questions, read.Questions)
	}
	q := got.Questions[0]
	if q.Question != "Which document sets the retention period?" || q.ChunkID == "" ||
		!reflect.DeepEqual(q.Groups, []string{"Retention"}) || len(q.Sources) != 2 {
		t.Errorf("first question = %+v", q)
	}
	empty := false
	for _, q := range got.Questions {
		if q.Question == "Nobody wrote the sources yet" {
			empty = strings.Contains(strings.Join(q.Issues, "; "), memrank.IssueQuestionNeedsExpect)
		}
	}
	if !empty {
		t.Errorf("the question with no @expect does not carry its issue: %+v", got.Questions)
	}
	if !reflect.DeepEqual(got.QuestionIssues, read.QuestionIssues) {
		t.Errorf("question_issues = %v, want %v", got.QuestionIssues, read.QuestionIssues)
	}
	if !hasSection(got.Sections, memrank.SectionQuestions) {
		t.Errorf("sections = %v, want questions listed with the flag", got.Sections)
	}
	for _, iss := range got.Issues {
		for _, qi := range read.QuestionIssues {
			if iss == qi {
				t.Errorf("a question issue is in the document's issues: %q", iss)
			}
		}
	}
}

func TestDescribeOntology_WithQuestionsFromARunIsRefused(t *testing.T) {
	f := newQuestionsFixture(t)
	member := tools.WithCallerTier(f.ctx, tools.TierMember)
	for name, ctx := range map[string]context.Context{"run": f.runCtx(), "operator's tier in a run": inRunCtx(f.ctx), "member": member} {
		_, r := f.describe(ctx, map[string]any{"with_questions": true})
		if !r.IsError || r.Error == nil || r.Error.Category != tools.CategoryPermission {
			t.Errorf("%s: describe_ontology with_questions = %q (error %v), want a permission refusal", name, refusalText(r), r.IsError)
			continue
		}
		if strings.Contains(r.Text, "retention period") || strings.Contains(r.Text, "policy:") {
			t.Errorf("%s: the refusal names a question: %s", name, r.Text)
		}
	}
	if _, r := f.describe(f.ctx, map[string]any{"with_questions": true, "scheme": "topics"}); !r.IsError ||
		r.Error == nil || r.Error.Category != tools.CategoryValidation {
		t.Errorf("with_questions on a scheme page = %q, want a validation refusal", refusalText(r))
	}
}

// TestDescribeOntology_WithoutTheFlagListsNoQuestionsSectionOrIssue: without the flag the
// answer is the flagged one less exactly questions, question_issues and the section's
// name — for the operator and for a run alike.
func TestDescribeOntology_WithoutTheFlagListsNoQuestionsSectionOrIssue(t *testing.T) {
	f := newQuestionsFixture(t)
	f.questionSectionWithIssue()
	with, r := f.describe(f.ctx, map[string]any{"with_questions": true})
	if r.IsError {
		t.Fatalf("with_questions: %s", refusalText(r))
	}
	delete(with, "questions")
	delete(with, "question_issues")
	var sections []any
	for _, s := range with["sections"].([]any) {
		if s != memrank.SectionQuestions {
			sections = append(sections, s)
		}
	}
	with["sections"] = sections

	for name, ctx := range map[string]context.Context{"operator": f.ctx, "run": f.runCtx()} {
		out, r := f.describe(ctx, map[string]any{})
		if r.IsError {
			t.Fatalf("%s: describe_ontology: %s", name, refusalText(r))
		}
		for _, s := range []string{"retention period", "reporting duty", "Nobody wrote", "Is this proposed?",
			memrank.IssueQuestionNeedsExpect, `"questions"`, `"question_issues"`} {
			if strings.Contains(r.Text, s) {
				t.Errorf("%s: the answer without the flag contains %q", name, s)
			}
		}
		if name == "operator" && !reflect.DeepEqual(out, with) {
			t.Errorf("the answer without the flag differs from the flagged one beyond the questions:\nwithout %v\nwith    %v", out, with)
		}
	}
}

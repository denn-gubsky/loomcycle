package http

// ontology_questions_compare.go — run_questions on the two ontology writes (RFC GQ
// P7.4b, owner ruling Q2): accepting a proposal and rolling back to a release run the
// competency questions immediately before the write and again once it returned, and
// answer both with the questions that stopped passing.
//
// WHERE THE RUNS GO. Outside the write: the run before is taken before the accept or the
// rollback is called, and the run after once it returned, each with the questions' own
// 20-second budget. So the search time never counts against the write's plan budget, and
// the rollback's per-tenant lock is never held across a search. The cost: a write by
// someone else may land between the run before and the write. Nothing is stored.
//
// A REFUSED WRITE ANSWERS NO RUN. The run before is dropped and no run after is taken
// when the write is refused or goes only part of the way: a comparison of a write that
// did not happen would read as a write that broke nothing.

import (
	"context"
	"log/slog"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// ontologyQuestionsAround carries the run before a write; before is nil when the
// request did not ask for run_questions.
type ontologyQuestionsAround struct {
	before *connector.OntologyQuestionsRun
}

// ontologyQuestionsBefore runs the questions before a write when asked. A run that
// fails refuses the write (nothing has been written): the caller asked to see what the
// write changes, and a write made without the run before could not show it.
func (s *Server) ontologyQuestionsBefore(ctx context.Context, doc *builtin.Document, dctx context.Context, tenant string,
	asked bool) (ontologyQuestionsAround, error) {
	if !asked {
		return ontologyQuestionsAround{}, nil
	}
	run, err := doc.RunOntologyQuestions(dctx)
	if err != nil {
		if connector.OntologyPlanCode(err) != "" {
			return ontologyQuestionsAround{}, err
		}
		// A store fault's text can carry a path or a DSN: logged, not returned.
		slog.ErrorContext(ctx, "ontology questions: the run before the write failed", "tenant", tenant, "err", err)
		return ontologyQuestionsAround{}, connector.WithMessage(connector.ErrOntologyPlanUnavailable,
			"the competency questions could not be run before the write, so nothing was written; see the server log")
	}
	return ontologyQuestionsAround{before: &run}, nil
}

// after runs the questions again once the write returned and compares; nil when the
// request did not ask. A failure here leaves the write as made: the answer has no
// after, and says why.
func (q ontologyQuestionsAround) after(dctx context.Context, doc *builtin.Document) *connector.OntologyQuestionsCompare {
	if q.before == nil {
		return nil
	}
	c := doc.OntologyQuestionsAfter(dctx, *q.before)
	return &c
}

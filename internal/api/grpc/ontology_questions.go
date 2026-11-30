// ontology_questions.go — the competency questions block on the gRPC wire (RFC GQ
// P7.4, P7.4b): the run (HTTP's `questions` object) and the before-and-after
// comparison an ontology write answers with run_questions. The run's shape is
// shared, so the plan's questions (P7.5) map through questionsRunToProto too.
package grpc

import (
	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

func questionsRunToProto(r *connector.OntologyQuestionsRun) *loomcyclepb.OntologyQuestionsRun {
	if r == nil {
		return nil
	}
	out := &loomcyclepb.OntologyQuestionsRun{
		Ran: int32(r.Ran), Pass: int32(r.Pass), Fail: int32(r.Fail), Unresolved: int32(r.Unresolved), NotRun: int32(r.NotRun),
		Complete: r.Complete, TopDocuments: int32(r.TopDocuments), Backend: r.Backend, Unavailable: r.Unavailable,
		Issues: r.Issues, Note: r.Note,
	}
	for _, q := range r.Questions {
		pq := &loomcyclepb.OntologyQuestionResult{ChunkId: q.ChunkID, Question: q.Question, Groups: q.Groups, Result: q.Result,
			OutOfForce: q.OutOfForce, WouldFail: q.WouldFail}
		for _, s := range q.Sources {
			pq.Sources = append(pq.Sources, &loomcyclepb.OntologyQuestionSource{Form: s.Form, Value: s.Value, DocumentId: s.DocumentID,
				Rank: int32(s.Rank), Issue: s.Issue, OutOfForce: s.OutOfForce})
		}
		out.Questions = append(out.Questions, pq)
	}
	return out
}

func questionsCompareToProto(c *connector.OntologyQuestionsCompare) *loomcyclepb.OntologyQuestionsCompare {
	if c == nil {
		return nil
	}
	out := &loomcyclepb.OntologyQuestionsCompare{Before: questionsRunToProto(&c.Before), After: questionsRunToProto(c.After),
		Unavailable: c.Unavailable, Note: c.Note}
	for _, q := range c.StoppedPassing {
		out.StoppedPassing = append(out.StoppedPassing, &loomcyclepb.OntologyQuestionChange{ChunkId: q.ChunkID, Question: q.Question, Result: q.Result})
	}
	return out
}

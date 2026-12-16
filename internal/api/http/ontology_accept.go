package http

// ontology_accept.go — accepting a change or retire proposal (RFC GQ P4.2) on every
// transport (P7.5): the connector method the gRPC AcceptOntologyChange RPC and the MCP
// ontology tool's op=accept go through, and the write it shares with POST
// /v1/_ontology/proposals.
//
// The HTTP route stays the general one: it accepts or rejects a proposal of any kind
// and answers with the ontology's whole state. Its change-proposal branch and this
// method make the same write through applyChangeAccept and name its refusals through
// changeAcceptRefusal, so no transport can differ from another in what an accept
// writes, records, refuses or runs. The other transports take change, retire and
// scheme proposals (a scheme through AcceptSchemeProposal, as the route's scheme branch,
// RFC HU P6): an add or a subject proposal accepts differently, and its answer is the
// ontology's state, which only HTTP returns.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// applyChangeAccept makes the write of a change accept and, once it applied, records it
// and takes the questions run after it (q.after; nil when none was asked). A refused or
// partial accept answers no run, and its error is changeAcceptRefusal's.
func (s *Server) applyChangeAccept(ctx context.Context, doc *builtin.Document, dctx context.Context,
	tenant, chunkID, planFingerprint string, q ontologyQuestionsAround) (builtin.ChangeAcceptReport, *connector.OntologyQuestionsCompare, error) {
	_, rep, err := doc.AcceptChangeProposal(dctx, "tenant", chunkID, planFingerprint)
	if err != nil {
		return rep, nil, s.changeAcceptRefusal(ctx, tenant, rep, err)
	}
	s.recordOntologyChange(ctx, tenant, rep)
	return rep, q.after(dctx, doc), nil
}

// changeAcceptRefusal names a change accept that did not complete as an
// *connector.OntologyAcceptRefusal: a refusal that wrote nothing, or a write that went
// part of the way (recorded, with what was applied). Anything else is returned as it
// came, after recording it when something was applied (the proposal's removal failed
// after the change was written).
func (s *Server) changeAcceptRefusal(ctx context.Context, tenant string, rep builtin.ChangeAcceptReport, err error) error {
	refuse := func(code string) error {
		return &connector.OntologyAcceptRefusal{Code: code, Message: err.Error()}
	}
	var planRefusal *builtin.ChangePlanRefusal
	switch {
	case errors.Is(err, builtin.ErrChangePartiallyApplied):
		s.recordOntologyChange(ctx, tenant, rep)
		return &connector.OntologyAcceptRefusal{Code: connector.AcceptPartiallyApplied, Message: err.Error(), Applied: rep.Applied}
	case errors.As(err, &planRefusal):
		return &connector.OntologyAcceptRefusal{Code: planRefusal.Code, Message: planRefusal.Message, Fingerprint: planRefusal.Fingerprint}
	case errors.Is(err, builtin.ErrChangeProposalInvalid):
		return refuse(connector.AcceptInvalid)
	case errors.Is(err, builtin.ErrChangeEntryLocked):
		return refuse(connector.AcceptEntryLocked)
	case errors.Is(err, builtin.ErrChangeRenameJobPending):
		return refuse(connector.AcceptRenameJobPending)
	case errors.Is(err, builtin.ErrChangeTargetChanged):
		return refuse(connector.AcceptTargetChanged)
	case len(rep.Applied) > 0:
		s.recordOntologyChange(ctx, tenant, rep)
	}
	// The error itself is not logged: CodeQL traces config secrets into Document
	// errors (go/clear-text-logging, alert 445). The HTTP route answers its text.
	slog.ErrorContext(ctx, "ontology change accept failed", "tenant", tenant, "proposal", rep.Proposal,
		"applied", rep.Applied)
	return err
}

// AcceptOntologyChange implements connector.Connector. The caller is checked HERE, not
// only at the route: accepting rewrites the tenant's vocabulary, the operator's
// decision. The checks before the write are the HTTP route's — a proposal of this
// tenant's ontology, still open — plus that it is a change or retire proposal.
func (s *Server) AcceptOntologyChange(ctx context.Context, req connector.AcceptOntologyChangeRequest) (connector.AcceptOntologyChangeResult, error) {
	var out connector.AcceptOntologyChangeResult
	if !subjectOperator(ctx) {
		return out, connector.WithMessage(connector.ErrOntologyPlanForbidden, "accepting an ontology proposal is for an admin or a tenant operator")
	}
	chunkID := strings.TrimSpace(req.ChunkID)
	if chunkID == "" {
		return out, connector.WithMessage(connector.ErrOntologyPlanInvalid, "chunk_id is required: the change or retire proposal's chunk id")
	}
	if s.store == nil || s.sqlMem == nil {
		return out, connector.WithMessage(connector.ErrOntologyPlanUnavailable, "the ontology needs SQL Memory; none is configured")
	}
	tenant := s.adminFocusedTenant(ctx, req.Tenant)
	out.Tenant = tenant
	mi := memInject{Tenant: tenant}
	s.ensureOntologyDoc(ctx, mi)
	doc, dctx := s.ontologyDocument(), s.ontologyDocCtx(ctx, mi)

	read, err := doc.OntologyTermsFromTree(dctx, "tenant", meminject.OntologyPath)
	if err != nil {
		// A store fault's text can carry a path or a DSN: logged, not returned.
		slog.ErrorContext(ctx, "ontology accept: the ontology could not be read", "tenant", tenant, "err", err)
		return out, connector.WithMessage(connector.ErrOntologyPlanUnavailable, "the ontology could not be read; see the server log")
	}
	var target *meminject.OntologyProposal
	for i := range read.Proposals {
		if read.Proposals[i].ChunkID == chunkID {
			target = &read.Proposals[i]
			break
		}
	}
	if target == nil {
		return out, &connector.OntologyAcceptRefusal{Code: connector.AcceptNotAProposal,
			Message: "no proposal with that chunk_id in this tenant's ontology"}
	}
	if target.Status != meminject.OntologyStatusProposed {
		return out, &connector.OntologyAcceptRefusal{Code: connector.AcceptNotPending,
			Message: fmt.Sprintf("that entity is %q, not %q — clear its status in the document editor if you meant to restore it",
				target.Status, meminject.OntologyStatusProposed)}
	}
	// Asked of the stored fields as well as the read, as the route asks, so a mark that
	// no longer decodes is still a change proposal, refused as invalid by the accept.
	marked, err := doc.ChangeProposalMarked(dctx, "tenant", chunkID)
	if err != nil {
		slog.ErrorContext(ctx, "ontology accept: the proposal could not be read", "tenant", tenant, "proposal", chunkID, "err", err)
		return out, err
	}
	scheme := false
	if !marked && target.Change == nil {
		// Asked before the questions run, so a refused kind runs none.
		if scheme, err = doc.SchemeProposalMarked(dctx, "tenant", chunkID); err != nil {
			slog.ErrorContext(ctx, "ontology accept: the proposal could not be read", "tenant", tenant, "proposal", chunkID, "err", err)
			return out, err
		}
		if !scheme {
			return out, notAChangeRefusal()
		}
	}
	// run_questions (RFC GQ P7.4b): the run before is taken outside the accept, so its
	// searches never count against the accept's plan budget nor hold its lock.
	q, err := s.ontologyQuestionsBefore(ctx, doc, dctx, tenant, req.RunQuestions)
	if err != nil {
		return out, err
	}
	if scheme {
		// The route's scheme branch (ontology_proposals.go), the same write and refusals.
		handled, rep, err := doc.AcceptSchemeProposal(dctx, "tenant", chunkID, req.Margins)
		switch {
		case handled && errors.Is(err, builtin.ErrSchemeProposalInvalid):
			return out, &connector.OntologyAcceptRefusal{Code: connector.AcceptInvalid, Message: err.Error()}
		case err != nil:
			// The error itself is not logged, for the reason changeAcceptRefusal gives.
			slog.ErrorContext(ctx, "ontology scheme accept failed", "tenant", tenant, "proposal", chunkID)
			return out, err
		case !handled:
			return out, notAChangeRefusal()
		}
		out.SchemeAccepted, out.QuestionsRun = &rep, q.after(dctx, doc)
		return out, nil
	}
	rep, questions, err := s.applyChangeAccept(ctx, doc, dctx, tenant, chunkID, req.PlanFingerprint, q)
	if err != nil {
		return out, err
	}
	out.ChangeAccepted, out.QuestionsRun = &rep, questions
	return out, nil
}

// acceptMargins is the route's margins as the accept takes them: a null margin turns
// its level off, as a negative one does (node_stats assign's rule).
func acceptMargins(in map[string]*float64) map[string]float64 {
	if in == nil {
		return nil
	}
	out := make(map[string]float64, len(in))
	for k, m := range in {
		if m == nil {
			out[k] = -1
		} else {
			out[k] = *m
		}
	}
	return out
}

func notAChangeRefusal() error {
	return &connector.OntologyAcceptRefusal{Code: connector.AcceptNotAChange,
		Message: "that proposal is not a change, retire or scheme proposal; accept it with POST /v1/_ontology/proposals"}
}

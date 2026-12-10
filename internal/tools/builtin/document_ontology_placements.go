package builtin

// document_ontology_placements.go — place documents under a scheme's concepts in bulk
// (RFC HU P3): add, remove and move a document's placements in one scheme, up to 500
// changes a call, with a dry run. POST /v1/_ontology/placements and its MCP, gRPC, TS
// and Python twins all call OntologyPlacements, so they cannot place differently.
//
// A PLACEMENT IS A `subject` STATEMENT from a document to a concept, as the tree, the
// counts and search's concept filter read it (conceptMembership). Nothing new is stored:
// an add is the ordinary link_chunks from the document's root, a remove the ordinary
// expiry or rejection, so every reader and the review queue see what they always saw.
//
// WHO. An operator (off the run plane, on the operator plane) asserts and removes. Inside
// a run only an agent granted statement_methods: rule may call it, and it may only add,
// each add filed as a proposal (method rule:placements) for an operator to rule on: a run
// never asserts a placement nor takes one away. Anyone else is refused the whole call.
//
// EACH CHANGE IS INDEPENDENT. A change that cannot be made is refused with a reason and
// the others go on. A dry run reads the same state and answers the same outcomes without
// writing. The answer carries ids, tags and outcomes, never a title or a body.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// PlacementsMaxChanges bounds one call.
const PlacementsMaxChanges = 500

// placementsOp names the op in access-control refusals and the change feed.
const placementsOp = "placements"

// placementsMethod is the method of a placement a run files (always a proposal).
const placementsMethod = "rule:placements"

// placementRemovedReason is the reason a removed placement carries: the expiry's
// judge_reason, or a rejected proposal's.
const placementRemovedReason = "removed"

// The outcomes of one change.
const (
	PlacementAdded    = "added"
	PlacementAccepted = "accepted"
	PlacementProposed = "proposed"
	PlacementMoved    = "moved"
	PlacementRemoved  = "removed"
	PlacementRejected = "rejected"
	PlacementExists   = "exists"
	PlacementAbsent   = "absent"
	PlacementRefused  = "refused"
)

// Why a change was refused.
const (
	PlacementReasonInvalid      = "invalid"
	PlacementReasonNotFound     = "not_found"
	PlacementReasonForbidden    = "forbidden"
	PlacementReasonNotProjected = "not_projected"
	PlacementReasonRetired      = "retired"
	PlacementReasonRunPlane     = "run_plane"
	// PlacementReasonRejected: a run proposing a placement an operator rejected.
	PlacementReasonRejected = "statement_rejected"
	// PlacementReasonWriteRefused: the statement write refused it for a reason none of
	// the above names; Detail says which.
	PlacementReasonWriteRefused = "write_refused"
)

// OntologyPlacements' whole-call refusals beyond the scheme page's
// (ErrSchemeNotInForce, ErrSchemeReadPartial). Callers map them to their own shapes.
var (
	ErrPlacementsInvalid   = errors.New("invalid placements request")
	ErrPlacementsForbidden = errors.New("permission")
)

// PlacementChange is one change: add, remove, or both (a move). A concept is named by
// its chunk id or its tag.
type PlacementChange struct {
	DocumentID string
	Add        string
	Remove     string
}

// PlacementsRequest asks for changes to the placements of scheme Scheme.
type PlacementsRequest struct {
	Scheme  string
	Changes []PlacementChange
	DryRun  bool
}

// PlacementOutcome is what came of one change, in the request's order.
type PlacementOutcome struct {
	Index      int    `json:"index"`
	DocumentID string `json:"document_id"`
	// Add and Remove are the concepts as the change named them.
	Add     string `json:"add,omitempty"`
	Remove  string `json:"remove,omitempty"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
	// Detail says why a write refused it (reason write_refused only).
	Detail string `json:"detail,omitempty"`
	// AddOutcome and RemoveOutcome are a move's two halves.
	AddOutcome    string `json:"add_outcome,omitempty"`
	RemoveOutcome string `json:"remove_outcome,omitempty"`
	// StatementID is the placement the add made, accepted, filed or found.
	StatementID string `json:"statement_id,omitempty"`
}

// Placements is the answer: each change's outcome and the counts by outcome.
type Placements struct {
	Scheme  string             `json:"scheme"`
	DryRun  bool               `json:"dry_run"`
	Results []PlacementOutcome `json:"results"`
	Counts  map[string]int     `json:"counts"`
}

// Wrote reports whether any change wrote (never on a dry run).
func (p Placements) Wrote() bool {
	if p.DryRun {
		return false
	}
	for _, o := range []string{PlacementAdded, PlacementAccepted, PlacementProposed, PlacementMoved, PlacementRemoved, PlacementRejected} {
		if p.Counts[o] > 0 {
			return true
		}
	}
	return false
}

// placementsCall is one call's resolved state, shared by its changes.
type placementsCall struct {
	d         *Document
	key       sqlmem.ScopeKey
	mscope    store.MemoryScope
	acl       *docACL
	run       bool
	dryRun    bool
	scheme    *memrank.OntologyScheme
	projected map[string]bool
	aliases   memrank.ClassAliases
	kinds     []string
	// conceptACL caches the write question asked of each concept.
	conceptACL map[string]*tools.Result
}

// OntologyPlacements applies (or with DryRun reports) req's changes to the placements of
// one scheme of the tenant's confirmed ontology, for the caller in ctx.
func (d *Document) OntologyPlacements(ctx context.Context, req PlacementsRequest) (Placements, error) {
	switch {
	case strings.TrimSpace(req.Scheme) == "":
		return Placements{}, fmt.Errorf("%w: scheme is required (a scheme's name)", ErrPlacementsInvalid)
	case len(req.Changes) == 0:
		return Placements{}, fmt.Errorf("%w: changes is required (1 to %d)", ErrPlacementsInvalid, PlacementsMaxChanges)
	case len(req.Changes) > PlacementsMaxChanges:
		return Placements{}, fmt.Errorf("%w: at most %d changes a call, got %d", ErrPlacementsInvalid, PlacementsMaxChanges, len(req.Changes))
	}
	c := &placementsCall{d: d, run: !tools.IsOffRunPlane(ctx), dryRun: req.DryRun, conceptACL: map[string]*tools.Result{}}
	if c.run && !contains(tools.PolicyOf(ctx).StatementMethods, "rule") {
		return Placements{}, fmt.Errorf("%w: inside a run, only an agent granted statement_methods: rule may place documents, and only by proposal", ErrPlacementsForbidden)
	}
	if !c.run && !tools.IsOperatorPlane(ctx) {
		return Placements{}, fmt.Errorf("%w: placing documents under a scheme's concepts is an operator's (substrate:tenant)", ErrPlacementsForbidden)
	}
	var err error
	if c.key, c.mscope, err = d.ontologyTenantKey(ctx); err != nil {
		return Placements{}, err
	}
	read, ok := d.tenantOntologyRead(ctx)
	if !ok {
		return Placements{}, ErrSchemeReadPartial
	}
	c.acl = d.newDocACL(ctx, c.key)
	if read.DocumentID != "" && c.acl != nil {
		if r, err := c.acl.document(ctx, placementsOp, "read", read.DocumentID); err != nil {
			return Placements{}, err
		} else if r != nil {
			return Placements{}, fmt.Errorf("%w: %s", ErrPlacementsForbidden, r.Text)
		}
	}
	if _, _, err := d.resolveScope(ctx, "tenant"); err != nil {
		return Placements{}, fmt.Errorf("%w: placements are the tenant's documents, and this caller is not granted the tenant scope", ErrPlacementsForbidden)
	}
	if read.Confirmed {
		for i := range read.Schemes {
			if read.Schemes[i].Name == req.Scheme {
				c.scheme = &read.Schemes[i]
				break
			}
		}
	}
	if c.scheme == nil {
		if read.partial {
			return Placements{}, ErrSchemeReadPartial
		}
		return Placements{}, ErrSchemeNotInForce
	}
	c.projected, c.aliases = d.schemeProjectedTypes(read, c.scheme)
	c.kinds, _ = d.expandKindFilter(ctx, []string{subjectEdgeKind})

	out := Placements{Scheme: c.scheme.Name, DryRun: req.DryRun, Results: make([]PlacementOutcome, 0, len(req.Changes)), Counts: map[string]int{}}
	for i, ch := range req.Changes {
		o, err := c.apply(ctx, ch)
		if err != nil {
			return Placements{}, err
		}
		o.Index, o.DocumentID, o.Add, o.Remove = i, ch.DocumentID, ch.Add, ch.Remove
		out.Results = append(out.Results, o)
		out.Counts[o.Outcome]++
	}
	return out, nil
}

// subjectEdgeKind is the relation a placement is.
const subjectEdgeKind = "subject"

func refusedPlacement(reason string) PlacementOutcome {
	return PlacementOutcome{Outcome: PlacementRefused, Reason: reason}
}

// concept resolves name, a chunk id or a tag, among the scheme's concepts.
func (c *placementsCall) concept(name string) *memrank.OntologyConcept {
	for i := range c.scheme.Concepts {
		if k := &c.scheme.Concepts[i]; k.ChunkID == name || k.Tag == name {
			return k
		}
	}
	return nil
}

// apply checks one change and makes it (or, on a dry run, predicts it). An error is a
// store fault; anything the change itself cannot do is its outcome.
func (c *placementsCall) apply(ctx context.Context, ch PlacementChange) (PlacementOutcome, error) {
	ch.DocumentID, ch.Add, ch.Remove = strings.TrimSpace(ch.DocumentID), strings.TrimSpace(ch.Add), strings.TrimSpace(ch.Remove)
	if ch.DocumentID == "" || (ch.Add == "" && ch.Remove == "") {
		return refusedPlacement(PlacementReasonInvalid), nil
	}
	var add, remove *memrank.OntologyConcept
	for _, side := range []struct {
		name string
		into **memrank.OntologyConcept
	}{{ch.Add, &add}, {ch.Remove, &remove}} {
		if side.name == "" {
			continue
		}
		k := c.concept(side.name)
		if k == nil {
			return refusedPlacement(PlacementReasonNotFound), nil
		}
		if k.EntryStatus == memrank.OntologyStatusRetired || c.scheme.EntryStatus == memrank.OntologyStatusRetired {
			return refusedPlacement(PlacementReasonRetired), nil
		}
		*side.into = k
	}
	if add != nil && remove != nil && add.ChunkID == remove.ChunkID {
		return refusedPlacement(PlacementReasonInvalid), nil
	}
	// A run adds only: taking a placement away is a person's ruling.
	if c.run && remove != nil {
		return refusedPlacement(PlacementReasonRunPlane), nil
	}

	res, err := c.d.query(ctx, c.key, `SELECT type, root_chunk_id FROM documents WHERE id = ? LIMIT 1`, ch.DocumentID)
	if err != nil {
		return PlacementOutcome{}, err
	}
	if len(res.Rows) == 0 {
		return refusedPlacement(PlacementReasonNotFound), nil
	}
	typ, root := asStr(res.Rows[0][0]), asStr(res.Rows[0][1])
	if root == "" {
		return refusedPlacement(PlacementReasonNotFound), nil
	}
	if c.acl != nil {
		// Read, then the verb the write itself asks: link for an operator's assertion or
		// removal, propose for a run's proposal.
		verb := "link"
		if c.run {
			verb = "propose"
		}
		for _, v := range []string{"read", verb} {
			r, err := c.acl.document(ctx, placementsOp, v, ch.DocumentID)
			if err != nil {
				return PlacementOutcome{}, err
			}
			if r != nil {
				return refusedPlacement(PlacementReasonForbidden), nil
			}
		}
		for _, k := range []*memrank.OntologyConcept{add, remove} {
			if k == nil {
				continue
			}
			r, err := c.conceptWritable(ctx, k.ChunkID, verb)
			if err != nil {
				return PlacementOutcome{}, err
			}
			if r != nil {
				return refusedPlacement(PlacementReasonForbidden), nil
			}
		}
	}
	if !c.projected[typ] && !c.projected[c.aliases.Resolve(typ)] {
		return refusedPlacement(PlacementReasonNotProjected), nil
	}

	var o PlacementOutcome
	if add != nil {
		if o, err = c.add(ctx, ch.DocumentID, root, add.ChunkID); err != nil || o.Outcome == PlacementRefused {
			return o, err
		}
	}
	if remove == nil {
		return o, nil
	}
	ro, err := c.remove(ctx, ch.DocumentID, remove.ChunkID)
	if err != nil || add == nil {
		return ro, err
	}
	// A move: both halves, and moved when the remove took a placement away.
	o.AddOutcome, o.RemoveOutcome = o.Outcome, ro.Outcome
	if ro.Outcome == PlacementRemoved || ro.Outcome == PlacementRejected {
		o.Outcome = PlacementMoved
	}
	return o, nil
}

// conceptWritable asks verb of the document holding concept, once per call.
func (c *placementsCall) conceptWritable(ctx context.Context, concept, verb string) (*tools.Result, error) {
	if r, ok := c.conceptACL[concept]; ok {
		return r, nil
	}
	r, err := c.acl.chunk(ctx, placementsOp, verb, concept)
	if err != nil {
		return nil, err
	}
	c.conceptACL[concept] = r
	return r, nil
}

// heldPlacement is a live placement of a document on a concept.
type heldPlacement struct {
	id, status, from string
}

// held lists the live placements of doc on concept itself (from any of its chunks, as
// membership reads them), asserted and proposed.
func (c *placementsCall) held(ctx context.Context, doc, concept string) ([]heldPlacement, error) {
	kph, kargs := inPlaceholders(c.kinds)
	vis, vargs := statementVisibility{includeProposed: true}.clause()
	args := append(append(append([]any{}, kargs...), concept, doc), vargs...)
	res, err := c.d.query(ctx, c.key, `SELECT e.id, e.status, e.from_id FROM chunk_edges e
	           JOIN chunks ch ON ch.id = e.from_id
	          WHERE e.kind IN (`+kph+`) AND e.to_id = ? AND ch.document_id = ? AND `+vis+`
	          ORDER BY e.id`, args...)
	if err != nil {
		return nil, err
	}
	out := make([]heldPlacement, 0, len(res.Rows))
	for _, r := range res.Rows {
		out = append(out, heldPlacement{id: asStr(r[0]), status: asStr(r[1]), from: asStr(r[2])})
	}
	return out, nil
}

func firstWithStatus(hs []heldPlacement, status string) *heldPlacement {
	for i := range hs {
		if hs[i].status == status {
			return &hs[i]
		}
	}
	return nil
}

// add places doc (by its root) on concept.
func (c *placementsCall) add(ctx context.Context, doc, root, concept string) (PlacementOutcome, error) {
	hs, err := c.held(ctx, doc, concept)
	if err != nil {
		return PlacementOutcome{}, err
	}
	if h := firstWithStatus(hs, edgeStatusAsserted); h != nil {
		return PlacementOutcome{Outcome: PlacementExists, StatementID: h.id}, nil
	}
	if c.run {
		return c.propose(ctx, root, concept, firstWithStatus(hs, edgeStatusProposed))
	}
	if h := firstWithStatus(hs, edgeStatusProposed); h != nil {
		if c.dryRun {
			return PlacementOutcome{Outcome: PlacementAccepted, StatementID: h.id}, nil
		}
		// The ordinary ruling, so no second row is written beside the proposal.
		return c.statementOp(ctx, docInput{Op: "accept_statement", Scope: "tenant", ID: h.id}, PlacementAccepted)
	}
	// The root's own statement may be out of force (removed earlier, or refuted): its
	// key is taken, so it comes back rather than a second row beside it.
	prior, err := c.d.statementByKey(ctx, c.key, root, concept, subjectEdgeKind, nil, "")
	if err != nil {
		return PlacementOutcome{}, err
	}
	if prior != nil && prior.Status != edgeStatusRejected {
		if c.dryRun {
			return PlacementOutcome{Outcome: PlacementAdded, StatementID: prior.ID}, nil
		}
		now := time.Now().UnixNano()
		n, err := c.d.execCount(ctx, c.key, `UPDATE chunk_edges SET expired_at = NULL, verdict_confidence = NULL, status = ?, method = ?,
			judged_at = ?, judge_reason = ?, judged_by = ? WHERE id = ? AND status = ?`,
			edgeStatusAsserted, edgeMethodManual, now, "re-added", operatorRuler(ctx), prior.ID, prior.Status)
		if err != nil {
			return PlacementOutcome{}, err
		}
		if n == 0 {
			return PlacementOutcome{Outcome: PlacementRefused, Reason: PlacementReasonWriteRefused,
				Detail: "statement_changed: the placement changed while this was applied"}, nil
		}
		c.d.publishEdgeChange(ctx, c.key, c.mscope, placementsOp, prior.ID, root, concept, subjectEdgeKind, edgeStatusAsserted)
		return PlacementOutcome{Outcome: PlacementAdded, StatementID: prior.ID}, nil
	}
	if c.dryRun {
		return PlacementOutcome{Outcome: PlacementAdded}, nil
	}
	return c.statementOp(ctx, docInput{Op: "link_chunks", Scope: "tenant", FromID: root, ToID: concept, Kind: subjectEdgeKind}, PlacementAdded)
}

// propose files a run's placement for review. pending is one already filed.
func (c *placementsCall) propose(ctx context.Context, root, concept string, pending *heldPlacement) (PlacementOutcome, error) {
	if pending != nil {
		return PlacementOutcome{Outcome: PlacementProposed, StatementID: pending.id}, nil
	}
	if _, rejected, err := c.d.rejectedRelation(ctx, c.key, root, concept, subjectEdgeKind, ""); err != nil {
		return PlacementOutcome{}, err
	} else if rejected {
		return refusedPlacement(PlacementReasonRejected), nil
	}
	if c.dryRun {
		return PlacementOutcome{Outcome: PlacementProposed}, nil
	}
	title := ""
	if row, ok, err := c.d.getChunkRow(ctx, c.key, root); err != nil {
		return PlacementOutcome{}, err
	} else if ok {
		title = row.Title
	}
	return c.statementOp(ctx, docInput{Op: "propose_statement", Scope: "tenant", FromID: root, ToID: concept, Kind: subjectEdgeKind,
		edgeMethod: placementsMethod, proposeOnly: true, Evidence: misfitEvidence(root, title)}, PlacementProposed)
}

// remove takes doc's placements on concept away: the asserted ones expire, the proposed
// ones are rejected.
func (c *placementsCall) remove(ctx context.Context, doc, concept string) (PlacementOutcome, error) {
	hs, err := c.held(ctx, doc, concept)
	if err != nil {
		return PlacementOutcome{}, err
	}
	o := PlacementOutcome{Outcome: PlacementAbsent}
	if firstWithStatus(hs, edgeStatusProposed) != nil {
		o.Outcome = PlacementRejected
	}
	if firstWithStatus(hs, edgeStatusAsserted) != nil {
		o.Outcome = PlacementRemoved
	}
	if c.dryRun {
		return o, nil
	}
	ruler := operatorRuler(ctx)
	for _, h := range hs {
		switch h.status {
		case edgeStatusAsserted:
			now := time.Now().UnixNano()
			n, err := c.d.execCount(ctx, c.key, `UPDATE chunk_edges SET expired_at = ?, judged_at = ?, judge_reason = ?, judged_by = ? WHERE `+statementLiveCAS,
				now, now, placementRemovedReason, ruler, h.id, h.status)
			if err != nil {
				return PlacementOutcome{}, err
			}
			if n > 0 {
				c.d.publishEdgeChange(ctx, c.key, c.mscope, placementsOp, h.id, h.from, concept, subjectEdgeKind, "expired")
			}
		case edgeStatusProposed:
			r, err := c.statementOp(ctx, docInput{Op: "reject_statement", Scope: "tenant", ID: h.id, Reason: placementRemovedReason}, PlacementRejected)
			if err != nil {
				return PlacementOutcome{}, err
			}
			if r.Outcome == PlacementRefused {
				return r, nil
			}
		}
	}
	return o, nil
}

// statementOp runs one statement op through the Document's own gates (scope, access
// control, method grant) and answers outcome on success.
func (c *placementsCall) statementOp(ctx context.Context, in docInput, outcome string) (PlacementOutcome, error) {
	res, err := c.d.executeInput(ctx, in, nil)
	if err != nil {
		return PlacementOutcome{}, err
	}
	if res.IsError {
		reason := PlacementReasonWriteRefused
		switch {
		case strings.Contains(res.Text, "statement_rejected"):
			reason = PlacementReasonRejected
		case res.Error != nil && res.Error.Category == tools.CategoryPermission:
			reason = PlacementReasonForbidden
		}
		o := PlacementOutcome{Outcome: PlacementRefused, Reason: reason}
		if reason == PlacementReasonWriteRefused {
			o.Detail = res.Text
		}
		return o, nil
	}
	var w struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal([]byte(res.Text), &w)
	o := PlacementOutcome{Outcome: outcome, StatementID: w.ID}
	if in.ID != "" {
		o.StatementID = in.ID
	}
	// The tenant's review policy may rule a filed proposal at once.
	if outcome == PlacementProposed && w.Status == edgeStatusAsserted {
		o.Outcome = PlacementAdded
	}
	return o, nil
}

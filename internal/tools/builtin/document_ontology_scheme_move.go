package builtin

// document_ontology_scheme_move.go — moving a scheme's concepts into a scheme document,
// or back into the ontology document, in place (RFC GM P1.5 PR7).
//
// WHY IN PLACE. A concept's tag, the placements resting on it (subject statements to its
// chunk id), its annotations, history, edges and layout are all keyed by its chunk id;
// only chunks.document_id ties a chunk to its document. No other op moves a chunk to
// another document and keeps its id (move_chunk and create_chunk refuse a parent in
// another document, copy_documents mints new ids), so the move rewrites document_id for
// the scheme's subtree and parent_id for its top chunks, and nothing else.
//
// WHAT MOVES. Every chunk under the scheme, whatever its status: concepts in force,
// retired concepts, and new-concept proposals with their parents. The scheme entry's top
// chunks go under the scheme document's root (to document) or under the entry (inline);
// a top-level proposal lands exactly where filing would put it. A change or retire
// proposal of the scheme or one of its concepts is filed beside the entries (under the
// Schemes section header inline, under the scheme document's root otherwise), so it
// would be misread after the move: the move is refused while one is open.
//
// LOCKS. @locked keeps an entry's name and place (document_ontology_locked.go). The move
// changes neither: every concept keeps its name, its parent in the read, its tag and its
// section, and the read lists the same concepts after it. So a locked concept moves with
// its scheme; the plan says how many are locked.
//
// THE WRITE. Three steps, each undone if a later one fails, so a failure leaves both
// documents as they were:
//  1. one SQL transaction moves the chunks (both tiers; batched IN lists);
//  2. the scheme entry's body gains or loses `@document <id>` (Memory, not SQL);
//  3. one SQL transaction claims the entry's next revision and records the body in its
//     history.
//
// The claim comes last on purpose: the cached ontology read is keyed on the chunks'
// revisions and structure (ontologyReadFingerprint), and a read cached between step 1
// and step 2 holds the old body under the moved structure. The claim changes the key
// once more after the body is in place, so no such read is ever served again. Known
// limit, as on update_chunk: a read taken between the steps sees the scheme without its
// concepts for that moment.
//
// GATES. Operator plane only, never inside a run; under the accept lock every
// structural write of the ontology takes; planned as {op: move_scheme} and refused
// without that plan's fingerprint (plan_required, plan_stale), so the operator has seen
// the concept count. Tags do not change, so no re-tag job runs. A rollback to a release
// taken before a move is refused until the move is undone (document_ontology_rollback.go).
// The now-empty scheme document of a move inline is left in place, unreferenced.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// schemeMoveBatch is how many ids one UPDATE of the move names: far under SQLite's and
// Postgres' bound-parameter limits at any scheme size the row cap allows.
const schemeMoveBatch = 500

// ErrSchemeMoveRefused marks a scheme move refused for the state of the scheme or its
// target (connector.SchemeMoveRefused). It is also connector.ErrOntologyPlanInvalid, so
// a plan of the move answers it as the plan's other refusals.
var ErrSchemeMoveRefused = errors.New(connector.SchemeMoveRefused)

type schemeMoveRefusal struct{ msg string }

func (e *schemeMoveRefusal) Error() string { return e.msg }
func (e *schemeMoveRefusal) Is(target error) bool {
	return target == ErrSchemeMoveRefused || target == connector.ErrOntologyPlanInvalid
}

func refuseSchemeMove(format string, args ...any) error {
	return &schemeMoveRefusal{msg: "move_scheme: " + fmt.Sprintf(format, args...)}
}

// schemeMove is one planned move.
type schemeMove struct {
	entry      planEntry
	scheme     memrank.OntologyScheme
	toDocument bool
	// from and to are the documents the chunks leave and go to; to is "" for a move
	// into a document the apply creates. toParent is the chunk the top chunks go under
	// (the scheme document's root, or the entry), "" until that document exists.
	from, to   string
	fromParent string
	toParent   string
	ids, tops  []string
	concepts   int
}

// validateSchemeMoveChange checks a move_scheme change's shape.
func validateSchemeMoveChange(at string, ch connector.OntologyChange, n int) error {
	if strings.TrimSpace(ch.Entry) == "" || ch.Name != "" || ch.Body != "" || ch.Seq != 0 {
		return connector.WithMessage(connector.ErrOntologyPlanInvalid,
			at+": move_scheme needs entry (the scheme entry's chunk id) and, for a move into a document, optionally parent (an empty tenant document's id), and nothing else")
	}
	if n != 1 {
		return connector.WithMessage(connector.ErrOntologyPlanInvalid, at+": move_scheme is a plan's only change; plan other changes apart")
	}
	return nil
}

// planSchemeMove plans moving the scheme ch.Entry names (see the file comment). It
// writes nothing.
func (d *Document) planSchemeMove(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, ch connector.OntologyChange) (connector.PlanOntologyResult, *schemeMove, error) {
	ctx = noWrites(ctx)
	out := connector.PlanOntologyResult{Changes: []connector.OntologyPlannedChange{}, Issues: []string{}, NewIssues: []string{}}
	docID, err := d.resolveOntologyID(ctx, key)
	if err != nil {
		return out, nil, planReadErr(err)
	}
	if docID == "" {
		return out, nil, connector.WithMessage(connector.ErrOntologyPlanNotFound, "this tenant has no ontology document")
	}
	if out.Fingerprint, err = d.ontologyPlanFingerprint(ctx, key, docID); err != nil {
		return out, nil, planReadErr(err)
	}
	before, err := d.ontologyForKey(ctx, key, mscope, memrank.OntologyPath, nil)
	if err != nil {
		return out, nil, planReadErr(err)
	}
	if before.partial {
		return out, nil, connector.WithMessage(connector.ErrOntologyPlanUnavailable, "the ontology could not be read whole; read it again")
	}
	out.ContentVersion, out.Complete = before.ContentVersion, true
	out.Issues = append(out.Issues, ontologyIssues(before)...)

	mv, err := d.resolveSchemeMove(ctx, key, before, ch)
	if err != nil {
		return out, nil, err
	}
	rows, err := d.planChunkRows(ctx, key, before)
	if err != nil {
		return out, nil, planReadErr(err)
	}
	if err := d.schemeMoveRows(ctx, key, before, rows, mv); err != nil {
		return out, nil, err
	}
	if err := d.schemeMoveChangeProposals(ctx, key, mscope, before, rows, mv); err != nil {
		return out, nil, err
	}
	out.Changes = append(out.Changes, mv.plannedChange(rows))
	return out, mv, nil
}

// resolveSchemeMove finds the scheme entry, its direction and its target.
func (d *Document) resolveSchemeMove(ctx context.Context, key sqlmem.ScopeKey, before OntologyRead, ch connector.OntologyChange) (*schemeMove, error) {
	id := strings.TrimSpace(ch.Entry)
	for _, s := range before.SchemesOutOfForce {
		if s.ChunkID == id {
			return nil, refuseSchemeMove("scheme %s is out of force (its @document reference cannot be followed); restore the reference first", strconv.Quote(s.Name))
		}
	}
	var s *memrank.OntologyScheme
	for i := range before.Schemes {
		if before.Schemes[i].ChunkID == id {
			s = &before.Schemes[i]
		}
	}
	e, ok := planEntries(before)[id]
	if s == nil || !ok {
		return nil, connector.WithMessage(connector.ErrOntologyPlanNotFound,
			"move_scheme: "+strconv.Quote(id)+" is not a scheme entry in force (a proposal, a rejected entry and a scheme out of force are not moved)")
	}
	row, found, err := d.getChunkRow(ctx, key, id)
	if err != nil {
		return nil, planReadErr(err)
	}
	if !found || memrank.IsInertEntityStatus(row.Status) {
		return nil, connector.WithMessage(connector.ErrOntologyPlanNotFound, "move_scheme: "+strconv.Quote(id)+" is not a scheme entry in force")
	}
	if memrank.IsRetiredEntityStatus(row.Status) {
		return nil, refuseSchemeMove("scheme %s is retired; unretire it before moving its concepts", strconv.Quote(s.Name))
	}
	mv := &schemeMove{entry: e, scheme: *s, toDocument: s.Document == "", concepts: len(s.Concepts)}
	target := strings.TrimSpace(ch.Parent)
	if !mv.toDocument {
		if target != "" {
			return nil, connector.WithMessage(connector.ErrOntologyPlanInvalid,
				"move_scheme: scheme "+strconv.Quote(s.Name)+" keeps its concepts in document "+s.Document+" and moves inline; parent names a target document only for a move into one")
		}
		mv.from, mv.to, mv.toParent = s.Document, before.DocumentID, id
		return mv, nil
	}
	mv.from, mv.fromParent = before.DocumentID, id
	if target == "" {
		return mv, nil // the apply creates the document
	}
	if err := d.schemeMoveTargetProblem(ctx, key, before, target); err != nil {
		return nil, err
	}
	root, err := d.documentRootChunk(ctx, key, target)
	if err != nil {
		return nil, planReadErr(err)
	}
	mv.to, mv.toParent = target, root
	return mv, nil
}

// schemeMoveTargetProblem refuses a target document that may not hold the scheme: one
// the reference would not be followed to, one another scheme already names, or one
// holding anything besides its root.
func (d *Document) schemeMoveTargetProblem(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, target string) error {
	problem, err := d.schemeDocProblem(ctx, key, read.DocumentID, target)
	if err != nil {
		return planReadErr(err)
	}
	if problem != "" {
		return refuseSchemeMove("the target %s", problem)
	}
	for _, s := range append(append([]memrank.OntologyScheme{}, read.Schemes...), read.SchemesOutOfForce...) {
		if s.Document == target {
			return refuseSchemeMove("document %s already holds the concepts of scheme %s", target, strconv.Quote(s.Name))
		}
	}
	res, err := d.query(ctx, key, `SELECT count(*) FROM chunks WHERE document_id = ?`, target)
	if err != nil {
		return planReadErr(err)
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 || asInt(res.Rows[0][0]) != 1 {
		return refuseSchemeMove("document %s is not empty: a scheme moves only into a document holding nothing but its root", target)
	}
	return nil
}

// schemeMoveRows fills the chunks the move takes, from the ontology's chunk rows, and
// refuses what the read would take differently afterwards.
func (d *Document) schemeMoveRows(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, rows planRows, mv *schemeMove) error {
	top := mv.entry.ChunkID
	if !mv.toDocument {
		for root, entry := range rows.roots {
			if entry == mv.entry.ChunkID {
				top = root
			}
		}
		if top == mv.entry.ChunkID {
			return planReadErr(fmt.Errorf("scheme document %s of scheme %s was not read", mv.from, mv.scheme.Name))
		}
		mv.fromParent = top
		stray := 0
		for _, k := range rows.kids[mv.entry.ChunkID] {
			if k != top {
				stray++
			}
		}
		if stray > 0 {
			// Not read now; read after the move, beside the concepts.
			return refuseSchemeMove("%d chunk(s) sit under the entry of scheme %s in the ontology document, where the read skips them; move or delete them first",
				stray, strconv.Quote(mv.scheme.Name))
		}
	}
	sub := rows.subtree(top)
	mv.ids, mv.tops = sub[1:], rows.kids[top]
	if mv.toDocument && len(mv.ids) > schemeDocMaxConcepts {
		return refuseSchemeMove("scheme %s has %d chunks, more than the %d a scheme document may hold", strconv.Quote(mv.scheme.Name), len(mv.ids), schemeDocMaxConcepts)
	}
	if mv.toDocument || len(mv.ids) == 0 {
		return nil
	}
	// Inline, the main document must still be read whole: the reader, the plan and a
	// release read it in one query, which the SQL row cap would cut.
	res, err := d.query(ctx, key, `SELECT `+chunkSelectCols+` FROM chunks WHERE chunks.deleted_at IS NULL AND (document_id = ? OR document_id = ?) AND id <> ?`,
		read.DocumentID, mv.from, mv.fromParent)
	if err != nil {
		return planReadErr(err)
	}
	if res.Truncated {
		return refuseSchemeMove("moving the %d chunks of scheme %s inline would take the ontology document past what one SQL read returns (the SQL row cap); keep the scheme in its document",
			len(mv.ids), strconv.Quote(mv.scheme.Name))
	}
	return nil
}

// schemeMoveChangeProposals refuses the move while a change or retire proposal of the
// scheme or one of its concepts is open: it is filed beside the entries, in the document
// the concepts leave, and would be misread after the move (see the file comment).
func (d *Document) schemeMoveChangeProposals(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, read OntologyRead, rows planRows, mv *schemeMove) error {
	targets := map[string]bool{mv.entry.ChunkID: true}
	for _, id := range mv.ids {
		targets[id] = true
	}
	var cands []string
	if section := read.SectionChunks[memrank.SectionSchemes]; section != "" {
		cands = append(cands, rows.kids[section]...)
	}
	if !mv.toDocument {
		cands = append(cands, rows.kids[mv.fromParent]...)
	}
	cands = append(cands, mv.ids...)
	open, seen := 0, map[string]bool{}
	for _, id := range cands {
		if seen[id] || !memrank.IsInertEntityStatus(rows.status[id]) {
			continue
		}
		seen[id] = true
		b, err := d.readBody(ctx, mscope, key, id)
		if err != nil {
			return planReadErr(err)
		}
		if proposalMarkIn(b.Fields) != changeProposalField {
			continue
		}
		var mark memrank.ProposedChange
		// One under the scheme counts whatever its mark says: it moves with the scheme.
		if targets[id] || (proposalMark(b.Fields, changeProposalField, &mark) && targets[mark.Target]) {
			open++
		}
	}
	if open > 0 {
		return refuseSchemeMove("%d open change or retire proposal(s) name scheme %s or one of its concepts; accept or reject them first",
			open, strconv.Quote(mv.scheme.Name))
	}
	return nil
}

// plannedChange is the move as a plan reports it.
func (mv *schemeMove) plannedChange(rows planRows) connector.OntologyPlannedChange {
	byStatus := map[string]int{}
	for _, id := range mv.ids {
		st := rows.status[id]
		if st == "" {
			st = "in_force"
		}
		byStatus[st]++
	}
	sample := mv.ids
	if len(sample) > ontologyPlanSample {
		sample = sample[:ontologyPlanSample]
	}
	where := "into document " + mv.to
	if mv.toDocument && mv.to == "" {
		where = "into a new tenant document the move creates"
	} else if !mv.toDocument {
		where = "from document " + mv.from + " into the ontology document (the scheme document is left in place, unreferenced)"
	}
	notes := []string{
		"the " + strconv.Itoa(len(mv.ids)) + " chunks under scheme " + strconv.Quote(mv.scheme.Name) + " move " + where + ", each keeping its chunk id",
		"tags, paths, placements, statements, annotations and history are keyed by chunk id and stay as they are; no re-tag job runs",
	}
	if locked := countLocked(mv.scheme.Concepts); locked > 0 {
		notes = append(notes, strconv.Itoa(locked)+" locked concept(s) move with the scheme: a lock keeps an entry's name and place, which the move does not change")
	}
	if n := len(mv.ids) - byStatus["in_force"] - byStatus[memrank.OntologyStatusRetired]; n > 0 {
		notes = append(notes, strconv.Itoa(n)+" proposal(s) under the scheme move with their parents")
	}
	if mv.toDocument && mv.scheme.Render {
		notes = append(notes, "@render is ignored on a scheme whose concepts are in a scheme document")
	}
	return connector.OntologyPlannedChange{Op: connector.OntologyPlanMoveScheme, Entry: mv.entry.OntologyPlanEntry, Risk: connector.OntologyRiskNone,
		Counts: map[string]connector.OntologyPlanCount{
			"concepts": {N: mv.concepts, Effect: connector.OntologyRiskNone, TenantScope: mv.concepts},
			"chunks":   {N: len(mv.ids), Effect: connector.OntologyRiskNone, TenantScope: len(mv.ids), ByStatus: byStatus, Sample: sample},
		},
		Notes: notes}
}

func countLocked(cs []memrank.OntologyConcept) int {
	n := 0
	for _, c := range cs {
		if c.Locked {
			n++
		}
	}
	return n
}

// MoveOntologyScheme moves a scheme's concepts into a scheme document, or back into the
// ontology document, keeping every chunk id (see the file comment). It plans the move
// again under the accept lock and refuses unless req.PlanFingerprint is that plan's.
// Errors: the plan's own (connector ErrOntologyPlan* sentinels; ErrSchemeMoveRefused
// for the state of the scheme or the target), a *connector.OntologySchemeMoveRefusal
// for the request's shape or a missing or stale fingerprint, and a store fault, after
// which both documents are as they were.
func (d *Document) MoveOntologyScheme(ctx context.Context, req connector.MoveOntologySchemeRequest) (connector.OntologySchemeMoveReport, error) {
	rep := connector.OntologySchemeMoveReport{To: req.To}
	if tools.RunID(ctx) != "" {
		return rep, connector.WithMessage(connector.ErrOntologyPlanForbidden, "moving a scheme is the operator's, refused inside a run")
	}
	invalid := func(msg string) error {
		return &connector.OntologySchemeMoveRefusal{Code: connector.SchemeMoveInvalid, Message: "move_scheme: " + msg}
	}
	switch {
	case strings.TrimSpace(req.Scheme) == "":
		return rep, invalid("scheme is required (the scheme entry's chunk id or its name)")
	case req.To != connector.SchemeMoveToDocument && req.To != connector.SchemeMoveToInline:
		return rep, invalid(`to must be "document" or "inline"`)
	case req.To == connector.SchemeMoveToInline && req.DocumentID != "":
		return rep, invalid("document_id is for to: document only")
	}
	key, mscope, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return rep, connector.WithMessage(connector.ErrOntologyPlanUnavailable, err.Error())
	}
	unlock, err := d.editions.lock(ctx, key, "ontology_accept", memrank.OntologyPath)
	if err != nil {
		return rep, err
	}
	defer unlock()
	entry, err := d.schemeEntryRef(ctx, key, mscope, strings.TrimSpace(req.Scheme))
	if err != nil {
		return rep, err
	}
	plan, mv, err := d.planSchemeMove(ctx, key, mscope, connector.OntologyChange{Op: connector.OntologyPlanMoveScheme, Entry: entry,
		Parent: strings.TrimSpace(req.DocumentID)})
	if err != nil {
		return rep, err
	}
	rep.Scheme, rep.Concepts, rep.Chunks, rep.ContentVersionBefore = mv.entry.OntologyPlanEntry, mv.concepts, len(mv.ids), plan.ContentVersion
	if mv.toDocument != (req.To == connector.SchemeMoveToDocument) {
		if mv.toDocument {
			return rep, refuseSchemeMove("scheme %s keeps its concepts in the ontology document already (it has no @document)", strconv.Quote(mv.scheme.Name))
		}
		return rep, refuseSchemeMove("scheme %s keeps its concepts in document %s already (@document)", strconv.Quote(mv.scheme.Name), mv.from)
	}
	if given := strings.TrimSpace(req.PlanFingerprint); given != plan.Fingerprint {
		code, why := connector.SchemeMovePlanRequired, "it needs the fingerprint of a plan of it (fingerprint)"
		if given != "" {
			code, why = connector.SchemeMovePlanStale, "the fingerprint sent is not the ontology's current one: it changed since that plan"
		}
		return rep, &connector.OntologySchemeMoveRefusal{Code: code, Plan: &plan, Message: "move_scheme: " + code + ": " + why + ". Nothing was changed."}
	}
	release, err := d.holdChunkUpdateLease(ctx, key, mv.entry.ChunkID)
	if err != nil {
		return rep, err
	}
	defer release()
	if _, _, err := d.CatchUpOntologyRelease(ctx); err != nil {
		slog.WarnContext(ctx, "ontology: catch_up release before a scheme move failed", "tenant", key.Tenant, "err", err)
		rep.Warnings = append(rep.Warnings, "No release was taken of the ontology before this move: "+err.Error())
	}
	if mv.to == "" {
		if err := d.createSchemeMoveTarget(ctx, key, mv); err != nil {
			return rep, err
		}
		rep.DocumentCreated = true
	}
	rep.FromDocument, rep.ToDocument = mv.from, mv.to
	if err := d.applySchemeMove(ctx, key, mscope, mv); err != nil {
		if rep.DocumentCreated {
			d.dropSchemeMoveTarget(ctx, mv.to)
			rep.ToDocument = ""
		}
		return rep, err
	}
	// Each moved chunk's index text names its document and heading path, and both
	// changed. One pass from the chunk the tops now sit under (the scheme document's
	// root, or the entry) covers the whole moved set, keyed on the document they are in
	// now; past reindexSyncMax it finishes in the background, like a move_chunk.
	d.reindexSubtree(ctx, key, mscope, mv.to, mv.toParent)
	d.publishChange(ctx, mscope, docMemScopeID(mscope, key), mv.from, "move_scheme", mv.entry.ChunkID)
	d.publishChange(ctx, mscope, docMemScopeID(mscope, key), mv.to, "move_scheme", mv.entry.ChunkID)
	if rel, err := d.TakeOntologyRelease(ctx, OntologyReleaseApply, rep); err != nil {
		slog.WarnContext(ctx, "ontology: release after a scheme move failed", "tenant", key.Tenant, "err", err)
		rep.Warnings = append(rep.Warnings, "The move was made, but no release of it was taken: "+err.Error())
	} else {
		rep.Release = rel.Seq
	}
	if read, ok := d.tenantOntologyRead(ctx); ok {
		rep.ContentVersion = read.ContentVersion
	}
	return rep, nil
}

// schemeEntryRef is the chunk id of the scheme ref names: a scheme entry's chunk id, or
// a scheme's name (ignoring case), in force or out of it. Anything else is passed on as
// given, for the plan to refuse.
func (d *Document) schemeEntryRef(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, ref string) (string, error) {
	read, err := d.ontologyForKey(noWrites(ctx), key, mscope, memrank.OntologyPath, nil)
	if err != nil {
		return "", planReadErr(err)
	}
	match := ""
	for _, s := range append(append([]memrank.OntologyScheme{}, read.Schemes...), read.SchemesOutOfForce...) {
		if s.ChunkID == ref {
			return ref, nil
		}
		if strings.EqualFold(s.Name, ref) {
			if match != "" && match != s.ChunkID {
				return "", connector.WithMessage(connector.ErrOntologyPlanInvalid, "move_scheme: two schemes are named "+strconv.Quote(ref)+"; name the scheme by its chunk id")
			}
			match = s.ChunkID
		}
	}
	if match != "" {
		return match, nil
	}
	return ref, nil
}

// createSchemeMoveTarget creates the tenant document a move into a document fills.
func (d *Document) createSchemeMoveTarget(ctx context.Context, key sqlmem.ScopeKey, mv *schemeMove) error {
	res, err := d.execOpResult(ctx, map[string]any{"op": "create_document", "scope": "tenant", "title": mv.scheme.Name + " concepts"})
	if err != nil {
		return err
	}
	if res.IsError {
		return fmt.Errorf("move_scheme: creating the scheme document: %s", res.Text)
	}
	var out struct {
		DocumentID  string `json:"document_id"`
		RootChunkID string `json:"root_chunk_id"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil || out.DocumentID == "" || out.RootChunkID == "" {
		return fmt.Errorf("move_scheme: creating the scheme document answered no document id")
	}
	mv.to, mv.toParent = out.DocumentID, out.RootChunkID
	return nil
}

// dropSchemeMoveTarget deletes the document a failed move created. Best effort: an
// empty document left behind holds nothing and nothing names it.
func (d *Document) dropSchemeMoveTarget(ctx context.Context, docID string) {
	res, err := d.execOpResult(withHardRemoval(context.WithoutCancel(ctx)), map[string]any{"op": "delete_document", "scope": "tenant", "id": docID})
	if err != nil || res.IsError {
		slog.WarnContext(ctx, "move_scheme: the document a failed move created could not be deleted", "document_id", docID)
	}
}

// applySchemeMove makes the move's three steps, undoing the earlier ones when a later one
// fails (see the file comment).
func (d *Document) applySchemeMove(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, mv *schemeMove) error {
	row, ok, err := d.getChunkRow(ctx, key, mv.entry.ChunkID)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("move_scheme: the scheme entry %s went", mv.entry.ChunkID)
	}
	cur, err := d.readBody(ctx, mscope, key, mv.entry.ChunkID)
	if err != nil {
		return err
	}
	body := withoutDocumentDirective(cur.Body)
	if mv.toDocument {
		body = withDocumentDirective(cur.Body, mv.to)
	}
	if err := d.moveSchemeChunks(ctx, key, mv.ids, mv.tops, mv.from, mv.to, mv.toParent); err != nil {
		return fmt.Errorf("move_scheme: moving the chunks: %w", err)
	}
	undo := func() {
		if err := d.moveSchemeChunks(context.WithoutCancel(ctx), key, mv.ids, mv.tops, mv.to, mv.from, mv.fromParent); err != nil {
			slog.ErrorContext(ctx, "move_scheme: a failed move's chunks could not be moved back", "tenant", key.Tenant,
				"scheme", mv.entry.ChunkID, "from", mv.from, "to", mv.to)
		}
	}
	if err := d.writeBody(ctx, mscope, key, mv.entry.ChunkID, row.Type, body, cur.Fields); err != nil {
		undo()
		return fmt.Errorf("move_scheme: the scheme entry's body: %w", err)
	}
	if err := d.claimSchemeMoveRevision(ctx, key, row, body); err != nil {
		if berr := d.writeBody(context.WithoutCancel(ctx), mscope, key, mv.entry.ChunkID, row.Type, cur.Body, cur.Fields); berr != nil {
			slog.ErrorContext(ctx, "move_scheme: a failed move's scheme entry body could not be put back", "tenant", key.Tenant, "scheme", mv.entry.ChunkID)
		}
		undo()
		return fmt.Errorf("move_scheme: the scheme entry's revision: %w", err)
	}
	return nil
}

// moveSchemeChunks moves ids from document from to document to, and puts tops under
// parent, in one transaction. Each statement is guarded on the document a chunk leaves,
// and a count short of the chunks named means the scheme changed under the move: the
// transaction is rolled back.
func (d *Document) moveSchemeChunks(ctx context.Context, key sqlmem.ScopeKey, ids, tops []string, from, to, parent string) error {
	return d.withSqlTxn(ctx, key, func(txnID string) error {
		if writesForbidden(ctx) {
			return errNoWrites
		}
		// set runs `UPDATE chunks SET <col> = value WHERE document_id = in AND id IN
		// (...)` over list in batches and checks every chunk was matched.
		set := func(col, value, in string, list []string) error {
			matched := int64(0)
			for i := 0; i < len(list); i += schemeMoveBatch {
				ph, args := inPlaceholders(list[i:min(i+schemeMoveBatch, len(list))])
				res, err := d.docSQL().ExecTxn(ctx, txnID, d.docSQL().Rebind(`UPDATE chunks SET `+col+` = ? WHERE document_id = ? AND id IN (`+ph+`)`),
					append([]any{value, in}, args...), 0)
				if err != nil {
					return err
				}
				matched += res.RowsAffected
			}
			if matched != int64(len(list)) {
				return fmt.Errorf("%d of %d chunks matched: the scheme changed during the move", matched, len(list))
			}
			return nil
		}
		if err := set("document_id", to, from, ids); err != nil {
			return err
		}
		return set("parent_id", parent, to, tops)
	})
}

// claimSchemeMoveRevision claims the scheme entry's next revision and records body as
// that revision in its history, in one transaction.
func (d *Document) claimSchemeMoveRevision(ctx context.Context, key sqlmem.ScopeKey, row chunkRow, body string) error {
	return d.withSqlTxn(ctx, key, func(txnID string) error {
		now := time.Now().UnixNano()
		res, err := d.docSQL().ExecTxn(ctx, txnID, d.docSQL().Rebind(`UPDATE chunks SET revision = revision + 1, updated_at = ? WHERE id = ? AND revision = ?`),
			[]any{now, row.ID, row.Revision}, 0)
		if err != nil {
			return err
		}
		if res.RowsAffected != 1 {
			return errors.New("the scheme entry was changed during the move")
		}
		return d.execTxn(ctx, txnID, `INSERT INTO chunk_revisions (chunk_id, revision, created_at, actor, body)
		         SELECT ?, ?, ?, ?, ? WHERE NOT EXISTS (
		             SELECT 1 FROM chunk_revisions WHERE chunk_id = ? AND revision = ?)`,
			row.ID, row.Revision+1, now, tools.RunIdentity(ctx).UserID, body, row.ID, row.Revision+1)
	})
}

// withDocumentDirective is body with `@document <id>` added as its last line.
func withDocumentDirective(body, docID string) string {
	b := strings.TrimRight(withoutDocumentDirective(body), "\n")
	if b != "" {
		b += "\n"
	}
	return b + "@document " + docID + "\n"
}

// withoutDocumentDirective is body without its @document lines, in either spelling
// ParseDirectives reads; an example in a fence or an indented block stays, as the
// reader skips it.
func withoutDocumentDirective(body string) string {
	lines := strings.Split(body, "\n")
	out := lines[:0]
	inFence := false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") {
			inFence = !inFence
		} else if (!inFence || strings.HasPrefix(t, "- ")) && isDocumentDirective(line) {
			continue // ParseDirectives reads a bullet even inside a fence
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// isDocumentDirective reports whether line is a @document directive as ParseDirectives
// reads one outside a fence.
func isDocumentDirective(line string) bool {
	ds := memrank.ParseDirectives(line)
	return len(ds) == 1 && ds[0].Name == "document"
}

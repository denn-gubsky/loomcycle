package builtin

// document_import_scheme_accept.go — accepting a whole import_scheme into import at once
// (document_import_scheme_into.go): one operator action puts every concept the import
// filed in force in the scheme document.
//
// AN OPERATOR'S ACTION ONLY. It is reached through AcceptSchemeProposal, which only the
// operator's proposals route calls, and it refuses any context that is not the operator
// plane (a run, a member) besides.
//
// CHECKED FIRST, WHOLE. Every concept's stored data passes Check again, every tag it
// would take is free (no concept in force or retired has it, and no two concepts of the
// import share one), and every concept is under the import proposal, the scheme
// document's root, a concept in force that is not retired, or another concept of the
// import. One that is not refuses the accept, and nothing is written.
//
// IN FORCE AT ONCE. A concept is in force when its status clears; its directives are in
// its body, which lives in a store no SQL transaction reaches. So the accept writes in
// two steps:
//  1. each concept's final body (its checked directives, @locked for an adopted scheme,
//     above its text), its status left proposed and its mark kept, so it is still an
//     inert proposal, accepted the same way again;
//  2. ONE SQL transaction clears every concept's status and lifts the import proposal's
//     children to the document's root, in the order they had under it.
//
// A fault in step 1 leaves every concept a proposal: accept again (step 1 skips a body
// already written), or accept each on its own (acceptedBody takes the written lines as
// the directives they are). Only after step 2 is the import proposal deleted and the
// marks taken off the concepts' fields, both best effort: an empty import proposal left
// behind is accepted again to remove it, and a mark on a concept in force reads as
// nothing, since only a proposed chunk is accepted.
//
// Accepting adds entries and changes none, so, as for a whole-scheme proposal, no plan
// fingerprint is asked; a plan of the import proposal (op proposal) counts the concepts
// it puts in force (document_ontology_plan_proposal.go).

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

// schemeImportInBatch bounds the ids one statement of the accept's transaction names.
const schemeImportInBatch = 500

// importMember is one concept an import filed, as the accept puts it in force.
type importMember struct {
	node proposalNode
	c    memrank.ProposedConcept
}

// schemeImportMembers are the proposed concepts of t's scheme document marked as filed
// by the import proposal container, parents before children.
func (d *Document) schemeImportMembers(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope,
	t schemeAcceptTree, container string) ([]importMember, error) {
	var root string
	for r := range t.entryOfRoot {
		root = r
	}
	var out []importMember
	var walk func(id string, depth int) error
	walk = func(id string, depth int) error {
		if depth > len(t.byID) {
			return fmt.Errorf("the scheme document's tree loops")
		}
		for _, k := range t.kids[id] {
			if t.statuses[k.id] == memrank.OntologyStatusProposed {
				b, err := d.readBody(ctx, mscope, key, k.id)
				if err != nil {
					return err
				}
				var m conceptProposalMark
				if proposalMark(b.Fields, conceptProposalField, &m) && m.Import == container {
					k.body = b
					out = append(out, importMember{node: k, c: memrank.ProposedConcept{Name: t.titles[k.id],
						Notation: m.Notation, Alt: m.Alt, ExactMatch: m.ExactMatch}})
				}
			}
			if err := walk(k.id, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if root == "" {
		return nil, nil
	}
	return out, walk(root, 0)
}

// importProposalEntry is the scheme entry when id is an import proposal (an inert chunk
// under a scheme document's root carrying the import mark), else "".
func (d *Document) importProposalEntry(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope,
	t schemeAcceptTree, id string) (string, error) {
	n, ok := t.byID[id]
	if !t.inSchemeDoc || !ok || !memrank.IsInertEntityStatus(t.statuses[id]) {
		return "", nil
	}
	entry, ok := t.entryOfRoot[n.parent]
	if !ok {
		return "", nil
	}
	b, err := d.readBody(ctx, mscope, key, id)
	if err != nil {
		return "", err
	}
	var m schemeImportMark
	if !proposalMark(b.Fields, schemeImportField, &m) {
		return "", nil
	}
	if ok, err := d.isRecordedImport(ctx, key, id, entry); err != nil || !ok {
		return "", err
	}
	return entry, nil
}

// checkedImport is an import the accept may put in force: its scheme, its members with
// the directives each gets, and the warnings Check gave.
type checkedImport struct {
	scheme   memrank.OntologyScheme
	root     string
	members  []importMember
	dirs     [][]string
	warnings []string
}

// checkSchemeImport runs the accept's checks on import proposal self. Reads only.
func (d *Document) checkSchemeImport(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope,
	read OntologyRead, t schemeAcceptTree, self proposalNode, mark schemeImportMark) (checkedImport, error) {
	var ci checkedImport
	entry, underRoot := t.entryOfRoot[self.parent]
	if !t.inSchemeDoc || !underRoot || entry != mark.Scheme {
		return ci, fmt.Errorf("%w: an import proposal is filed under the root of its scheme's document", ErrSchemeProposalInvalid)
	}
	if ok, err := d.isRecordedImport(ctx, key, self.id, entry); err != nil {
		return ci, err
	} else if !ok {
		return ci, fmt.Errorf("%w: this chunk carries an import mark, but import_scheme did not file it; reject it",
			ErrSchemeProposalInvalid)
	}
	ci.root = self.parent
	found := false
	for _, s := range read.Schemes {
		if s.ChunkID == entry {
			ci.scheme, found = s, true
		}
	}
	if !found || ci.scheme.Document == "" {
		return ci, fmt.Errorf("%w: its scheme is not in force", ErrSchemeProposalInvalid)
	}
	if ci.scheme.EntryStatus != "" {
		return ci, fmt.Errorf("%w: the scheme %s is retired; nothing new is placed under a retired entry",
			ErrSchemeProposalInvalid, ci.scheme.Name)
	}
	members, err := d.schemeImportMembers(ctx, key, mscope, t, self.id)
	if err != nil {
		return ci, err
	}
	inForce := map[string]memrank.OntologyConcept{}
	taken := map[string]bool{}
	for _, c := range ci.scheme.Concepts {
		inForce[c.ChunkID] = c
		taken[c.Tag] = true
	}
	paths := map[string][]string{}
	adopted := ci.scheme.Origin == memrank.SchemeOriginAdopted
	for _, m := range members {
		p := memrank.SchemeProposal{Name: ci.scheme.Name, Concepts: []memrank.ProposedConcept{m.c}}
		w, err := p.Check()
		if err != nil {
			return ci, fmt.Errorf("%w: %s: %v", ErrSchemeProposalInvalid, m.c.Name, err)
		}
		ci.warnings = append(ci.warnings, w...)
		c := p.Concepts[0]
		var parentPath []string
		parent := m.node.parent
		if pp, ok := paths[parent]; ok {
			parentPath = pp
		} else if parent != self.id && parent != ci.root {
			ex, ok := inForce[parent]
			switch {
			case !ok:
				return ci, fmt.Errorf("%w: %s is filed under %s, which is neither in force nor part of this import; accept "+
					"or reject that one first", ErrSchemeProposalInvalid, c.Name, t.titles[parent])
			case ex.EntryStatus != "":
				return ci, fmt.Errorf("%w: %s is filed under %s, which is retired; nothing new is placed under a retired entry",
					ErrSchemeProposalInvalid, c.Name, ex.Name)
			}
			parentPath = ex.Path
		}
		if len(parentPath) >= memrank.SchemeMaxDepth {
			// The reader lifts a concept past the deepest level beside its parent.
			parentPath = parentPath[:memrank.SchemeMaxDepth-1]
		}
		full := append(append([]string{}, parentPath...), c.Name)
		tag := memrank.MirrorTag(ci.scheme.Name, full)
		if taken[tag] {
			return ci, fmt.Errorf("%w: the tag %s is taken already; reject the concept of the import that would take it "+
				"again (%s)", ErrSchemeProposalInvalid, tag, c.Name)
		}
		taken[tag], paths[m.node.id] = true, full
		dirs := c.Directives()
		if adopted {
			dirs = append(dirs, "@"+memrank.LockedDirective)
		}
		m.c = c
		ci.members = append(ci.members, m)
		ci.dirs = append(ci.dirs, dirs)
	}
	return ci, nil
}

// acceptSchemeImport accepts import proposal self and every concept it filed.
func (d *Document) acceptSchemeImport(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope,
	read OntologyRead, t schemeAcceptTree, self proposalNode, mark schemeImportMark) (SchemeAcceptReport, error) {
	var rep SchemeAcceptReport
	if !tools.IsOperatorPlane(ctx) {
		return rep, fmt.Errorf("%w: accepting a whole import is an operator's action, never a run's", ErrSchemeProposalInvalid)
	}
	ci, err := d.checkSchemeImport(ctx, key, mscope, read, t, self, mark)
	if err != nil {
		return rep, err
	}
	rep.Scheme, rep.Warnings = ci.scheme.Name, ci.warnings
	// Step 1: the final bodies, each chunk still a proposal.
	for i, m := range ci.members {
		body := acceptedBody(m.node.body.Body, ci.dirs[i])
		if body == strings.TrimSpace(m.node.body.Body) {
			continue
		}
		if err := d.writeProposalBody(ctx, key, mscope, m.node, body); err != nil {
			return rep, fmt.Errorf("prepared %d of %d concepts, then: %w; nothing is in force yet: accept again", i, len(ci.members), err)
		}
	}
	// Step 2: in force at once.
	ids := make([]string, len(ci.members))
	for i, m := range ci.members {
		ids[i] = m.node.id
	}
	if err := d.withSqlTxn(ctx, key, func(txn string) error { return d.flipSchemeImport(ctx, txn, ci.root, self.id, ids) }); err != nil {
		return rep, err
	}
	rep.Concepts = len(ids)
	// Tidying, best effort (the file comment says why either may fail harmlessly).
	rep.Warnings = append(rep.Warnings, d.removeEmptyImport(ctx, key, mscope, self.id)...)
	kept := 0
	for i, m := range ci.members {
		body := acceptedBody(m.node.body.Body, ci.dirs[i])
		if err := d.writeBody(ctx, mscope, key, m.node.id, "", body, withoutMark(m.node.body.Fields, conceptProposalField)); err != nil {
			kept++
		}
	}
	if kept > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("%d concepts in force keep their proposal mark in their fields; it is not read", kept))
	}
	return rep, nil
}

// removeEmptyImport deletes the accepted import proposal and its record, unless a chunk
// filed under it some other way is still there: that one is reviewed on its own, under
// the proposal, which stays. Returns the warnings the accept reports.
func (d *Document) removeEmptyImport(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, id string) []string {
	res, err := d.query(ctx, key, `SELECT count(*) FROM chunks WHERE chunks.deleted_at IS NULL AND parent_id = ?`, id)
	if err != nil || len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return []string{"the import proposal could not be checked for what is left under it; it stays"}
	}
	if n := asInt(res.Rows[0][0]); n > 0 {
		return []string{fmt.Sprintf("%d chunk(s) under the import proposal were not filed by the import; they stay "+
			"proposals under it, to accept or reject on their own", n)}
	}
	if _, err := d.cascadeDeleteChunks(ctx, key, mscope, []string{id}); err != nil {
		return []string{"the empty import proposal could not be removed (" + err.Error() + "); accept it again to remove it"}
	}
	if err := d.exec(ctx, key, `DELETE FROM scheme_imports WHERE chunk_id = ?`, id); err != nil {
		return []string{"the import record could not be removed; it names a chunk that is gone, and is not read"}
	}
	return nil
}

// writeProposalBody is step 1 for one concept: update_chunk's write of its body, its
// fields as stored (the mark kept) and its status untouched, at the revision read now.
// Called past update_chunk's gates: they guard entries in force (a plan, a re-tag, a
// lock), and this chunk is a proposal before and after. Through Execute each write would
// read the whole ontology again, which made a large import's accept quadratic.
func (d *Document) writeProposalBody(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, n proposalNode, body string) error {
	row, ok, err := d.getChunkRow(ctx, key, n.id)
	if err != nil {
		return err
	}
	if !ok || !strings.EqualFold(row.Status, memrank.OntologyStatusProposed) {
		return fmt.Errorf("%w: its concepts changed while it was read; try again", ErrSchemeProposalInvalid)
	}
	rev := row.Revision
	in := docInput{ID: n.id, Body: body, Fields: n.body.Fields, Revision: &rev}
	present := map[string]json.RawMessage{"body": json.RawMessage(`""`), "fields": json.RawMessage(`{}`)}
	res, err := d.writeChunkUpdate(ctx, key, mscope, row, in, present, nil, false, nil, row.ValidAt, row.InvalidAt, false, false)
	if err != nil {
		return err
	}
	if res.IsError {
		return errors.New(res.Text)
	}
	return nil
}

// flipSchemeImport is step 2, inside transaction txn: every concept of ids leaves the
// proposed status, refused unless each still has it, and the import proposal's children
// move to the root after its current children.
func (d *Document) flipSchemeImport(ctx context.Context, txn, root, container string, ids []string) error {
	now := time.Now().UnixNano()
	for start := 0; start < len(ids); start += schemeImportInBatch {
		part := ids[start:min(start+schemeImportInBatch, len(ids))]
		ph, args := inPlaceholders(part)
		res, err := d.queryTxn(ctx, txn, `SELECT count(*) FROM chunks WHERE chunks.deleted_at IS NULL AND status = ? AND id IN (`+ph+`)`,
			append([]any{memrank.OntologyStatusProposed}, args...)...)
		if err != nil {
			return err
		}
		if len(res.Rows) == 0 || len(res.Rows[0]) == 0 || asInt(res.Rows[0][0]) != len(part) {
			return fmt.Errorf("%w: its concepts changed while it was accepted; try again", ErrSchemeProposalInvalid)
		}
		if err := d.execTxn(ctx, txn, `UPDATE chunks SET status = NULL, revision = revision + 1, updated_at = ? WHERE id IN (`+ph+`)`,
			append([]any{now}, args...)...); err != nil {
			return err
		}
	}
	res, err := d.queryTxn(ctx, txn, `SELECT coalesce(max(position), -1) FROM chunks WHERE parent_id = ?`, root)
	if err != nil {
		return err
	}
	base := -1
	if len(res.Rows) > 0 && len(res.Rows[0]) > 0 {
		base = asInt(res.Rows[0][0])
	}
	// Only the concepts checked above move: a chunk filed under the import proposal some
	// other way is no concept of the import, and stays where it was filed.
	for start := 0; start < len(ids); start += schemeImportInBatch {
		ph, args := inPlaceholders(ids[start:min(start+schemeImportInBatch, len(ids))])
		if err := d.execTxn(ctx, txn, `UPDATE chunks SET parent_id = ?, position = position + ?, updated_at = ? WHERE parent_id = ? AND id IN (`+ph+`)`,
			append([]any{root, base + 1, now, container}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

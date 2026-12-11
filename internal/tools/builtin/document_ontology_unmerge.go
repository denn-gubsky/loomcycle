package builtin

// document_ontology_unmerge.go — rolling a concept merge back, placements included (RFC
// HU P3 PR 2; plan /loomcycle/docs/rfc-hu-p3-plan, 3.2 and ruling Q2).
//
// WHY. A release rollback writes ontology entries only. Rolled back past a concept
// merge it unretires A and moves A's narrower concepts back under it, but A's
// placements would stay on B. RFC HU §11 asks that the rollback restore them.
//
// FOUND BY THE MERGE'S MARKERS, never by guessing (document_ontology_concept_merge.go):
// the job row (kind concept_merge, entry A, the cursor's into B), the statements it
// expired (judge_reason merged, judged_by the job's id), and their copies on B, each
// naming its original in attributes.revision_of. A rollback to release N undoes each
// finished concept merge recorded after release N whose concept N holds in force and
// that no unmerge job has undone yet; the merges are undone newest first.
//
// THE PLAN carries a fixed change, op unmerge, per such merge, counted (unmergeCounts).
// It REFUSES the rollback (invalid) when a concept merge of such a concept is still
// unfinished, when an unmerge of it is unfinished, and when a concept the rollback
// unretires carries @merged_into but no finished concept_merge job of it into that
// concept is recorded: the markers are missing, so the placements could not be found.
//
// EACH ORIGINAL, decided on what is stored now (unmergeDecide):
//
//	its copy on B is live, with the status the original had: the original is re-lived
//	(its judge fields taken back from the copy, which carried them) and the copy
//	expired with reason unmerged, judged_by the unmerge job;
//	no copy was made (the document was already on B) and the document still has a
//	live placement on B: the original is re-lived (its judge fields cleared: the
//	merge overwrote them and kept no copy of them), B's placement stays;
//	anything else — the copy was expired, rejected, accepted, demoted or deleted since,
//	or the document left B — is CHANGED SINCE: the original stays expired and the
//	copy as it is. The newer ruling on B is the newest word on that placement. Counted
//	and sampled as placements_changed_since;
//	its chunk or document was deleted since the merge (RFC HW marks the rows): never
//	re-lived, the copy left as it is. Counted as placements_deleted. A merged concept
//	deleted since refuses the plan: its placements would be put back on a deleted chunk.
//
// THE APPLY. After the rollback's entry writes (A unretired, @merged_into dropped, its
// narrower concepts moved back, which starts the ordinary re-tag job for their tags),
// each unmerge runs as an ontology job, concept_unmerge, under the ontology-rename lease:
// one transaction per original (copy expired, original re-lived, its document's tags),
// CAS on what was decided, so a statement changed in between is left as changed. The
// step walks the originals by id from a cursor kept on the job row, so a stopped job
// resumes where it was, and running it again redoes nothing: a re-lived original is no
// longer expired, a left one is decided the same way again.
//
// TAGS. The merge's re-tag moved A's tag to B's in every scope and recorded no row, so
// only what the statements mark can be restored: in the tenant scope, the tags of each
// document whose placement is restored (unmergeTags). A document left with no live
// placement on B has B's tag moved back to A's; one still on B keeps B's and gets A's.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

const (
	// ontologyJobKindConceptUnmerge restores what a concept merge moved, for a rollback.
	ontologyJobKindConceptUnmerge = "concept_unmerge"
	// conceptUnmergeReason is the judge_reason of a copy the unmerge expired.
	conceptUnmergeReason = "unmerged"
	// conceptUnmergeFirstStep is the unmerge job's only step.
	conceptUnmergeFirstStep = "placements"
)

// conceptUnmergeSteps is the unmerge job's steps.
func conceptUnmergeSteps() []renameStep {
	return []renameStep{{conceptUnmergeFirstStep, "chunk_edges", "to_id", true, conceptUnmergePlacements, nil}}
}

// unmergeOf is one finished concept merge a rollback undoes.
type unmergeOf struct {
	entry, name string // A, the merged concept
	into        string // B, by chunk id
	merge       string // the concept_merge job's id
}

// storedJob is an ontology_jobs row as the unmerge reads it.
type storedJob struct {
	id, kind, entry, state string
	cur                    renameCursor
	created                int64
}

// readJobsOfKind is every job row of kind, oldest first.
func (d *Document) readJobsOfKind(ctx context.Context, key sqlmem.ScopeKey, kind string) ([]storedJob, error) {
	res, err := d.planQuery(ctx, key, `SELECT id, entry, state, scope_cursor, created_at FROM ontology_jobs WHERE kind = ? ORDER BY created_at, id`, kind)
	if err != nil {
		return nil, err
	}
	out := make([]storedJob, 0, len(res.Rows))
	for _, r := range res.Rows {
		if len(r) < 5 {
			continue
		}
		j := storedJob{id: asStr(r[0]), kind: kind, entry: asStr(r[1]), state: asStr(r[2]), created: int64(asInt(r[4]))}
		_ = json.Unmarshal([]byte(asStr(r[3])), &j.cur)
		out = append(out, j)
	}
	return out, nil
}

// rollbackUnmerges lists the concept merges a rollback to release seq undoes (see the
// file comment), newest first, or refuses it. rel is the release, read the ontology in
// force.
func (d *Document) rollbackUnmerges(ctx context.Context, key sqlmem.ScopeKey, seq int64, rel *loadedRelease, read OntologyRead) ([]unmergeOf, error) {
	invalid := func(why string) error {
		return connector.WithMessage(connector.ErrOntologyPlanInvalid, "rolling back to release "+strconv.FormatInt(seq, 10)+": "+why)
	}
	res, err := d.planQuery(ctx, key, `SELECT created_at FROM ontology_releases WHERE seq = ? AND complete = 1`, seq)
	if err != nil {
		return nil, planReadErr(err)
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return nil, planReleaseErr(seq, connector.ErrOntologyReleaseNotFound)
	}
	since := int64(asInt(res.Rows[0][0]))
	merges, err := d.readJobsOfKind(ctx, key, ontologyJobKindConceptMerge)
	if err != nil {
		return nil, planReadErr(err)
	}
	unmerges, err := d.readJobsOfKind(ctx, key, ontologyJobKindConceptUnmerge)
	if err != nil {
		return nil, planReadErr(err)
	}
	// By the merge each undoes: a finished unmerge, else an unfinished one. An abandoned
	// one never wrote (its row is recorded after the rollback's entry writes, so none is
	// abandoned today; the rule keeps it from hiding a merge if one ever is).
	undone := map[string]storedJob{}
	for _, u := range unmerges {
		if prev, ok := undone[u.cur.Merge]; u.state == jobStateAbandoned || (ok && prev.state == jobStateDone) {
			continue
		}
		undone[u.cur.Merge] = u
	}
	inForceThen := func(id string) (string, bool) {
		it, ok := rel.items[id]
		return it.state.Name, ok && it.kind == planKindConcept && !memrank.IsRetiredEntityStatus(it.state.Status)
	}
	var out []unmergeOf
	found := map[string]string{} // A -> the into of a merge listed for it
	for i := len(merges) - 1; i >= 0; i-- {
		m := merges[i]
		if m.created <= since || m.state == jobStateAbandoned {
			continue
		}
		name, ok := inForceThen(m.entry)
		if !ok {
			continue
		}
		if m.state != jobStateDone {
			return nil, invalid("the merge of " + strconv.Quote(name) + " is unfinished (job " + m.id + ", " + m.state +
				"); finish it (POST /v1/_ontology/job/resume with id " + m.id + "), then plan the rollback again")
		}
		if u, ok := undone[m.id]; ok {
			if u.state == jobStateDone {
				continue
			}
			return nil, invalid("the unmerge of " + strconv.Quote(name) + " is unfinished (job " + u.id + ", " + u.state +
				"); finish it (POST /v1/_ontology/job/resume with id " + u.id + "), then plan the rollback again")
		}
		// A concept deleted since the merge (RFC HW: a delete marks the row) is not brought
		// back by the rollback under its own id, so its placements would be re-lived onto a
		// deleted chunk. Fail closed: restore it first.
		live, err := d.planCount(ctx, key, `SELECT count(*) FROM chunks c WHERE c.id = ? AND c.deleted_at IS NULL`, m.entry)
		if err != nil {
			return nil, planReadErr(err)
		}
		if live == 0 {
			return nil, invalid("the merged concept " + strconv.Quote(name) + " was deleted after the merge (job " + m.id +
				"), so its placements cannot be put back on it; restore the concept first, then plan the rollback again")
		}
		out = append(out, unmergeOf{entry: m.entry, name: name, into: m.cur.Into, merge: m.id})
		if _, seen := found[m.entry]; !seen {
			found[m.entry] = m.cur.Into
		}
	}
	// A concept the rollback unretires that says it was merged, with no merge recorded to
	// undo: its placements could not be found, so the rollback would strand them on B.
	for _, s := range read.Schemes {
		for _, c := range s.Concepts {
			if c.MergedInto == "" || c.EntryStatus == "" {
				continue
			}
			name, ok := inForceThen(c.ChunkID)
			if !ok {
				continue
			}
			if into, listed := found[c.ChunkID]; !listed || into != c.MergedInto {
				return nil, invalid("the concept " + strconv.Quote(name) + " carries @merged_into " + c.MergedInto +
					", and no finished concept merge of it into that concept is recorded since the release, so the rollback cannot find the placements " +
					"the merge moved; nothing would restore them. Move them back by hand (POST /v1/_ontology/placements), or roll back to a later release")
			}
		}
	}
	return out, nil
}

// unmergeItem is one original statement of a merge and what the unmerge does with it.
type unmergeItem struct {
	orig statementRow
	doc  string        // the original's document
	copy *statementRow // its copy on B, nil when none is stored
	// restore: the original is re-lived; expire: its copy is expired too.
	restore, expire bool
	// deleted: the original's chunk (or its document) is gone or deleted since the merge;
	// it is never re-lived, and its copy is left as it is.
	deleted bool
}

// unmergeOriginals is a page of the merge's originals after id after: the statements to
// A it expired as merged. Rows past the page come on the next call.
func (d *Document) unmergeOriginals(ctx context.Context, key sqlmem.ScopeKey, um unmergeOf, after string, limit int) ([]statementRow, []string, error) {
	res, err := d.planQuery(ctx, key, `SELECT `+statementCols+`, coalesce(c.document_id, '') FROM chunk_edges e LEFT JOIN chunks c ON c.id = e.from_id AND c.deleted_at IS NULL
		WHERE e.to_id = ? AND e.expired_at IS NOT NULL AND e.judge_reason = ? AND e.judged_by = ? AND e.id > ? ORDER BY e.id LIMIT `+strconv.Itoa(limit),
		um.entry, conceptMergeReason, um.merge, after)
	if err != nil {
		return nil, nil, err
	}
	var origs []statementRow
	var docs []string
	for _, r := range res.Rows {
		if len(r) < statementColCount+1 {
			continue
		}
		origs = append(origs, scanStatement(r[:statementColCount]))
		docs = append(docs, asStr(r[statementColCount]))
	}
	return origs, docs, nil
}

// unmergeDecide decides each original of a page (see the file comment).
func (d *Document) unmergeDecide(ctx context.Context, key sqlmem.ScopeKey, into string, origs []statementRow, docs []string) ([]unmergeItem, error) {
	items := make([]unmergeItem, len(origs))
	if len(origs) == 0 {
		return items, nil
	}
	var froms, live []string
	for i, o := range origs {
		items[i] = unmergeItem{orig: o, doc: docs[i]}
		froms = appendUnique(froms, o.FromID)
		if docs[i] != "" {
			live = appendUnique(live, docs[i])
		}
	}
	copyOf := map[string]*statementRow{}
	ph, fargs := inPlaceholders(froms)
	res, err := d.planQuery(ctx, key, `SELECT `+statementCols+` FROM chunk_edges e WHERE e.to_id = ? AND e.from_id IN (`+ph+`)`,
		append([]any{into}, fargs...)...)
	if err != nil {
		return nil, err
	}
	for _, r := range res.Rows {
		s := scanStatement(r)
		if of, _ := s.Attributes["revision_of"].(string); of != "" {
			c := s
			copyOf[of] = &c
		}
	}
	onInto := map[string]bool{}
	if len(live) > 0 {
		kph, kargs := d.subjectKinds(ctx)
		dph, dargs := inPlaceholders(live)
		res, err := d.planQuery(ctx, key, `SELECT DISTINCT c.document_id FROM chunk_edges e JOIN chunks c ON c.id = e.from_id AND c.deleted_at IS NULL
			WHERE e.to_id = ? AND e.kind IN (`+kph+`) AND e.expired_at IS NULL AND e.status IN ('`+edgeStatusAsserted+`', '`+edgeStatusProposed+`')
			AND c.document_id IN (`+dph+`)`, append(append([]any{into}, kargs...), dargs...)...)
		if err != nil {
			return nil, err
		}
		for _, r := range res.Rows {
			onInto[asStr(r[0])] = true
		}
	}
	for i := range items {
		it := &items[i]
		it.copy = copyOf[it.orig.ID]
		switch {
		case it.doc == "":
			// Its chunk is deleted (a deleted document marks its chunks too) or gone: a
			// placement of a deleted document is never re-lived.
			it.deleted = true
		case it.copy != nil:
			it.restore = it.copy.ExpiredAt == nil && it.copy.Status == it.orig.Status
			it.expire = it.restore
		default:
			it.restore = onInto[it.doc]
		}
	}
	return items, nil
}

// unmergeCounts are an unmerge's own counts: the placements it restores (by status), the
// copies on B it expires, the placements changed since (left as they are), and the
// tenant-scope tag rows it moves back.
func (d *Document) unmergeCounts(ctx context.Context, key sqlmem.ScopeKey, um unmergeOf, aTag, bTag string) (map[string]connector.OntologyPlanCount, error) {
	restored := connector.OntologyPlanCount{Effect: connector.OntologyEffectStale, ByStatus: map[string]int{}}
	expired := connector.OntologyPlanCount{Effect: connector.OntologyEffectStale}
	changed := connector.OntologyPlanCount{Effect: connector.OntologyEffectKept}
	deletedSince := connector.OntologyPlanCount{Effect: connector.OntologyEffectKept}
	tagged := connector.OntologyPlanCount{Effect: connector.OntologyEffectStale}
	tagDocs := map[string]bool{} // a document's tags count once, however many of its chunks were placed
	tally := func(c *connector.OntologyPlanCount, id string) {
		c.N++
		c.TenantScope++
		if len(c.Sample) < ontologyPlanSample {
			c.Sample = append(c.Sample, id)
		}
	}
	for after := ""; ; {
		origs, docs, err := d.unmergeOriginals(ctx, key, um, after, renameBatch)
		if err != nil {
			return nil, err
		}
		if len(origs) == 0 {
			break
		}
		items, err := d.unmergeDecide(ctx, key, um.into, origs, docs)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			switch {
			case it.deleted:
				tally(&deletedSince, it.orig.ID)
				continue
			case !it.restore:
				tally(&changed, it.orig.ID)
				continue
			case it.expire:
				tally(&expired, it.copy.ID)
			}
			tally(&restored, it.orig.ID)
			restored.ByStatus[it.orig.Status]++
			if aTag != "" && bTag != "" && it.doc != "" && !tagDocs[it.doc] {
				tagDocs[it.doc] = true
				n, err := d.planCount(ctx, key, `SELECT count(*) FROM document_tags WHERE document_id = ? AND tag = ?`, it.doc, bTag)
				if err != nil {
					return nil, err
				}
				m, err := d.planCount(ctx, key, `SELECT count(*) FROM chunk_tags t JOIN chunks c ON c.id = t.chunk_id AND c.deleted_at IS NULL WHERE c.document_id = ? AND t.tag = ?`, it.doc, bTag)
				if err != nil {
					return nil, err
				}
				tagged.N += n + m
				tagged.TenantScope += n + m
			}
		}
		after = origs[len(origs)-1].ID
	}
	return map[string]connector.OntologyPlanCount{"placements_restored": restored, "placements_on_into_expired": expired,
		"placements_changed_since": changed, "placements_deleted": deletedSince, "tags_restored": tagged}, nil
}

// unmergeTags is the tag move an unmerge makes for the documents it restores: B's tag,
// as the ontology in force reads it, to A's. "" for either when it is not read.
func unmergeTags(read OntologyRead, um unmergeOf) (aTag, bTag string) {
	tags := ontologyConceptTags(read)
	return tags[um.entry], tags[um.into]
}

// unmergePlan is the fixed planned change of one unmerge.
func (d *Document) unmergePlan(ctx context.Context, key sqlmem.ScopeKey, seq int64, um unmergeOf, read OntologyRead) (connector.OntologyPlannedChange, error) {
	aTag, bTag := unmergeTags(read, um)
	counts, err := d.unmergeCounts(ctx, key, um, aTag, bTag)
	if err != nil {
		return connector.OntologyPlannedChange{}, planReadErr(err)
	}
	if bTag != "" {
		n, err := d.unmergeTagsNotRestored(ctx, key, bTag)
		if err != nil {
			return connector.OntologyPlannedChange{}, planReadErr(err)
		}
		counts["tags_not_restored"] = connector.OntologyPlanCount{N: n, OtherScopes: n, Effect: connector.OntologyEffectKept}
	}
	intoName := um.into
	if e, ok := planEntries(read)[um.into]; ok {
		intoName = e.Name
	}
	a, b := strconv.Quote(um.name), strconv.Quote(intoName)
	job := &connector.OntologyRenameJobPlan{Kind: ontologyJobKindConceptUnmerge, Runnable: true,
		Steps: []connector.OntologyRenameJobStep{{Name: conceptUnmergeFirstStep, TenantScope: counts["placements_restored"].N}}}
	if aTag != "" && bTag != "" {
		job.TagMoves = []connector.OntologyTagMove{{From: bTag, To: aTag}}
	}
	notes := []string{
		"undoes the merge of " + a + " into " + b + " (job " + um.merge + "): each placement the merge moved to " + b +
			" goes back to " + a + ", and its copy on " + b + " is expired as unmerged",
		"a copy changed since the merge (expired, rejected, accepted or deleted), or a document no longer on " + b +
			", is left as it is, and its original stays expired (placements_changed_since)",
		"a placement whose document or chunk was deleted since the merge is never re-lived (placements_deleted)",
		"tags: in the tenant scope, each restored document's tag of " + b + " goes back to " + a + "'s" +
			" (kept as well while the document is still on " + b + "); in user and agent scopes the merge recorded no tag row, so their tags stay on " + b +
			" (tags_not_restored: the rows tagged " + b + " there, those that were on it all along included); re-tag them by hand",
	}
	return connector.OntologyPlannedChange{Op: connector.OntologyPlanUnmerge, Release: seq, Risk: connector.OntologyRiskStales,
		Entry:  connector.OntologyPlanEntry{ChunkID: um.entry, Name: um.name, Section: memrank.SectionSchemes, Kind: planKindConcept},
		Counts: counts, Notes: notes, Job: job}, nil
}

// unmergeTagsNotRestored counts the document and chunk tag rows tagged bTag in the
// tenant's user and agent scopes: the unmerge leaves them on B, since the merge recorded
// which of them it moved nowhere (ruled 2026-12-11: tenant scope only, no new record).
// A scope with no documents, or whose tables are missing, counts nothing.
func (d *Document) unmergeTagsNotRestored(ctx context.Context, key sqlmem.ScopeKey, bTag string) (int, error) {
	names, byName, err := d.renameScopeNames(ctx, key)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, name := range names[1:] { // names[0] is the tenant scope
		sc, ok, err := d.renameScopeAt(ctx, key, "", name, byName)
		if err != nil {
			return 0, err
		}
		if !ok {
			continue
		}
		for _, stmt := range []string{`SELECT count(*) FROM document_tags WHERE tag = ?`, `SELECT count(*) FROM chunk_tags WHERE tag = ?`} {
			n, err := d.planCount(ctx, sc.key, stmt, bTag)
			if err != nil {
				return 0, err
			}
			total += n
		}
	}
	return total, nil
}

// subjectKindSet is the subject relation's kinds as placeholders and their arguments.
type subjectKindSet struct {
	ph   string
	args []any
}

// errUnmergeChanged rolls back one original's transaction: what was decided changed.
var errUnmergeChanged = errors.New("unmerge: the statement changed while it was restored")

// conceptUnmergePlacements restores the merge's originals, a page at a time from the
// job's cursor (j.Doc, the last original decided), one transaction per original.
func conceptUnmergePlacements(d *Document, ctx context.Context, sc renameScope, j *ontologyJob, deadline time.Time) (int, bool, error) {
	um := unmergeOf{entry: j.Entry, into: j.Into, merge: j.Merge}
	var aTag, bTag string
	if len(j.From) == 1 && len(j.ToTags) == 1 {
		bTag, aTag = j.From[0], j.ToTags[0]
	}
	// Read before any transaction: a SQLite scope has one connection, so the ontology
	// read behind the kinds cannot run inside one.
	var kinds subjectKindSet
	kinds.ph, kinds.args = d.subjectKinds(ctx)
	moved := 0
	for {
		if pastDeadline(ctx, deadline) {
			return moved, false, nil
		}
		origs, docs, err := d.unmergeOriginals(ctx, sc.key, um, j.Doc, renameBatch)
		if schemaMissing(err) {
			j.Doc = ""
			return moved, true, nil
		}
		if err != nil {
			return moved, false, err
		}
		if len(origs) == 0 {
			j.Doc = ""
			return moved, true, nil
		}
		items, err := d.unmergeDecide(ctx, sc.key, um.into, origs, docs)
		if err != nil {
			return moved, false, err
		}
		for _, it := range items {
			if pastDeadline(ctx, deadline) {
				return moved, false, nil
			}
			if it.restore {
				err := d.withSqlTxn(ctx, sc.key, func(tx string) error { return d.restoreOriginal(ctx, tx, j, it, kinds, aTag, bTag) })
				switch {
				case errors.Is(err, errUnmergeChanged):
				case err != nil:
					return moved, false, err
				default:
					moved++
				}
			}
			j.Doc = it.orig.ID
		}
	}
}

// restoreOriginal writes one decided original in transaction tx: its copy expired (when
// decided), the original re-lived, and its document's tags moved back. Each write is
// conditional on what was decided; errUnmergeChanged when one finds otherwise.
func (d *Document) restoreOriginal(ctx context.Context, tx string, j *ontologyJob, it unmergeItem, kinds subjectKindSet, aTag, bTag string) error {
	now := time.Now().UnixNano()
	var judgedAt, judgeReason, judgedBy any
	if it.expire {
		r, err := d.docSQL().ExecTxn(ctx, tx, d.docSQL().Rebind(`UPDATE chunk_edges SET expired_at = ?, judged_at = ?, judge_reason = ?, judged_by = ? WHERE `+statementLiveCAS),
			[]any{now, now, conceptUnmergeReason, j.ID, it.copy.ID, it.copy.Status}, 0)
		if err != nil {
			return err
		}
		if r.RowsAffected == 0 {
			return errUnmergeChanged
		}
		// The merge overwrote the original's judge fields; its copy carried them.
		if it.copy.JudgedAt != nil {
			judgedAt = *it.copy.JudgedAt
		}
		judgeReason, judgedBy = nullIfEmpty(it.copy.JudgeReason), nullIfEmpty(it.copy.JudgedBy)
	}
	r, err := d.docSQL().ExecTxn(ctx, tx, d.docSQL().Rebind(`UPDATE chunk_edges SET expired_at = NULL, judged_at = ?, judge_reason = ?, judged_by = ?
		WHERE id = ? AND expired_at IS NOT NULL AND judge_reason = ? AND judged_by = ?`),
		[]any{judgedAt, judgeReason, judgedBy, it.orig.ID, conceptMergeReason, j.Merge}, 0)
	if err != nil {
		return err
	}
	if r.RowsAffected == 0 {
		return errUnmergeChanged
	}
	if aTag == "" || bTag == "" || it.doc == "" {
		return nil
	}
	return d.unmergeDocTags(ctx, tx, kinds, j.Into, it.doc, aTag, bTag)
}

// unmergeDocTags gives doc's rows tagged bTag the tag aTag (document_tags, and
// chunk_tags of its chunks), and drops bTag where the document has no live placement on
// into any more.
func (d *Document) unmergeDocTags(ctx context.Context, tx string, kinds subjectKindSet, into, doc, aTag, bTag string) error {
	res, err := d.queryTxn(ctx, tx, `SELECT count(*) FROM chunk_edges e JOIN chunks c ON c.id = e.from_id AND c.deleted_at IS NULL WHERE e.to_id = ? AND e.kind IN (`+kinds.ph+`)
		AND e.expired_at IS NULL AND e.status IN ('`+edgeStatusAsserted+`', '`+edgeStatusProposed+`') AND c.document_id = ?`,
		append(append([]any{into}, kinds.args...), doc)...)
	if err != nil {
		return err
	}
	stillOn := len(res.Rows) > 0 && len(res.Rows[0]) > 0 && asInt(res.Rows[0][0]) > 0
	for _, t := range []struct{ table, idCol, ids string }{
		{"document_tags", "document_id", `?`},
		{"chunk_tags", "chunk_id", `SELECT id FROM chunks WHERE document_id = ? AND deleted_at IS NULL`},
	} {
		if err := d.execTxn(ctx, tx, `INSERT INTO `+t.table+` (`+t.idCol+`, tag) SELECT b.`+t.idCol+`, ? FROM `+t.table+` b
			WHERE b.tag = ? AND b.`+t.idCol+` IN (`+t.ids+`) AND NOT EXISTS (SELECT 1 FROM `+t.table+` x WHERE x.`+t.idCol+` = b.`+t.idCol+` AND x.tag = ?)`,
			aTag, bTag, doc, aTag); err != nil {
			return err
		}
		if !stillOn {
			if err := d.execTxn(ctx, tx, `DELETE FROM `+t.table+` WHERE tag = ? AND `+t.idCol+` IN (`+t.ids+`)`, bTag, doc); err != nil {
				return err
			}
		}
	}
	return nil
}

// conceptUnmergeLanded: an unmerge is recorded after the rollback's entry writes, so a
// pending one always has its ontology write behind it.
func conceptUnmergeLanded(OntologyRead, *ontologyJob) bool { return true }

// runConceptUnmerge starts the unmerge job of um and gives it a slice, under the
// ontology-rename lease. The ontology is read now, after the rollback's entry writes, for
// A's and B's tags.
func (d *Document) runConceptUnmerge(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, um unmergeOf) (*connector.OntologyJobStatus, error) {
	const op = "rollback"
	if d.unmergeStartHook != nil {
		d.unmergeStartHook()
	}
	start, r := d.beginOntologyJob(ctx, key, mscope, op)
	if r != nil {
		return nil, fmt.Errorf("the unmerge of %s could not start: %s", strconv.Quote(um.name), r.Text)
	}
	defer start.release(ctx, d, key)
	read, err := d.ontologyForKey(noWrites(ctx), key, mscope, memrank.OntologyPath, nil)
	if err != nil {
		return nil, fmt.Errorf("the unmerge of %s could not read the ontology: %w", strconv.Quote(um.name), err)
	}
	aTag, bTag := unmergeTags(read, um)
	j := &ontologyJob{ID: newDocID(), Kind: ontologyJobKindConceptUnmerge, Entry: um.entry, From: []string{bTag}, ToTags: []string{aTag},
		To: aTag, Into: um.into, Merge: um.merge, State: jobStateRunning, Step: conceptUnmergeFirstStep, Counts: map[string]int{}}
	if err := d.recordUnmergeJob(ctx, key, j); err != nil {
		return nil, fmt.Errorf("the unmerge of %s could not record its job: %w", strconv.Quote(um.name), err)
	}
	return d.runOntologyJob(ctx, key, mscope, j).status(), nil
}

// recordUnmergeJob writes the unmerge job's row, running: its ontology write (the
// rollback's) is behind it. from_names holds B's tag, to_name A's, as a JSON array each.
func (d *Document) recordUnmergeJob(ctx context.Context, key sqlmem.ScopeKey, j *ontologyJob) error {
	from, _ := json.Marshal(j.From)
	to, _ := json.Marshal(j.ToTags)
	now := time.Now().UnixNano()
	return d.exec(ctx, key, `INSERT INTO ontology_jobs (id, kind, entry, from_names, to_name, state, step, scope_cursor, counts, error, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)`,
		j.ID, j.Kind, j.Entry, string(from), string(to), j.State, j.Step, j.cursor(), "{}", now, now)
}

// stripMergedInto is body without its @merged_into line, trailing newlines trimmed.
func stripMergedInto(body string) string {
	var kept []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "@"+memrank.MergedIntoDirective) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimRight(strings.Join(kept, "\n"), "\n")
}

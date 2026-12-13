package builtin

// document_ontology_concept_merge.go — merging two concepts of one scheme (RFC HU P3;
// plan /loomcycle/docs/rfc-hu-p3-plan, 3.1, rulings Q1 and Q2).
//
// WHAT IT IS. The plan op merge, {op: merge, entry: A, into: B}, for two concepts of
// one scheme. A's own placements (the subject statements to A) are re-pointed to B, A's
// narrower concepts move under B and keep their own placements (ruling Q1), every tag
// at or under A's becomes B's with the same rest, and A is retired with
// `@merged_into <B's chunk id>`. It is a fourth kind of ontology job, concept_merge,
// run with the class jobs' machinery (ontology_jobs, the lease ontology-rename, 20 s
// slices, the walk over the tenant scope then every user and agent scope).
//
// CHECKED when planned and again when applied (the apply plans it again, under the
// lease): both are concepts in force, of the same scheme in force; they differ; B is not
// under A; neither, nor anything under A, is @locked, and neither scheme is @locked or
// @origin adopted (entry_locked, as node_stats treats them); no narrower concept of A
// has the name of one already under B, whose tags would then be one.
//
// HOW AN OPERATOR APPLIES ONE. update_chunk on A with merge_into B and the plan's
// fingerprint (and nothing else to write): POST /v1/_document or the MCP document
// tool, the path a retire already takes from the Ontology page. Always gated by the
// fingerprint: a merge is never risk none. Off the run plane only.
//
// THE FIRST WRITE, under the lease, after the job row (pending): A is retired with
// @merged_into B. The retire does not cascade to A's narrower concepts, which the
// job's first step moves under B; a write that never lands leaves the row pending, and
// the next job call abandons it (conceptMergeLanded). Moving the narrower concepts in
// the job rather than before the retire means an interrupted apply can never leave
// them moved with their documents' tags still naming the old place.
//
// THE STEPS, resumable by construction:
//
//	narrower (tenant only): each concept directly under A moves under B, after B's own;
//	placements (tenant only): each live asserted or proposed subject statement to A is
//	copied to B (attributes.revision_of naming it; status, method and ruling travel)
//	and expired with reason "merged", judged_by the job's id. A document already on B
//	gets no copy: its statement to A is only expired. A statement whose copy's key is
//	held by an expired or rejected statement stays on A (placements_left): copying would
//	revive or overrule a ruling;
//	chunk_tags, document_tags, classification_tags: the concept re-tag job's own steps,
//	A's tag to B's, in every scope (user and agent scopes keep tag placements only, RFC
//	HU §12).
//
// THE FINISH: an apply release, as a class job takes. A stays retired, never deleted, so
// a rollback can find it. What a rollback needs to undo the merge (RFC HU P3 PR 2):
// the job row (kind concept_merge, entry A, the cursor's into B), A's @merged_into, the
// statements expired with judge_reason merged and judged_by the job id, and their
// copies, each naming its original in attributes.revision_of.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	// ontologyJobKindConceptMerge folds one concept into another of its scheme.
	ontologyJobKindConceptMerge = "concept_merge"
	// conceptMergeReason is the judge_reason of a statement the merge expired.
	conceptMergeReason = "merged"
)

// conceptMergeFirstStep is the step a concept merge's job starts at.
const conceptMergeFirstStep = "narrower"

// conceptMergeSteps is the job's steps: the two tenant-only ones, then the re-tag job's.
// A function, not a var: the steps move chunks through move_chunk, which can start a
// job, which reads the steps (a package-level var would be an initialisation cycle).
func conceptMergeSteps() []renameStep {
	return append([]renameStep{
		{conceptMergeFirstStep, "", "", true, conceptMergeNarrower, nil},
		{"placements", "chunk_edges", "to_id", true, conceptMergePlacements, nil},
	}, retagSteps...)
}

// resolveConceptMerge checks a concept merge against the read and records it on the
// overlay: A's narrower concepts under B, and A read as gone, as a retirement reads it.
func resolveConceptMerge(at string, p *plannedChange, before OntologyRead, rows planRows, entries map[string]planEntry, ov *ontologyOverlay) error {
	invalid := func(why string) error { return connector.WithMessage(connector.ErrOntologyPlanInvalid, at+": "+why) }
	a := p.entry
	into, ok := entries[strings.TrimSpace(p.in.Into)]
	if !ok || into.Kind != planKindConcept {
		return connector.WithMessage(connector.ErrOntologyPlanNotFound,
			at+": into "+strconv.Quote(p.in.Into)+" is not a concept in force of the tenant ontology")
	}
	if into.ChunkID == a.ChunkID {
		return invalid("a concept is not merged into itself")
	}
	type held struct {
		scheme  memrank.OntologyScheme
		concept memrank.OntologyConcept
	}
	where := map[string]held{}
	for _, s := range before.Schemes {
		for _, c := range s.Concepts {
			if c.ChunkID != "" {
				where[c.ChunkID] = held{s, c}
			}
		}
	}
	ha, hb := where[a.ChunkID], where[into.ChunkID]
	if ha.scheme.ChunkID == "" || ha.scheme.ChunkID != hb.scheme.ChunkID {
		return invalid("the concepts " + strconv.Quote(a.Name) + " and " + strconv.Quote(into.Name) +
			" are of different schemes; only two concepts of one scheme are merged")
	}
	for _, h := range []held{ha, hb} {
		switch {
		case h.concept.EntryStatus != "" || h.scheme.EntryStatus != "":
			return invalid("entry_retired: the concept " + strconv.Quote(h.concept.Name) + " is retired; both concepts of a merge are in force")
		case h.scheme.Origin == memrank.SchemeOriginAdopted || h.concept.Origin == memrank.SchemeOriginAdopted:
			return invalid(entryLockedCode + ": the scheme " + strconv.Quote(h.scheme.Name) +
				" is @origin adopted; a published scheme's concepts are not merged")
		case h.scheme.Locked:
			return invalid(entryLockedCode + ": the scheme " + strconv.Quote(h.scheme.Name) + " carries @locked; its concepts are not merged")
		}
	}
	// A locked entry, and every entry above it, keeps its place: A goes, and everything
	// under it moves. B only gains children, but a locked concept is not merged into.
	if locked := lockedIn(p.subtree, entries); len(locked) > 0 {
		return invalid(entryLockedCode + ": " + lockedWho(a.ChunkID, locked) + "; it is not merged")
	}
	if into.locked {
		return invalid(entryLockedCode + ": the concept " + strconv.Quote(into.Name) + " carries @locked; nothing is merged into it")
	}
	for _, id := range p.subtree {
		if id == into.ChunkID {
			return invalid("the concept " + strconv.Quote(into.Name) + " is under " + strconv.Quote(a.Name) +
				"; a concept is not merged into one of its own narrower concepts")
		}
	}
	taken := map[string]bool{}
	for _, k := range rows.kids[into.ChunkID] {
		if e, ok := entries[k]; ok && e.Kind == planKindConcept {
			taken[strings.ToLower(e.Name)] = true
		}
	}
	for _, k := range rows.kids[a.ChunkID] {
		e, ok := entries[k]
		if !ok || e.Kind != planKindConcept {
			continue
		}
		if taken[strings.ToLower(e.Name)] {
			return invalid("the narrower concept " + strconv.Quote(e.Name) + " of " + strconv.Quote(a.Name) + " has the name of one already under " +
				strconv.Quote(into.Name) + ", and the two would have one tag; rename one of them first")
		}
		p.narrower = append(p.narrower, k)
		ov.parents[k] = into.ChunkID
	}
	p.into = into
	ov.gone[a.ChunkID] = true
	return nil
}

// conceptMergeTagMove is the tag move a concept merge makes: A's tag, and every tag
// under it (its narrower concepts move under B), to B's.
func conceptMergeTagMove(p *plannedChange) []tagMove {
	return []tagMove{{from: p.entry.tag, to: p.into.tag}}
}

// subjectKinds is the subject relation and its declared sub-kinds: a placement.
func (d *Document) subjectKinds(ctx context.Context) (string, []any) {
	kinds, _ := d.expandKindFilter(ctx, []string{"subject"})
	return inPlaceholders(kinds)
}

// conceptMergeLive is the condition on e for a placement on concept ? the merge moves:
// a live subject statement, asserted or proposed. kph names the subject kinds.
func conceptMergeLive(kph string) string {
	return `e.to_id = ? AND e.kind IN (` + kph + `) AND e.expired_at IS NULL AND e.status IN ('` +
		edgeStatusAsserted + `', '` + edgeStatusProposed + `')`
}

// conceptMergeKeyRuled is the condition on e that its copy onto concept ? would take a
// key an expired or rejected statement holds: such a placement stays on A.
const conceptMergeKeyRuled = `EXISTS (SELECT 1 FROM chunk_edges h WHERE h.from_id = e.from_id AND h.to_id = ? AND h.kind = e.kind
	AND COALESCE(h.valid_at, 0) = COALESCE(e.valid_at, 0) AND h.discriminator = e.discriminator
	AND (h.expired_at IS NOT NULL OR h.status NOT IN ('` + edgeStatusAsserted + `', '` + edgeStatusProposed + `')))`

// conceptMergeOnInto is the condition on e (with its from chunk c) that its document is
// already placed on concept ?: a live asserted or proposed subject statement from any of
// its chunks. kph names the subject kinds.
func conceptMergeOnInto(kph string) string {
	return `EXISTS (SELECT 1 FROM chunk_edges b JOIN chunks bc ON bc.id = b.from_id WHERE b.to_id = ? AND b.kind IN (` + kph + `)
		AND b.expired_at IS NULL AND b.status IN ('` + edgeStatusAsserted + `', '` + edgeStatusProposed + `') AND bc.document_id = c.document_id)`
}

// countConceptMerge adds a concept merge's own counts: A's placements (by status), how
// many of them are of a document already on B (expired only), how many stay on A, and
// A's narrower concepts. In the tenant scope: placements are tenant-scope statements.
func (d *Document) countConceptMerge(ctx context.Context, key sqlmem.ScopeKey, p *plannedChange) error {
	kph, kargs := d.subjectKinds(ctx)
	a, b := p.entry.ChunkID, p.into.ChunkID
	live := conceptMergeLive(kph)
	liveArgs := append([]any{a}, kargs...)
	n, by, err := d.planStatusCounts(ctx, key, live, liveArgs)
	if err != nil {
		return fmt.Errorf("placements: %w", err)
	}
	var sample []string
	if n > 0 {
		if sample, err = d.planIDs(ctx, key, `SELECT e.id FROM chunk_edges e WHERE `+live+` ORDER BY e.id`, liveArgs...); err != nil {
			return fmt.Errorf("placements: %w", err)
		}
	}
	p.add("placements", true, n, by, sample)
	for _, c := range []struct{ name, cond string }{
		{"placements_already_on_into", `NOT ` + conceptMergeKeyRuled + ` AND ` + conceptMergeOnInto(kph)},
		{"placements_left", conceptMergeKeyRuled},
	} {
		args := append(append([]any{}, liveArgs...), b)
		if c.name == "placements_already_on_into" {
			args = append(append(args, b), kargs...)
		}
		from := ` FROM chunk_edges e LEFT JOIN chunks c ON c.id = e.from_id WHERE ` + live + ` AND ` + c.cond
		k, err := d.planCount(ctx, key, `SELECT count(*)`+from, args...)
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		var ids []string
		if k > 0 {
			if ids, err = d.planIDs(ctx, key, `SELECT e.id`+from+` ORDER BY e.id`, args...); err != nil {
				return fmt.Errorf("%s: %w", c.name, err)
			}
		}
		p.add(c.name, true, k, nil, ids)
	}
	sampleN := p.narrower
	if len(sampleN) > ontologyPlanSample {
		sampleN = sampleN[:ontologyPlanSample]
	}
	p.add("narrower_concepts", true, len(p.narrower), nil, sampleN)
	return nil
}

// conceptMergeJobBlock is a concept merge's job block: its steps with the rows each
// would change (the tag steps in every scope the plan counted), and its notes. Never
// risk none: a merge retires A whatever rests on it, so applying one always takes the
// plan's fingerprint.
func (d *Document) conceptMergeJobBlock(ctx context.Context, key sqlmem.ScopeKey, p *plannedChange,
	ch connector.OntologyPlannedChange, skipped int) (connector.OntologyPlannedChange, error) {
	job := &connector.OntologyRenameJobPlan{Kind: ontologyJobKindConceptMerge, ScopesNotCounted: skipped, Runnable: true}
	for _, m := range p.retagMoves {
		job.TagMoves = append(job.TagMoves, connector.OntologyTagMove{From: m.from, To: m.to})
	}
	tags, err := d.countRetagRows(ctx, renameScope{key: key, tenant: true, name: renameTenantScope}, p.retagMoves)
	if err != nil {
		return ch, err
	}
	moved := ch.Counts["placements"].N - ch.Counts["placements_left"].N
	job.Steps = append(job.Steps,
		connector.OntologyRenameJobStep{Name: "narrower", TenantScope: len(p.narrower)},
		connector.OntologyRenameJobStep{Name: "placements", TenantScope: moved})
	for _, st := range retagSteps {
		job.Steps = append(job.Steps, connector.OntologyRenameJobStep{Name: st.name, TenantScope: tags[st.name], OtherScopes: p.retagOther[st.name]})
	}
	running, err := d.unfinishedOntologyJob(ctx, key)
	if err != nil {
		return ch, err
	}
	if running != nil {
		job.Running = running.status()
		job.Notes = append(job.Notes, "another ontology job is unfinished ("+running.ID+", "+running.Kind+", "+running.State+
			"); the merge gives it a slice first and is refused ("+renameJobRunningCode+") while it stays unfinished")
	}
	a, b := strconv.Quote(p.entry.Name), strconv.Quote(p.into.Name)
	job.Notes = append(job.Notes,
		"the merge retires "+a+" first, with @merged_into naming "+b+", so no new placement may use it while the job runs",
		"the job moves "+a+"'s narrower concepts under "+b+"; they keep their own placements",
		"each live placement on "+a+" (a subject statement, asserted or proposed) is copied to "+b+" and expired as merged; a document already on "+b+" is only expired",
		"every tag at or under "+a+"'s becomes "+b+"'s with the same rest, in the tenant scope and then every user and agent scope",
		a+" stays retired, never deleted")
	if n := ch.Counts["placements_left"].N; n > 0 {
		job.Notes = append(job.Notes, strconv.Itoa(n)+" placements stay on "+a+": their copy's key is held by a statement that was expired or rejected, which the merge does not overrule (placements_left)")
	}
	ch.Job = job
	if ch.Risk == connector.OntologyRiskNone {
		ch.Risk = connector.OntologyRiskStales
	}
	return ch, nil
}

// conceptMergeMoveKey marks the context of the merge job's move of A's narrower concept,
// by its chunk id: the one move move_chunk's plan and re-tag gates let through, since the
// merge's plan approved it and the job carries the tags itself. Set only here.
type conceptMergeMoveKey struct{}

func withConceptMergeMove(ctx context.Context, chunkID string) context.Context {
	return context.WithValue(ctx, conceptMergeMoveKey{}, chunkID)
}

// conceptMergeMoves reports whether ctx is the merge job's move of chunk id.
func conceptMergeMoves(ctx context.Context, id string) bool {
	v, _ := ctx.Value(conceptMergeMoveKey{}).(string)
	return v != "" && v == id
}

// conceptMergeNarrower moves each concept directly under A (j.Entry) to the end of
// B's (j.Into) narrower concepts. A concept moved drops out of A's children, so running
// the step again moves only what is left. A locked one stops the job: the lock was
// added after the merge was planned.
func conceptMergeNarrower(d *Document, ctx context.Context, sc renameScope, j *ontologyJob, deadline time.Time) (int, bool, error) {
	read, err := d.ontologyForKey(noWrites(ctx), sc.key, sc.mscope, memrank.OntologyPath, nil)
	if err != nil {
		return 0, false, err
	}
	if read.partial {
		return 0, false, fmt.Errorf("the tenant ontology could not be read whole")
	}
	rows, err := d.planChunkRows(noWrites(ctx), sc.key, read)
	if err != nil {
		return 0, false, err
	}
	entries := planEntries(read)
	moved := 0
	for _, k := range rows.kids[j.Entry] {
		e, ok := entries[k]
		if !ok || e.Kind != planKindConcept {
			continue
		}
		if pastDeadline(ctx, deadline) {
			return moved, false, nil
		}
		if e.locked {
			return moved, false, fmt.Errorf("the narrower concept %s carries @locked; remove the lock, then resume the job", strconv.Quote(e.Name))
		}
		pos := 0
		res, err := d.query(ctx, sc.key, `SELECT coalesce(max(position), -1) FROM chunks WHERE parent_id = ?`, j.Into)
		if err != nil {
			return moved, false, err
		}
		if len(res.Rows) > 0 && len(res.Rows[0]) > 0 {
			pos = asInt(res.Rows[0][0]) + 1
		}
		r, err := d.moveChunk(withConceptMergeMove(ctx, k), sc.key, docInput{Op: "move_chunk", Scope: "tenant", ID: k, NewParentID: j.Into, Position: &pos})
		if err != nil {
			return moved, false, err
		}
		if r.IsError {
			return moved, false, fmt.Errorf("the narrower concept %s could not be moved: %s", strconv.Quote(e.Name), r.Text)
		}
		moved++
	}
	return moved, true, nil
}

// conceptMergePlacements re-points A's placements to B, a batch per transaction. Each
// statement is expired first, conditionally on what was read (statementLiveCAS): one
// that changed in between is left for the next pass. A statement moved drops out of
// the batch's read, so running the step again redoes only what is left.
func conceptMergePlacements(d *Document, ctx context.Context, sc renameScope, j *ontologyJob, deadline time.Time) (int, bool, error) {
	kph, kargs := d.subjectKinds(ctx)
	live := conceptMergeLive(kph)
	stmt := `SELECT ` + statementCols + `, coalesce(c.document_id, '') FROM chunk_edges e LEFT JOIN chunks c ON c.id = e.from_id
		WHERE ` + live + ` AND NOT ` + conceptMergeKeyRuled + ` ORDER BY e.created_at, e.id LIMIT ` + strconv.Itoa(renameBatch)
	args := append(append([]any{j.Entry}, kargs...), j.Into)
	moved := 0
	for {
		if pastDeadline(ctx, deadline) {
			return moved, false, nil
		}
		res, err := d.query(ctx, sc.key, stmt, args...)
		if schemaMissing(err) {
			return moved, true, nil
		}
		if err != nil {
			return moved, false, err
		}
		if len(res.Rows) == 0 {
			return moved, true, nil
		}
		plans, err := d.conceptMergeBatch(ctx, sc.key, kph, kargs, j.Into, res.Rows)
		if err != nil {
			return moved, false, err
		}
		n, err := d.applyConceptMergeBatch(ctx, sc.key, j.ID, plans)
		if err != nil {
			return moved, false, err
		}
		moved += n
		if n == 0 {
			// Every statement of the batch changed while it was read; the next slice reads
			// them again rather than spin on them here.
			return moved, false, nil
		}
	}
}

// conceptMergeBatch decides each statement of a batch: copy to into and expire, or
// expire only — when its document is already on into (a live asserted or proposed
// placement from any of its chunks, or a copy made earlier in this batch), or when the
// copy's key is held by a live statement.
func (d *Document) conceptMergeBatch(ctx context.Context, key sqlmem.ScopeKey, kph string, kargs []any, into string, rows [][]any) ([]mergePlan, error) {
	docOf := map[string]string{}
	var docs []string
	for _, r := range rows {
		s := scanStatement(r[:statementColCount])
		doc := asStr(r[statementColCount])
		docOf[s.ID] = doc
		if doc != "" {
			docs = appendUnique(docs, doc)
		}
	}
	onInto := map[string]bool{}
	if len(docs) > 0 {
		ph, dargs := inPlaceholders(docs)
		res, err := d.query(ctx, key, `SELECT DISTINCT c.document_id FROM chunk_edges e JOIN chunks c ON c.id = e.from_id
			WHERE e.to_id = ? AND e.kind IN (`+kph+`) AND e.expired_at IS NULL AND e.status IN ('`+edgeStatusAsserted+`', '`+edgeStatusProposed+`')
			AND c.document_id IN (`+ph+`)`, append(append([]any{into}, kargs...), dargs...)...)
		if err != nil {
			return nil, err
		}
		for _, r := range res.Rows {
			onInto[asStr(r[0])] = true
		}
	}
	plans := make([]mergePlan, 0, len(rows))
	for _, r := range rows {
		s := scanStatement(r[:statementColCount])
		p := mergePlan{s: s, from: s.FromID, to: into}
		doc := docOf[s.ID]
		if doc == "" || !onInto[doc] {
			held, err := d.statementByKey(ctx, key, s.FromID, into, s.Kind, s.ValidAt, s.Discriminator)
			if err != nil {
				return nil, err
			}
			// held, when there is one, is live and asserted or proposed: the batch's read
			// left out a statement whose copy's key a ruling holds.
			p.copy = held == nil
		}
		if p.copy && doc != "" {
			onInto[doc] = true // the document's next statement to A is expired only
		}
		plans = append(plans, p)
	}
	return plans, nil
}

// applyConceptMergeBatch writes a batch in one transaction and returns how many
// statements it expired (each copied first when planned).
func (d *Document) applyConceptMergeBatch(ctx context.Context, key sqlmem.ScopeKey, jobID string, plans []mergePlan) (int, error) {
	var ids []string
	for _, p := range plans {
		if p.copy {
			ids = append(ids, p.s.ID)
		}
	}
	ev := map[string][]edgeEvidenceRow{}
	for _, batch := range batchIDs(ids, graphIDBatch) {
		if len(batch) == 0 {
			continue
		}
		got, _, err := d.evidenceFor(ctx, key, batch, 0)
		if err != nil {
			return 0, err
		}
		for k, v := range got {
			ev[k] = v
		}
	}
	now := time.Now().UnixNano()
	done := 0
	err := d.withSqlTxn(ctx, key, func(tx string) error {
		done = 0
		for _, p := range plans {
			r, err := d.docSQL().ExecTxn(ctx, tx, d.docSQL().Rebind(`UPDATE chunk_edges SET expired_at = ?, judged_at = ?, judge_reason = ?, judged_by = ? WHERE `+statementLiveCAS),
				[]any{now, now, conceptMergeReason, jobID, p.s.ID, p.s.Status}, 0)
			if err != nil {
				return err
			}
			if r.RowsAffected == 0 {
				continue // changed since it was read: the next pass reads it again
			}
			if p.copy {
				if err := d.copyMergedStatement(ctx, tx, p, ev[p.s.ID], now); err != nil {
					return err
				}
			}
			done++
		}
		return nil
	})
	return done, err
}

// conceptMergeLanded reports whether a pending concept merge's first write reached the
// ontology: A is retired (or gone, which no step of the merge does, so nothing is left
// to abandon).
func conceptMergeLanded(read OntologyRead, j *ontologyJob) bool {
	for _, s := range read.Schemes {
		for _, c := range s.Concepts {
			if c.ChunkID == j.Entry {
				return c.EntryStatus != ""
			}
		}
	}
	return true
}

// withMergedInto is body with its @merged_into line set to into: any earlier one is
// replaced.
func withMergedInto(body, into string) string {
	var kept []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "@"+memrank.MergedIntoDirective) {
			continue
		}
		kept = append(kept, line)
	}
	rest := strings.TrimRight(strings.Join(kept, "\n"), "\n")
	if strings.TrimSpace(rest) == "" {
		return "@" + memrank.MergedIntoDirective + " " + into + "\n"
	}
	return rest + "\n@" + memrank.MergedIntoDirective + " " + into + "\n"
}

// updateConceptMerge is update_chunk with merge_into: the concept row is merged into
// the concept in.MergeInto (see the file comment). present is the call's own keys.
func (d *Document) updateConceptMerge(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, row chunkRow, in docInput,
	present map[string]json.RawMessage) (tools.Result, error) {
	const op = "update_chunk"
	for k := range present {
		switch k {
		case "op", "scope", "id", "revision", "merge_into", "plan_fingerprint":
		case "status":
			if !memrank.IsRetiredEntityStatus(in.Status) {
				return errValidation(op+": merge_into retires the merged concept; status may only be "+memrank.OntologyStatusRetired,
					"Send the merge without status, or with status retired."), nil
			}
		default:
			return errValidation(op+": merge_into merges a concept into another and takes only id, revision, merge_into and plan_fingerprint; "+
				strconv.Quote(k)+" was sent too", "Send the merge alone, and edit the concept in a call of its own."), nil
		}
	}
	if key.Scope != "tenant" {
		return errValidation(op+": merge_into merges two concepts of the tenant ontology; pass scope tenant", ""), nil
	}
	if !tools.IsOperatorPlane(ctx) {
		return errBusiness(op+": merging concepts is an operator's change; nothing was changed",
			"From inside a run, file a retire proposal (propose_entity change=retire) for an operator to rule on."), nil
	}
	into := strings.TrimSpace(in.MergeInto)
	start, r := d.beginOntologyJob(ctx, key, mscope, op)
	if r != nil {
		return *r, nil
	}
	defer start.release(ctx, d, key)
	// Planned again under the lease: from here no other ontology job can start.
	changes := []connector.OntologyChange{{Op: connector.OntologyPlanMerge, Entry: row.ID, Into: into}}
	plan, err := d.planOntologyAt(ctx, key, mscope, changes)
	if err != nil {
		return *planGateError(op, err), nil
	}
	if len(plan.Changes) != 1 || plan.Changes[0].Entry.Kind != planKindConcept {
		kind := ""
		if len(plan.Changes) == 1 {
			kind = plan.Changes[0].Entry.Kind
		}
		return errValidation(op+": merge_into on update_chunk merges two concepts; this entry is a "+kind+". Nothing was changed",
			"A class is merged by accepting a retire proposal with merge_into."), nil
	}
	ch := plan.Changes[0]
	if ch.Job == nil || len(ch.Job.Blocked) > 0 {
		return errBusiness(op+": "+renameJobPendingCode+": the merge job cannot carry this merge now. Nothing was changed", ""), nil
	}
	docID, err := d.resolveOntologyID(noWrites(ctx), key)
	if err != nil {
		return errFrom(op+": could not read the tenant ontology, so nothing was changed: "+err.Error(), err), nil
	}
	if r := d.ontologyPlanGate(ctx, key, mscope, op, docID, changes, in.PlanFingerprint); r != nil {
		return *r, nil
	}
	read, err := d.ontologyForKey(noWrites(ctx), key, mscope, memrank.OntologyPath, nil)
	if err != nil {
		return errFrom(op+": could not read the tenant ontology, so nothing was changed: "+err.Error(), err), nil
	}
	entries := planEntries(read)
	a, b := entries[row.ID], entries[into]
	if a.ChunkID == "" || b.ChunkID == "" {
		return errBusiness(op+": a concept of the merge left the ontology while it was checked. Nothing was changed", "Plan it again."), nil
	}
	cur, err := d.readBody(noWrites(ctx), mscope, key, row.ID)
	if err != nil {
		return errFrom(op+": body: "+err.Error(), err), nil
	}
	body := withMergedInto(cur.Body, b.ChunkID)
	if refused := d.schemeDocumentRemoteRefusal(ctx, key, op, row.DocumentID, body); refused != nil {
		return *refused, nil
	}
	// The retire's cascade, less A's narrower concepts and what is under them: the job's
	// first step moves them under B, in force.
	sub, _, refused, err := d.ontologyRetireSubtree(ctx, key, mscope, row)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if refused != nil {
		return *refused, nil
	}
	rows, err := d.planChunkRows(noWrites(ctx), key, read)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	keep := map[string]bool{}
	for _, k := range rows.kids[row.ID] {
		if e, ok := entries[k]; ok && e.Kind == planKindConcept {
			for _, id := range rows.subtree(k) {
				keep[id] = true
			}
		}
	}
	var cascade []string
	for _, id := range sub {
		if !keep[id] {
			cascade = append(cascade, id)
		}
	}
	// The ontology as it stands before the merge, when no release holds it yet, so the
	// job's apply release is the merge alone. A record, not a gate.
	if _, _, err := d.CatchUpOntologyRelease(ctx); err != nil {
		slog.WarnContext(ctx, "ontology: catch_up release before a concept merge failed", "tenant", key.Tenant, "chunk_id", row.ID)
	}
	j := &ontologyJob{ID: newDocID(), Kind: ontologyJobKindConceptMerge, Entry: a.ChunkID, From: []string{a.tag},
		ToTags: []string{b.tag}, To: b.tag, Into: b.ChunkID, State: jobStatePending, Step: conceptMergeFirstStep, Counts: map[string]int{}}
	if err := d.recordConceptMergeJob(ctx, key, j); err != nil {
		return errFrom(op+": could not record the merge job, so nothing was changed: "+err.Error(), err), nil
	}
	// The first write. A refused one leaves the job row pending; the next job call
	// abandons it (conceptMergeLanded).
	in.Body, in.Status = body, memrank.OntologyStatusRetired
	written := map[string]json.RawMessage{"body": json.RawMessage(`""`), "status": json.RawMessage(`""`)}
	res, err := d.writeChunkUpdate(ctx, key, mscope, row, in, written, nil, true, cascade, row.ValidAt, row.InvalidAt, false, false)
	if err != nil || res.IsError {
		return res, err
	}
	j.State = jobStateRunning
	if err := d.saveOntologyJob(ctx, key, j); err != nil {
		st := j.status()
		st.State, st.Error = jobStatePending, "could not record the job's start"
		return withOntologyJob(res, "merge_job", st), nil
	}
	j = d.runOntologyJob(ctx, key, mscope, j)
	d.auditConceptMerge(ctx, key, a, b, ch, j)
	return withOntologyJob(res, "merge_job", j.status()), nil
}

// recordConceptMergeJob writes the job row, pending until A is retired. to_name holds
// B's tag as a JSON array (the re-tag steps' ToTags); the cursor holds B's chunk id.
func (d *Document) recordConceptMergeJob(ctx context.Context, key sqlmem.ScopeKey, j *ontologyJob) error {
	from, _ := json.Marshal(j.From)
	to, _ := json.Marshal(j.ToTags)
	now := time.Now().UnixNano()
	return d.exec(ctx, key, `INSERT INTO ontology_jobs (id, kind, entry, from_names, to_name, state, step, scope_cursor, counts, error, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)`,
		j.ID, j.Kind, j.Entry, string(from), string(to), j.State, j.Step, j.cursor(), "{}", now, now)
}

// auditConceptMerge records an applied concept merge (ontology_change_applied, op
// merge): ids, names and counts only.
func (d *Document) auditConceptMerge(ctx context.Context, key sqlmem.ScopeKey, a, b planEntry, ch connector.OntologyPlannedChange, j *ontologyJob) {
	counts := map[string]int{}
	for name, c := range ch.Counts {
		if c.N > 0 && c.Effect != connector.OntologyEffectKept {
			counts[name] = c.N
		}
	}
	ident := tools.RunIdentity(ctx)
	slog.InfoContext(ctx, "ontology concept merged", "tenant", key.Tenant, "entry", a.ChunkID, "into", b.ChunkID, "job", j.ID, "state", j.State)
	if d.Audit == nil {
		return
	}
	ev := audit.Event{Action: "ontology_change_applied", ActorTenant: ident.TenantID, ActorSubject: ident.UserID, TargetTenant: key.Tenant,
		TargetName: a.Name, OntologyEntryID: a.ChunkID, OntologyOp: connector.OntologyPlanMerge,
		OntologyApplied:  []string{"retire", "merge " + a.ChunkID + " -> " + b.ChunkID + " (job " + j.ID + ")"},
		OntologyPlanRisk: ch.Risk, OntologyPlanCounts: counts}
	if err := d.Audit.Record(ev); err != nil {
		slog.ErrorContext(ctx, "audit: concept merge record failed", "entry", a.ChunkID, "err", err)
	}
}

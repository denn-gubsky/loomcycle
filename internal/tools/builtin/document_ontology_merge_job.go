package builtin

// document_ontology_merge_job.go — the class-merge job (RFC GQ P7.10; plan
// /loomcycle/docs/rfc-gq-p7-plan, 4.3).
//
// WHAT IT IS. A retire proposal with merge_into (P7.9) names a class B that is the same
// kind of thing as a class A. Accepting it merges B into A: B's rows take A's name and
// B's entry goes. It is a third kind of ontology job beside class_rename and
// concept_retag, and it IS the rename job with another first write and another finish:
//
//  1. The plan. A plan change {op: merge, entry: B, into: A} (what a merge proposal
//     expands to) carries the rename's job block, kind class_merge: the rows each step
//     would move from B's names (its own and its former one) to A's, and the stored keys
//     that would collide under A's name in every scope. Any collision refuses the merge
//     (the operator merges the subjects first), as an incomplete count does.
//  2. The first write, under the ontology-rename lease and with the plan's fingerprint:
//     B becomes retired, so no new write may use it (retiredClassRefusal) while its rows
//     move. The job row is written first, pending, as a rename's is: a write that never
//     lands leaves it to be abandoned by the next job call.
//  3. The steps are the rename's (renameSteps), from B to A: the ontology's own
//     mentions of B (C12), types, the define_type registry, identity and subject keys
//     (with an alias row, so a writer still deriving B's subject key reaches the same
//     subject), annotation classes, statistics, series and classification records, in
//     the tenant scope and then every user and agent scope.
//  4. The finish (finishClassMerge). When A records no former name, B's entry is
//     deleted and @renamed_from B is written on A, so a writer still sending B reaches
//     A. A class records one former name (P5.1 reads the whole value), so when A already
//     records one, B stays retired as a tombstone and the job reports alias:
//     not_written. Either way the job takes an apply release, as a rename's does.
//
// ONLY CLASSES. A relation merge needs a statement re-kind job, and two instances are
// merged as their subjects (merge_subjects): a plan of either is refused, listed_only.
//
// Both classes are in force, not retired, leaves, and different (checked when the merge
// is filed, when it is planned and when it is accepted).

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

const (
	// mergeFinishStep is the step a class merge is at once every scope is done.
	mergeFinishStep = "finish"
	// How a finished merge ended (connector.OntologyJobStatus.Alias).
	mergeAliasWritten    = "written"
	mergeAliasNotWritten = "not_written"
	// mergeListedOnlyCode refuses a plan of a merge no job carries.
	mergeListedOnlyCode = "listed_only"
)

// classJobTarget is the name a class job of change p moves rows to: a class rename's new
// name, or a merge's survivor. ok is false for any other change.
func classJobTarget(p *plannedChange) (string, bool) {
	if p.entry.Kind != planKindClass {
		return "", false
	}
	switch p.in.Op {
	case connector.OntologyPlanRename:
		return strings.TrimSpace(p.in.Name), true
	case connector.OntologyPlanMerge:
		return p.into.Name, p.into.ChunkID != ""
	}
	return "", false
}

// resolvePlanMerge checks a merge against the read and records it on the overlay: the
// merged class is read as gone, as a retirement reads it.
func resolvePlanMerge(at string, p *plannedChange, before OntologyRead, rows planRows, entries map[string]planEntry, ov *ontologyOverlay) error {
	invalid := func(why string) error { return connector.WithMessage(connector.ErrOntologyPlanInvalid, at+": "+why) }
	e := p.entry
	if e.Kind == planKindConcept {
		return resolveConceptMerge(at, p, before, rows, entries, ov) // RFC HU P3
	}
	if e.Kind != planKindClass {
		return invalid(mergeListedOnlyCode + ": only a class or a concept is merged by a job; a " + e.Kind +
			" merge is listed only (relations need a statement re-kind job, and two instances are merged as their subjects with merge_subjects)")
	}
	into, ok := entries[strings.TrimSpace(p.in.Into)]
	if !ok || into.Kind != planKindClass {
		return connector.WithMessage(connector.ErrOntologyPlanNotFound,
			at+": into "+strconv.Quote(p.in.Into)+" is not a class in force of the tenant ontology")
	}
	if into.ChunkID == e.ChunkID {
		return invalid("a class is not merged into itself")
	}
	retired := map[string]bool{}
	for _, t := range before.Terms {
		id := t.ChunkID
		if id == "" {
			id = before.classChunks[strings.ToLower(t.Name)]
		}
		if t.EntryStatus != "" {
			retired[id] = true
		}
	}
	for _, c := range []planEntry{e, into} {
		if retired[c.ChunkID] {
			return invalid("entry_retired: the class " + strconv.Quote(c.Name) + " is retired; both classes of a merge are in force")
		}
		for _, id := range rows.subtree(c.ChunkID) {
			if sub, ok := entries[id]; ok && id != c.ChunkID && sub.Kind == planKindClass {
				return invalid("the class " + strconv.Quote(c.Name) + " has the subclass " + strconv.Quote(sub.Name) +
					"; only a class with no subclass is merged, or merged into")
			}
		}
	}
	p.into = into
	ov.gone[e.ChunkID] = true
	return nil
}

// mergeJobNotes are the notes of a merge's job block.
func mergeJobNotes(p *plannedChange) []string {
	b, a := strconv.Quote(p.entry.Name), strconv.Quote(p.into.Name)
	notes := []string{
		"the merge retires " + b + " first, so no new write may use it while the job moves its rows to " + a + "'s name",
	}
	if p.into.former != "" {
		return append(notes, a+" already records the former name "+strconv.Quote(p.into.former)+
			", and a class records one: when the job is done "+b+" stays retired as a tombstone (alias: not_written)")
	}
	return append(notes, "when the job is done, "+b+"'s entry is deleted and "+a+" records @renamed_from "+p.entry.Name+
		", so a writer still sending "+b+" reaches "+a+" (alias: written)")
}

// mergeJobBlock adds the class_merge job block to a planned merge: the rename's steps
// toward the survivor, with the collisions in every scope. A merge is never risk none:
// it deletes the merged class's entry when its job is done.
func (d *Document) mergeJobBlock(ctx context.Context, key sqlmem.ScopeKey, before OntologyRead, p *plannedChange,
	ch connector.OntologyPlannedChange, complete bool, skipped int) (connector.OntologyPlannedChange, error) {
	if p.entry.Kind == planKindConcept {
		return d.conceptMergeJobBlock(ctx, key, p, ch, skipped)
	}
	job, err := d.renameJobPlan(ctx, key, before, p, ch, complete, skipped)
	if err != nil {
		return ch, err
	}
	ch.Job = job
	if ch.Risk == connector.OntologyRiskNone {
		ch.Risk = connector.OntologyRiskStales
	}
	if job.CollisionsTotal > 0 {
		ch.Notes = append(ch.Notes[:len(ch.Notes):len(ch.Notes)], renameCollisionCode+": "+strconv.Itoa(job.CollisionsTotal)+
			" stored keys would collide under the survivor's name (job.collisions), so the merge would be refused; merge those subjects first")
	}
	if len(job.Blocked) > 0 {
		ch.Notes = append(ch.Notes[:len(ch.Notes):len(ch.Notes)], renameJobPendingCode+": "+strings.Join(job.Blocked, "; ")+
			", so the merge would be refused, with or without a fingerprint")
	}
	return ch, nil
}

// mergeJobRefusal is the accept's refusal of a planned merge the job cannot carry: a
// plan that could not count every scope, or a stored key that would collide under the
// survivor's name. nil for any other change, and for a merge the job carries.
func mergeJobRefusal(ch connector.OntologyPlannedChange) error {
	if ch.Op != connector.OntologyPlanMerge {
		return nil
	}
	if ch.Job == nil {
		return fmt.Errorf("%w: the merge of %s has no job planned; nothing was written", ErrChangeRenameJobPending, strconv.Quote(ch.Entry.Name))
	}
	if len(ch.Job.Blocked) > 0 {
		return fmt.Errorf("%w: merging the class %s needs the merge job, which cannot carry it now (%s); nothing was written",
			ErrChangeRenameJobPending, strconv.Quote(ch.Entry.Name), strings.Join(ch.Job.Blocked, "; "))
	}
	if n := ch.Job.CollisionsTotal; n > 0 {
		var named []string
		for _, c := range ch.Job.Collisions {
			named = append(named, c.Column+" "+strconv.Quote(c.Key)+" would become "+strconv.Quote(c.Into)+", held by "+c.Holder)
		}
		if o := ch.Job.CollisionsOtherScopes; o > 0 {
			named = append(named, strconv.Itoa(o)+" in user and agent scopes")
		}
		return fmt.Errorf("%w: %s: %d stored keys would collide under the survivor's name (%s); merge those subjects first. Nothing was written",
			ErrChangeRenameJobPending, renameCollisionCode, n, strings.Join(named, "; "))
	}
	return nil
}

// applyMergeAccept carries out an accepted retire with merge_into: under the
// ontology-rename lease it plans the merge again, records the job, retires the merged
// class with the caller's fingerprint and runs the job's first slice. given is the
// caller's fingerprint. Nothing is written when any check refuses.
func (d *Document) applyMergeAccept(ctx context.Context, a changeAccept, given string, rep *ChangeAcceptReport) error {
	start, r := d.beginOntologyJob(ctx, a.key, a.mscope, "accept")
	if r != nil {
		if strings.Contains(r.Text, renameJobRunningCode) {
			return fmt.Errorf("%w: %s", ErrChangeRenameJobPending, r.Text)
		}
		return errors.New(r.Text)
	}
	defer start.release(ctx, d, a.key)
	// Again under the lease: a job that finished in beginOntologyJob may have moved the
	// rows the collisions are counted on, and from here no other job can start.
	plan, err := d.planOntologyAt(ctx, a.key, a.mscope, a.changes)
	if err != nil {
		if errors.Is(err, connector.ErrOntologyPlanInvalid) || errors.Is(err, connector.ErrOntologyPlanNotFound) {
			return fmt.Errorf("%w: the merge cannot be planned: %v", ErrChangeProposalInvalid, err)
		}
		return err
	}
	if len(plan.Changes) != 1 {
		return fmt.Errorf("%w: the merge planned as %d changes", ErrChangeProposalInvalid, len(plan.Changes))
	}
	if err := mergeJobRefusal(plan.Changes[0]); err != nil {
		return err
	}
	if r := d.ontologyPlanGate(ctx, a.key, a.mscope, "accept", a.tg.read.DocumentID, a.changes, given); r != nil {
		return changeWriteError(*r)
	}
	read, err := d.ontologyForKey(noWrites(ctx), a.key, a.mscope, memrank.OntologyPath, nil)
	if err != nil {
		return err
	}
	entries := planEntries(read)
	merged, survivor := entries[a.mark.Target], entries[a.mark.MergeInto]
	if merged.ChunkID == "" || survivor.ChunkID == "" {
		return fmt.Errorf("%w: %s or %s left the ontology while the merge was checked", ErrChangeTargetChanged,
			strconv.Quote(a.mark.TargetName), strconv.Quote(a.mark.MergeIntoName))
	}
	start.kind, start.entry, start.oldName, start.to = ontologyJobKindClassMerge, merged.ChunkID, merged.Name, survivor.Name
	start.from = []string{merged.Name}
	if merged.former != "" {
		start.from = appendUnique(start.from, merged.former)
	}
	if err := d.createRenameJob(ctx, a.key, start); err != nil {
		return fmt.Errorf("could not record the merge job, so nothing was changed: %w", err)
	}
	// The first write: the merged class is retired, so no new write uses it. A refused
	// write leaves the job row pending; the next job call abandons it (pendingJobLanded).
	res, err := d.execOpResult(ctx, map[string]any{"op": "update_chunk", "scope": "tenant", "id": a.mark.Target,
		"revision": a.revision, "status": memrank.OntologyStatusRetired, "plan_fingerprint": given})
	if err != nil {
		return err
	}
	if res.IsError {
		if cur, ok, gerr := d.getChunkRow(ctx, a.key, a.mark.Target); gerr == nil && (!ok || cur.Revision != a.revision) {
			return fmt.Errorf("%w: %s was changed after the proposal was checked; nothing was applied, accept it again",
				ErrChangeTargetChanged, strconv.Quote(a.mark.TargetName))
		}
		return changeWriteError(res)
	}
	rep.Applied = append(rep.Applied, "retire", "merge")
	rep.Job = d.startRenameJob(ctx, a.key, a.mscope, start)
	return nil
}

// mergeJobLanded reports whether a pending merge's first write reached the ontology: the
// merged class is retired, or gone (only the merge's own finish deletes it).
func mergeJobLanded(read OntologyRead, j *ontologyJob) bool {
	for _, t := range read.Terms {
		id := t.ChunkID
		if id == "" {
			id = read.classChunks[strings.ToLower(t.Name)]
		}
		if id == j.Entry {
			return t.EntryStatus != ""
		}
	}
	return true
}

// mergeFinishDeleteKey marks the context of a finished merge's delete of the merged
// class's entry, by its chunk id: the one delete the D3 guard lets through, since the
// merge's plan approved it and the job has moved what rested on the name. Set only here.
type mergeFinishDeleteKey struct{}

func withMergeFinishDelete(ctx context.Context, chunkID string) context.Context {
	return context.WithValue(ctx, mergeFinishDeleteKey{}, chunkID)
}

// mergeFinishDeletes reports whether ctx is a finished merge's delete of chunk id.
func mergeFinishDeletes(ctx context.Context, id string) bool {
	v, _ := ctx.Value(mergeFinishDeleteKey{}).(string)
	return v != "" && v == id
}

// finishClassMerge ends a merge whose rows have all moved (4.3 step 4): when the
// survivor records no former name, the merged class's entry is deleted and the survivor
// records it as @renamed_from; otherwise the merged class stays retired as a tombstone.
// It is safe to run again: a deleted entry is not deleted twice, and a former name
// already written is not written again.
func (d *Document) finishClassMerge(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, j *ontologyJob) error {
	read, err := d.ontologyForKey(noWrites(ctx), key, mscope, memrank.OntologyPath, nil)
	if err != nil {
		return err
	}
	merged := j.From[0]
	var survivor *memrank.OntologyTerm
	survivorID, mergedHeld := "", false
	for i := range read.Terms {
		t := read.Terms[i]
		id := t.ChunkID
		if id == "" {
			id = read.classChunks[strings.ToLower(t.Name)]
		}
		switch {
		case id == j.Entry:
			mergedHeld = true
		case strings.EqualFold(t.Name, j.To) && survivor == nil:
			survivor, survivorID = &t, id
		}
	}
	if survivor == nil || survivorID == "" {
		return fmt.Errorf("the surviving class %s is no longer in the ontology; restore it, then resume the job", strconv.Quote(j.To))
	}
	if survivor.RenamedFrom != "" && !strings.EqualFold(survivor.RenamedFrom, merged) {
		// One former name per class: the merged class stays, retired, as a tombstone.
		j.Alias = mergeAliasNotWritten
		return nil
	}
	if mergedHeld {
		res, err := d.deleteChunk(withHardRemoval(withMergeFinishDelete(ctx, j.Entry)), key, mscope, docInput{Op: "delete_chunk", Scope: "tenant", ID: j.Entry})
		if err != nil {
			return err
		}
		if res.IsError {
			return errors.New("the merged class's entry could not be deleted: " + res.Text)
		}
	}
	if survivor.RenamedFrom == "" {
		row, ok, err := d.getChunkRow(ctx, key, survivorID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("the surviving class %s went while the merge finished", strconv.Quote(j.To))
		}
		cb, err := d.readBody(ctx, mscope, key, survivorID)
		if err != nil {
			return err
		}
		sc := renameScope{key: key, mscope: mscope, tenant: true, name: renameTenantScope}
		wrote, err := d.rewriteEntryBody(ctx, sc, row, survivorID, withRenamedFrom(cb.Body, merged), cb.Fields)
		if err != nil {
			return err
		}
		if !wrote {
			return fmt.Errorf("the class %s was edited while the merge finished; resume the job to record @renamed_from %s",
				strconv.Quote(j.To), merged)
		}
	}
	j.Alias = mergeAliasWritten
	return nil
}

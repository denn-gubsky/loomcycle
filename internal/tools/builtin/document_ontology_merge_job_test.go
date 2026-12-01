package builtin

// document_ontology_merge_job_test.go — RFC GQ P7.10: the class_merge job.
//
// The rename job's fixture (document_ontology_rename_job_test.go): rows under Bulletin
// and under Memo in the tenant, user and agent scopes, and the ontology naming Bulletin
// in four other entries. Here Bulletin is merged into Memo through the path an operator
// takes: an agent files a retire with merge_into, the operator plans it and accepts it
// with the plan's fingerprint.

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

type classMergeFixture struct {
	*renameFixture
	agent context.Context
}

func newClassMergeFixtureOn(t *testing.T, d *Document, base context.Context) *classMergeFixture {
	t.Helper()
	return &classMergeFixture{renameFixture: newRenameFixtureOn(t, d, base), agent: inRunCtx(base)}
}

// pgClassMergeFixture is the fixture on the postgres tier, a clean database per call.
func pgClassMergeFixture(t *testing.T) *classMergeFixture {
	t.Helper()
	d, base := pgDocumentOrSkip(t)
	return newClassMergeFixtureOn(t, d, base)
}

func newClassMergeFixture(t *testing.T) *classMergeFixture {
	t.Helper()
	d, base, _ := documentFixture(t)
	return newClassMergeFixtureOn(t, d, base)
}

// fileMerge files, as the agent, the retire of entry with merge_into into.
func (f *classMergeFixture) fileMerge(entry, into string) string {
	f.t.Helper()
	out, r := f.do(f.agent, map[string]any{"op": "propose_entity", "change": "retire", "entry": entry, "merge_into": into})
	if r.IsError {
		f.t.Fatalf("file the merge: %s", refusalText(r))
	}
	return out["chunk_id"].(string)
}

// acceptMerge accepts proposal id with the fingerprint a plan reports now.
func (f *classMergeFixture) acceptMerge(id string) (ChangeAcceptReport, error) {
	f.t.Helper()
	handled, rep, err := f.d.AcceptChangeProposal(f.ctx, "tenant", id, ontologyFingerprintNow(f.t, f.d, f.ctx))
	if !handled && err == nil {
		f.t.Fatalf("accept %s: not handled as a change proposal", id)
	}
	return rep, err
}

// merge files and accepts Bulletin into Memo; the accept must not refuse.
func (f *classMergeFixture) merge() ChangeAcceptReport {
	f.t.Helper()
	rep, err := f.acceptMerge(f.fileMerge("Bulletin", "Memo"))
	if err != nil {
		f.t.Fatalf("accept the merge: %v", err)
	}
	if rep.Job == nil {
		f.t.Fatalf("the merge accept started no job: %+v", rep)
	}
	return rep
}

// planProposal plans proposal id.
func (f *classMergeFixture) planProposal(id string) connector.OntologyPlannedChange {
	f.t.Helper()
	p, err := f.d.PlanOntology(f.ctx, []connector.OntologyChange{{Op: connector.OntologyPlanProposal, ID: id}})
	if err != nil {
		f.t.Fatalf("plan the proposal: %v", err)
	}
	if len(p.Changes) != 1 {
		f.t.Fatalf("the proposal planned as %d changes", len(p.Changes))
	}
	return p.Changes[0]
}

// mergeState is every value the job may move, in every scope, with what the ontology
// says of both classes.
func (f *classMergeFixture) mergeState() map[string][]string {
	f.t.Helper()
	st := f.state()
	st["Memo's former"] = []string{f.formerOf("Memo")}
	st["mentions of Memo"] = f.mentions("Memo")
	_, held := termByName(f.read(), "Bulletin")
	st["Bulletin held"] = []string{map[bool]string{true: "yes", false: "no"}[held]}
	return st
}

func classMergeLeavesNoMergedName(t *testing.T, f *classMergeFixture) {
	t.Helper()
	memoBefore := f.rowsUnder("Memo")
	for step, n := range f.rowsUnder("Bulletin") {
		if n == 0 {
			t.Fatalf("the fixture holds no row under Bulletin for %s", step)
		}
	}
	id := f.fileMerge("Bulletin", "Memo")
	// The plan expands the proposal to {op: merge, entry: Bulletin, into: Memo}, with
	// the rename's job block under the merge's kind.
	ch := f.planProposal(id)
	if ch.Op != connector.OntologyPlanMerge || ch.Entry.ChunkID != f.bulletin || ch.Proposal != id {
		t.Fatalf("planned proposal = %s %+v (proposal %q), want merge of Bulletin", ch.Op, ch.Entry, ch.Proposal)
	}
	if ch.Job == nil || ch.Job.Kind != ontologyJobKindClassMerge || !ch.Job.Runnable || len(ch.Job.Steps) != len(renameSteps) {
		t.Fatalf("job block = %+v, want a runnable class_merge job of %d steps", ch.Job, len(renameSteps))
	}
	direct, err := f.d.PlanOntology(f.ctx, []connector.OntologyChange{{Op: connector.OntologyPlanMerge, Entry: f.bulletin, Into: f.memo}})
	if err != nil {
		t.Fatal(err)
	}
	if got := direct.Changes[0].Job; got == nil || !reflect.DeepEqual(got.Steps, ch.Job.Steps) {
		t.Errorf("the direct merge plans %+v, the proposal %+v", got, ch.Job)
	}

	rep, err := f.acceptMerge(id)
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if rep.Job == nil || rep.Job.State != jobStateDone || rep.Job.Kind != ontologyJobKindClassMerge {
		t.Fatalf("job = %+v, want a class_merge done", rep.Job)
	}
	if !reflect.DeepEqual(rep.Applied, []string{"retire", "merge"}) {
		t.Errorf("applied = %v", rep.Applied)
	}
	for _, sc := range f.scopes {
		for step, n := range f.mergedRowsLeft(sc) {
			if n != 0 {
				t.Errorf("after the merge, %s in the %s scope holds %d rows under Bulletin", step, sc.name, n)
			}
		}
		for _, c := range f.classifications(sc) {
			if strings.Contains(strings.ToLower(c), "bulletin") {
				t.Errorf("a classification record in the %s scope still names Bulletin: %s", sc.name, c)
			}
		}
	}
	// Memo now holds both classes' rows. Rows keyed by the class name alone (the
	// define_type registry, statistics) fold into the survivor's one row; a series point
	// is never deleted (RFC GQ 9b), so the fixture's Bulletin point, whose twin Memo
	// already holds, stays where it is, as a rename leaves it (renameMeasurePoints).
	if got := f.strings(`SELECT node_id FROM measure_points WHERE node_id = 'Bulletin'`); len(got) != 1 {
		t.Errorf("series points left under Bulletin = %v, want the one whose twin Memo holds", got)
	}
	after := f.rowsUnder("Memo")
	for _, step := range []string{"documents_type", "chunks_type", "identity_keys", "subject_keys", "annotation_classes"} {
		if after[step] <= memoBefore[step] {
			t.Errorf("%s under Memo: %d after, %d before; the merged rows did not arrive", step, after[step], memoBefore[step])
		}
	}
	wantTitles(t, "query_documents type=Memo", rowTitles(f.must(map[string]any{"op": "query_documents", "scope": "tenant", "type": "Memo"}), "documents"),
		"Weekly one", "Monthly one", "Staff one", "Head office", "Weekly two", "Monthly two", "Staff two")
}

// TestClassMerge_NoStoredRowHoldsTheRetiredName: after a merge no stored type, key,
// registry row, annotation, statistic, series row or classification record in any scope
// holds the merged class's name, and every row it held is the survivor's.
func TestClassMerge_NoStoredRowHoldsTheRetiredName(t *testing.T) {
	classMergeLeavesNoMergedName(t, newClassMergeFixture(t))
}

func TestClassMerge_NoStoredRowHoldsTheRetiredNameOnPostgres(t *testing.T) {
	d, base := pgDocumentOrSkip(t)
	classMergeLeavesNoMergedName(t, newClassMergeFixtureOn(t, d, base))
}

// TestClassMerge_InterruptedJobResumes: a merge stopped after each step and then resumed
// leaves exactly what an uninterrupted one leaves; a job row whose first write never
// landed is abandoned and moves nothing.
func TestClassMerge_InterruptedJobResumes(t *testing.T) {
	classMergeInterruptedJobResumes(t, newClassMergeFixture)
}

func TestClassMerge_InterruptedJobResumesOnPostgres(t *testing.T) {
	pgDocumentOrSkip(t)
	classMergeInterruptedJobResumes(t, pgClassMergeFixture)
}

func classMergeInterruptedJobResumes(t *testing.T, newFixture func(*testing.T) *classMergeFixture) {
	t.Helper()
	whole := newFixture(t)
	if rep := whole.merge(); rep.Job.State != jobStateDone {
		t.Fatalf("uninterrupted merge: %+v", rep.Job)
	}
	want := whole.mergeState()
	for i, step := range renameSteps[:len(renameSteps)-1] {
		t.Run(step.name, func(t *testing.T) {
			f := newFixture(t)
			f.d.renameJobStop = func(scope, s string) bool { return scope == "tenant" && s == step.name }
			if rep := f.merge(); rep.Job.State != jobStateRunning {
				t.Fatalf("stopped after %s: %+v, want running", step.name, rep.Job)
			}
			job, _ := f.d.unfinishedOntologyJob(f.ctx, f.key)
			if job == nil || job.Kind != ontologyJobKindClassMerge || job.Step != renameSteps[i+1].name {
				t.Fatalf("stopped after %s: job %+v, want a class_merge at %s", step.name, job, renameSteps[i+1].name)
			}
			f.d.renameJobStop = nil
			st, err := f.d.ResumeOntologyJob(f.ctx, job.ID)
			if err != nil || st.State != jobStateDone || st.Alias != mergeAliasWritten {
				t.Fatalf("resume: %+v, %v", st, err)
			}
			if got := f.mergeState(); !reflect.DeepEqual(got, want) {
				t.Errorf("resumed after %s:\n got %v\nwant %v", step.name, got, want)
			}
		})
	}
	// A pending merge job whose retire never reached the ontology is abandoned.
	f := newFixture(t)
	before := f.mergeState()
	s := &renameJobStart{kind: ontologyJobKindClassMerge, entry: f.bulletin, from: []string{"Bulletin"}, to: "Memo"}
	if err := f.d.createRenameJob(f.ctx, f.key, s); err != nil {
		t.Fatal(err)
	}
	if st, err := f.d.ResumeOntologyJob(f.ctx, s.jobID); err != nil || st.State != jobStateAbandoned {
		t.Fatalf("resume of a pending merge whose retire never landed = %+v, %v; want abandoned", st, err)
	}
	if got := f.mergeState(); !reflect.DeepEqual(got, before) {
		t.Errorf("an abandoned merge moved rows:\n got %v\nwant %v", got, before)
	}
}

// TestClassMerge_CollisionIsReportedByThePlanAndRefuses: a stored key of the merged
// class that would become one a survivor's row already holds — in the tenant scope, or
// in a user scope, counted there — is reported by the plan, and the accept refuses
// before anything is written. Merging the subjects first is the way through.
func TestClassMerge_CollisionIsReportedByThePlanAndRefuses(t *testing.T) {
	mergeCollisionRefused(t, newClassMergeFixture)
}

func TestClassMerge_CollisionIsReportedByThePlanAndRefusesOnPostgres(t *testing.T) {
	pgDocumentOrSkip(t)
	mergeCollisionRefused(t, pgClassMergeFixture)
}

func mergeCollisionRefused(t *testing.T, newFixture func(*testing.T) *classMergeFixture) {
	t.Helper()
	for _, c := range []struct {
		name, scope, stmt string
		tenant, other     int
	}{
		{"tenant identity_key", "tenant", `UPDATE chunks SET identity_key = 'memo:weekly one' WHERE identity_key = 'memo:weekly two'`, 1, 0},
		{"user natural_key", "user", `UPDATE chunk_memory_meta SET natural_key = 'Memo:staff-one' WHERE natural_key = 'Memo:staff-two'`, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			id := f.fileMerge("Bulletin", "Memo")
			// The minimal pair first: without the colliding row nothing is reported.
			if job := f.planProposal(id).Job; job == nil || job.CollisionsTotal != 0 || !job.Runnable {
				t.Fatalf("before the colliding row: %+v", job)
			}
			if err := f.d.exec(f.ctx, f.scopes[c.scope].key, c.stmt); err != nil {
				t.Fatal(err)
			}
			ch := f.planProposal(id)
			job := ch.Job
			if job.CollisionsTotal != c.tenant+c.other || len(job.Collisions) != c.tenant || job.CollisionsOtherScopes != c.other || job.Runnable {
				t.Fatalf("plan job = %+v, want %d tenant and %d other collisions, not runnable", job, c.tenant, c.other)
			}
			if !strings.Contains(strings.Join(ch.Notes, "\n"), renameCollisionCode) {
				t.Errorf("notes = %v, want %s", ch.Notes, renameCollisionCode)
			}
			before := f.mergeState()
			_, err := f.acceptMerge(id)
			if !errors.Is(err, ErrChangeRenameJobPending) || !strings.Contains(err.Error(), renameCollisionCode) {
				t.Fatalf("accept = %v, want %s", err, renameCollisionCode)
			}
			if term, ok := termByName(f.read(), "Bulletin"); !ok || term.EntryStatus != "" {
				t.Errorf("the refused merge retired Bulletin: %+v", term)
			}
			if got := f.mergeState(); !reflect.DeepEqual(got, before) {
				t.Errorf("the refused merge moved rows:\n got %v\nwant %v", got, before)
			}
			if got := f.strings(`SELECT count(*) FROM ontology_jobs`); !reflect.DeepEqual(got, []string{"0"}) {
				t.Errorf("the refused merge recorded a job: %v", got)
			}
		})
	}
}

// TestClassMerge_FinishDeletesTheEntryAndWritesTheFormerName: a survivor with no former
// name ends the merge with the merged class's entry deleted and @renamed_from on the
// survivor (alias: written), and an apply release of the ontology the merge left.
func TestClassMerge_FinishDeletesTheEntryAndWritesTheFormerName(t *testing.T) {
	classMergeFinishDeletesTheEntryAndWritesTheFormerName(t, newClassMergeFixture)
}

func TestClassMerge_FinishDeletesTheEntryAndWritesTheFormerNameOnPostgres(t *testing.T) {
	pgDocumentOrSkip(t)
	classMergeFinishDeletesTheEntryAndWritesTheFormerName(t, pgClassMergeFixture)
}

func classMergeFinishDeletesTheEntryAndWritesTheFormerName(t *testing.T, newFixture func(*testing.T) *classMergeFixture) {
	t.Helper()
	f := newFixture(t)
	releasesBefore, err := f.d.ontologyReleases(f.ctx, f.key, 100)
	if err != nil {
		t.Fatal(err)
	}
	rep := f.merge()
	if rep.Job.State != jobStateDone || rep.Job.Alias != mergeAliasWritten {
		t.Fatalf("job = %+v, want done with alias written", rep.Job)
	}
	if f.exists(f.bulletin) {
		t.Error("the merged class's entry was not deleted")
	}
	if _, ok := termByName(f.read(), "Bulletin"); ok {
		t.Error("the ontology still reads a class Bulletin")
	}
	if got := f.formerOf("Memo"); got != "Bulletin" {
		t.Errorf("Memo's @renamed_from = %q, want Bulletin", got)
	}
	// A writer still sending the merged name reaches the survivor.
	created := f.must(map[string]any{"op": "create_document", "scope": "tenant", "title": "Late one", "type": "Bulletin"})
	if created["document_id"] == nil {
		t.Fatalf("a write under the merged name after the merge = %v", created)
	}
	found := rowTitles(f.must(map[string]any{"op": "query_documents", "scope": "tenant", "type": "Memo"}), "documents")
	if !containsString(found, "Late one") {
		t.Errorf("type=Memo = %v, want the write sent under the merged name", found)
	}
	releases, err := f.d.ontologyReleases(f.ctx, f.key, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(releases) <= len(releasesBefore) || releases[0].ContentVersion != f.read().ContentVersion {
		t.Errorf("releases %d → %d, newest %+v; want an apply release of the merged ontology", len(releasesBefore), len(releases), releases[0])
	}
}

// mergedRowsLeft is, per step the finish check recounts, a scope's rows still under
// Bulletin, series points left out as the job's own finish check leaves them out (a
// point whose twin the survivor holds is never deleted, RFC GQ 9b).
func (f *classMergeFixture) mergedRowsLeft(sc renameScope) map[string]int {
	f.t.Helper()
	out := f.rowsUnderIn(sc, "Bulletin")
	delete(out, "measure_points")
	return out
}

// exists reports whether chunk id is still stored in the tenant scope.
func (f *classMergeFixture) exists(id string) bool {
	f.t.Helper()
	_, ok, err := f.d.getChunkRow(f.ctx, f.key, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return ok
}

// TestClassMerge_SurvivorWithAFormerNameKeepsATombstone: a class records one former
// name, so merging into a survivor that already records one keeps the merged class as a
// retired tombstone (alias: not_written); its rows still move, and a release is taken.
func TestClassMerge_SurvivorWithAFormerNameKeepsATombstone(t *testing.T) {
	classMergeSurvivorWithAFormerNameKeepsATombstone(t, newClassMergeFixture)
}

func TestClassMerge_SurvivorWithAFormerNameKeepsATombstoneOnPostgres(t *testing.T) {
	pgDocumentOrSkip(t)
	classMergeSurvivorWithAFormerNameKeepsATombstone(t, pgClassMergeFixture)
}

func classMergeSurvivorWithAFormerNameKeepsATombstone(t *testing.T, newFixture func(*testing.T) *classMergeFixture) {
	t.Helper()
	f := newFixture(t)
	if out, r := f.rename(f.ctx, f.memo, "Note"); r.IsError || jobState(t, out) != jobStateDone {
		t.Fatalf("rename Memo to Note: %s", r.Text)
	}
	releasesBefore, err := f.d.ontologyReleases(f.ctx, f.key, 100)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := f.acceptMerge(f.fileMerge("Bulletin", "Note"))
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if rep.Job == nil || rep.Job.State != jobStateDone || rep.Job.Alias != mergeAliasNotWritten {
		t.Fatalf("job = %+v, want done with alias not_written", rep.Job)
	}
	term, ok := termByName(f.read(), "Bulletin")
	if !ok || term.EntryStatus == "" || !f.exists(f.bulletin) {
		t.Errorf("Bulletin = %+v (held %v), want it kept, retired", term, ok)
	}
	if got := f.formerOf("Note"); got != "Memo" {
		t.Errorf("Note's @renamed_from = %q, want Memo kept", got)
	}
	for _, sc := range f.scopes {
		for step, n := range f.mergedRowsLeft(sc) {
			if n != 0 {
				t.Errorf("%s in the %s scope holds %d rows under Bulletin", step, sc.name, n)
			}
		}
	}
	releases, err := f.d.ontologyReleases(f.ctx, f.key, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(releases) <= len(releasesBefore) {
		t.Errorf("no release was taken of the merge (%d → %d)", len(releasesBefore), len(releases))
	}
}

// TestClassMerge_WriteUnderTheRetiredNameDuringTheJobIsRefused: the merge's first write
// retires the merged class, so while the job runs a new row under its name is refused
// (entry_retired) in every scope, and a row under the survivor's name is not.
func TestClassMerge_WriteUnderTheRetiredNameDuringTheJobIsRefused(t *testing.T) {
	classMergeWriteUnderTheRetiredNameDuringTheJobIsRefused(t, newClassMergeFixture)
}

func TestClassMerge_WriteUnderTheRetiredNameDuringTheJobIsRefusedOnPostgres(t *testing.T) {
	pgDocumentOrSkip(t)
	classMergeWriteUnderTheRetiredNameDuringTheJobIsRefused(t, pgClassMergeFixture)
}

func classMergeWriteUnderTheRetiredNameDuringTheJobIsRefused(t *testing.T, newFixture func(*testing.T) *classMergeFixture) {
	t.Helper()
	f := newFixture(t)
	// The minimal pair: before the merge the name takes new writes.
	f.must(map[string]any{"op": "create_document", "scope": "tenant", "title": "Early", "type": "Bulletin"})
	f.d.renameJobStop = func(string, string) bool { return true }
	rep := f.merge()
	if rep.Job.State != jobStateRunning {
		t.Fatalf("job = %+v, want it stopped, running", rep.Job)
	}
	for _, scope := range renameFixtureScopes {
		_, r := f.do(f.ctx, map[string]any{"op": "create_document", "scope": scope, "title": "During " + scope, "type": "Bulletin"})
		if !r.IsError || !strings.Contains(r.Text, "entry_retired") {
			t.Errorf("%s: a write under the merged name during the job = %s, want entry_retired", scope, r.Text)
		}
		f.must(map[string]any{"op": "create_document", "scope": scope, "title": "Survivor " + scope, "type": "Memo"})
	}
	f.d.renameJobStop = nil
	job, _ := f.d.unfinishedOntologyJob(f.ctx, f.key)
	if job == nil {
		t.Fatal("no unfinished job")
	}
	if st, err := f.d.ResumeOntologyJob(f.ctx, job.ID); err != nil || st.State != jobStateDone {
		t.Fatalf("resume: %+v, %v", st, err)
	}
	if got := f.rowsUnder("Bulletin"); got["documents_type"] != 0 {
		t.Errorf("rows left under Bulletin: %v", got)
	}
}

// TestClassMerge_OntologyMentionsFollow: the ontology's own mentions of the merged class
// — an instance's @a (and its registry key), a scheme's @projects, a relation's
// @domain, a class's ref field — name the survivor after the merge (C12).
func TestClassMerge_OntologyMentionsFollow(t *testing.T) {
	classMergeOntologyMentionsFollow(t, newClassMergeFixture)
}

func TestClassMerge_OntologyMentionsFollowOnPostgres(t *testing.T) {
	pgDocumentOrSkip(t)
	classMergeOntologyMentionsFollow(t, pgClassMergeFixture)
}

func classMergeOntologyMentionsFollow(t *testing.T, newFixture func(*testing.T) *classMergeFixture) {
	t.Helper()
	f := newFixture(t)
	if got := f.mentions("Bulletin"); len(got) != 4 {
		t.Fatalf("the fixture's mentions of Bulletin = %v, want four", got)
	}
	f.merge()
	read := f.read()
	if got := ontologyMentions(read, []string{"Bulletin"}); len(got) != 0 {
		t.Errorf("mentions of Bulletin after the merge: %+v", got)
	}
	kinds := map[string]bool{}
	for _, m := range ontologyMentions(read, []string{"Memo"}) {
		kinds[m.kind] = true
	}
	for _, k := range []string{memrank.MentionKindInstance, memrank.MentionKindScheme, memrank.MentionKindRelation, memrank.MentionKindClass} {
		if !kinds[k] {
			t.Errorf("no %s names Memo after the merge (%v)", k, kinds)
		}
	}
	for _, in := range read.Instances {
		if in.Name == "Head office" && (in.Class != "Memo" || !strings.HasPrefix(in.RegistryKey, "Memo:")) {
			t.Errorf("Head office = class %q, registry key %q; want Memo", in.Class, in.RegistryKey)
		}
	}
}

// TestClassMerge_SubjectKeyAliasReachesTheSurvivor: a writer still deriving the merged
// class's subject key (<merged>:<slug>) updates the subject the merge moved, in the
// tenant scope and a user scope, instead of minting a second one.
func TestClassMerge_SubjectKeyAliasReachesTheSurvivor(t *testing.T) {
	classMergeSubjectKeyAliasReachesTheSurvivor(t, newClassMergeFixture)
}

func TestClassMerge_SubjectKeyAliasReachesTheSurvivorOnPostgres(t *testing.T) {
	pgDocumentOrSkip(t)
	classMergeSubjectKeyAliasReachesTheSurvivor(t, pgClassMergeFixture)
}

func classMergeSubjectKeyAliasReachesTheSurvivor(t *testing.T, newFixture func(*testing.T) *classMergeFixture) {
	t.Helper()
	f := newFixture(t)
	f.merge()
	for _, scope := range []string{"tenant", "user"} {
		key := f.scopes[scope].key
		subject := f.stringsIn(key, `SELECT chunk_id FROM chunk_memory_meta WHERE natural_key = 'Memo:staff-one'`)
		if len(subject) != 1 {
			t.Fatalf("%s: subject under the survivor's key: %v", scope, subject)
		}
		if got := f.stringsIn(key, `SELECT from_key, to_key FROM subject_key_aliases`); !containsString(got, "Bulletin:staff-one→Memo:staff-one") {
			t.Errorf("%s: aliases = %v", scope, got)
		}
		out := f.must(map[string]any{"op": "upsert_chunk", "scope": scope, "natural_key": "Bulletin:staff-one",
			"title": "Staff one", "type": "Memo", "subject": "Staff one", "body": "Sent on Mondays."})
		if out["id"] != subject[0] || out["created"] != false || out["natural_key"] != "Memo:staff-one" {
			t.Errorf("%s: upsert under the merged key = %v, want an update of %s", scope, out, subject[0])
		}
	}
}

// TestPlanOntology_MergeOfAClassWithSubclassesIsRefused: a merge takes two leaf classes
// in force: one with a subclass, on either side, is refused, as are a class merged into
// itself and a relation (listed only); two leaves plan as a class_merge.
func TestPlanOntology_MergeOfAClassWithSubclassesIsRefused(t *testing.T) {
	planMergeOfAClassWithSubclassesRefused(t, newChangeFixture(t, retiredOntologyMD))
}

func TestPlanOntology_MergeOfAClassWithSubclassesIsRefusedOnPostgres(t *testing.T) {
	d, base := pgDocumentOrSkip(t)
	planMergeOfAClassWithSubclassesRefused(t, changeFixture{retiredFixture: &retiredFixture{t: t, d: d,
		ctx: operatorCtx(installTenantOntology(t, d, base, retiredOntologyMD, memrank.OntologyConfirmedStatus))}, agent: inRunCtx(base)})
}

func planMergeOfAClassWithSubclassesRefused(t *testing.T, f changeFixture) {
	t.Helper()
	plan := func(entry, into string) (connector.PlanOntologyResult, error) {
		return f.d.PlanOntology(f.ctx, []connector.OntologyChange{{Op: connector.OntologyPlanMerge, Entry: f.chunk(entry), Into: f.chunk(into)}})
	}
	for _, c := range []struct{ entry, into, want string }{
		{"Policy", "Memo", `"Policy" has the subclass`},
		{"Memo", "Policy", `"Policy" has the subclass`},
		{"Memo", "Memo", "not merged into itself"},
		{"supervises", "filed_under", mergeListedOnlyCode},
	} {
		if _, err := plan(c.entry, c.into); !errors.Is(err, connector.ErrOntologyPlanInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("merge %s into %s = %v, want invalid naming %q", c.entry, c.into, err, c.want)
		}
	}
	p, err := plan("Internal Policy", "Provision")
	if err != nil {
		t.Fatalf("merge of two leaves: %v", err)
	}
	if ch := p.Changes[0]; ch.Op != connector.OntologyPlanMerge || ch.Job == nil || ch.Job.Kind != ontologyJobKindClassMerge || ch.Risk == connector.OntologyRiskNone {
		t.Errorf("merge of two leaves = %+v", ch)
	}
	if _, err := f.d.PlanOntology(f.ctx, []connector.OntologyChange{{Op: connector.OntologyPlanRetire, Entry: f.chunk("Memo"), Into: f.chunk("Provision")}}); !errors.Is(err, connector.ErrOntologyPlanInvalid) {
		t.Errorf("into on a retire = %v, want invalid", err)
	}
}

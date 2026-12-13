package builtin

// document_ontology_unmerge_test.go — RFC HU P3 PR 2: rolling a concept merge back
// restores its placements (the unmerge fixed change of a rollback plan).
//
// The fixture is the concept merge's (document_ontology_concept_merge_test.go), with
// two of the placed tenant documents also tagged topics/risk. Risk is merged into
// Reporting; the rollback goes to the release the merge took first (catch_up).

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// newUnmergeFixture is the merge fixture with the placed documents only-on-risk and
// on-both tagged topics/risk in the tenant scope.
func newUnmergeFixture(t *testing.T, d *Document, base context.Context) *conceptMergeFixture {
	t.Helper()
	f := newConceptMergeFixtureWith(t, d, base)
	for _, doc := range []string{f.onlyRisk, f.both} {
		f.must(map[string]any{"op": "add_tags", "scope": "tenant", "document_id": doc, "tags": []string{"topics/risk"}})
	}
	return f
}

// preMergeRelease is the release the merge took before it wrote anything (catch_up).
func (f *conceptMergeFixture) preMergeRelease() OntologyRelease {
	f.t.Helper()
	rels := listedReleases(f.t, f.d, f.ctx)
	if len(rels) < 2 || rels[0].Reason != string(OntologyReleaseApply) {
		f.t.Fatalf("releases = %+v, want the merge's apply release over the one before it", rels)
	}
	return rels[1]
}

// unmergeState is what the rollback restores, read back.
func (f *conceptMergeFixture) unmergeState() map[string][]string {
	f.t.Helper()
	return map[string][]string{
		"on risk":                f.liveOn(f.risk),
		"on reporting":           f.liveOn(f.reporting),
		"on credit":              f.liveOn(f.credit),
		"credit under risk":      f.strings(`SELECT count(*) FROM chunks WHERE id = ? AND parent_id = ?`, f.credit, f.risk),
		"risk status":            f.strings(`SELECT coalesce(status, '') FROM chunks WHERE id = ?`, f.risk),
		"tenant placed doc tags": f.strings(`SELECT d.title, t.tag FROM document_tags t JOIN documents d ON d.id = t.document_id WHERE d.id IN (?, ?)`, f.onlyRisk, f.both),
	}
}

// unmergeChange is the rollback plan's unmerge change, failing the test when there is none.
func unmergeChange(t *testing.T, plan connector.PlanOntologyResult) connector.OntologyPlannedChange {
	t.Helper()
	for _, ch := range plan.Changes {
		if ch.Op == connector.OntologyPlanUnmerge {
			return ch
		}
	}
	t.Fatalf("the rollback plan has no unmerge change: %s", diffJSON(plan.Changes))
	return connector.OntologyPlannedChange{}
}

// rollbackPlan plans rolling back to release seq.
func (f *conceptMergeFixture) rollbackPlan(seq int64) connector.PlanOntologyResult {
	f.t.Helper()
	return (changeFixture{retiredFixture: f.retiredFixture}).rollbackPlan(seq)
}

// rollBack plans the rollback to release seq and applies it.
func (f *conceptMergeFixture) rollBack(seq int64) (RollbackReport, error) {
	f.t.Helper()
	return f.d.ApplyOntologyRollback(f.ctx, seq, f.rollbackPlan(seq).Fingerprint)
}

// wantUnmerged is the state a whole rollback of the merge leaves: every placement where
// it was before the merge; Credit risk back under Risk with its own placement; the tenant
// document that left Reporting tagged Risk again, the one still on Reporting tagged both.
var wantUnmerged = map[string][]string{
	"on risk":                {"On both→asserted", "Only on risk→asserted", "Proposed on risk→proposed", "Ruled off reporting→asserted"},
	"on reporting":           {"On both→asserted", "Ruled off reporting→rejected"},
	"on credit":              {"On credit risk→asserted"},
	"credit under risk":      {"1"},
	"risk status":            {""},
	"tenant placed doc tags": {"On both→topics/reporting", "On both→topics/risk", "Only on risk→topics/risk"},
}

// TestConceptUnmerge_RollbackRestoresPlacementsAndNarrower: rolling back the release a
// concept merge took plans an unmerge change counted as the apply then restores — the
// originals re-lived, the copies on the survivor expired as unmerged by the unmerge job,
// the narrower concept and its tags back under the merged concept, the restored tenant
// documents' tags back — and the ontology declares what the release declared.
func TestConceptUnmerge_RollbackRestoresPlacementsAndNarrower(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		d, base, _ := documentFixture(t)
		assertConceptUnmerged(t, newUnmergeFixture(t, d, base))
	})
	t.Run("postgres", func(t *testing.T) {
		d, base := pgDocumentOrSkip(t)
		assertConceptUnmerged(t, newUnmergeFixture(t, d, base))
	})
}

func assertConceptUnmerged(t *testing.T, f *conceptMergeFixture) {
	t.Helper()
	_, out := f.mergeRisk()
	mergeJob := asStr(out["merge_job"].(map[string]any)["id"])
	rel := f.preMergeRelease()

	ch := unmergeChange(t, f.rollbackPlan(rel.Seq))
	counts := map[string]int{}
	for name, c := range ch.Counts {
		counts[name] = c.N
	}
	if want := map[string]int{"placements_restored": 3, "placements_on_into_expired": 2, "placements_changed_since": 0, "placements_deleted": 0, "tags_restored": 2, "tags_not_restored": 4}; !reflect.DeepEqual(counts, want) {
		t.Errorf("unmerge counts = %v, want %v", counts, want)
	}
	if ch.Entry.ChunkID != f.risk || ch.Risk != connector.OntologyRiskStales || ch.Job == nil || ch.Job.Kind != ontologyJobKindConceptUnmerge ||
		!reflect.DeepEqual(ch.Job.TagMoves, []connector.OntologyTagMove{{From: "topics/reporting", To: "topics/risk"}}) {
		t.Errorf("unmerge change = %s, want Risk, risk stales, a concept_unmerge job moving topics/reporting to topics/risk", diffJSON(ch))
	}

	rep, err := f.rollBack(rel.Seq)
	if err != nil {
		t.Fatalf("rollback: %v (%s)", err, diffJSON(rep))
	}
	if !rep.Matches {
		t.Errorf("rollback report = %s, want the release's content version", diffJSON(rep))
	}
	var unmergeJob string
	for _, j := range rep.RenameJobs {
		if j.Kind == ontologyJobKindConceptUnmerge {
			unmergeJob = j.ID
			if j.State != jobStateDone || j.Entry != f.risk {
				t.Errorf("unmerge job = %+v, want done on Risk", j)
			}
		}
	}
	if got := f.unmergeState(); !reflect.DeepEqual(got, wantUnmerged) {
		t.Errorf("after the rollback:\n got %v\nwant %v", got, wantUnmerged)
	}
	if n := f.strings(`SELECT count(*) FROM chunk_edges WHERE to_id = ? AND judge_reason = ? AND judged_by = ? AND expired_at IS NOT NULL`,
		f.reporting, conceptUnmergeReason, unmergeJob); !reflect.DeepEqual(n, []string{"2"}) {
		t.Errorf("copies expired as unmerged by job %q = %v, want 2", unmergeJob, n)
	}
	if n := f.strings(`SELECT count(*) FROM chunk_edges WHERE judged_by = ?`, mergeJob); !reflect.DeepEqual(n, []string{"0"}) {
		t.Errorf("statements still judged by the merge job = %v, want none (each original re-lived with its own judge fields)", n)
	}
	risk := conceptOfTag(f.read(), "topics/risk")
	if risk.ChunkID != f.risk || risk.EntryStatus != "" || risk.MergedInto != "" {
		t.Errorf("topics/risk = %+v, want Risk in force, no @merged_into", risk)
	}
	// Credit risk's tags came back with it in every scope (the ordinary re-tag of its
	// move); Risk's own tag in user and agent scopes was recorded nowhere, so it stays.
	for _, s := range renameFixtureScopes {
		tags := strings.Join((&retagFixture{renameFixture: f.renameFixture}).tags(s), " ")
		if !strings.Contains(tags, "Credit memo→topics/risk/credit-risk") {
			t.Errorf("%s scope tags = %s, want Credit memo back on topics/risk/credit-risk", s, tags)
		}
		if !strings.Contains(tags, "Risk memo→topics/reporting") {
			t.Errorf("%s scope tags = %s, want Risk memo left on topics/reporting (no record of it)", s, tags)
		}
	}
	// Planned again, the rollback has nothing left to undo.
	for _, c := range f.rollbackPlan(rel.Seq).Changes {
		if c.Op == connector.OntologyPlanUnmerge {
			t.Errorf("planned again after the rollback, the plan still undoes a merge: %s", diffJSON(c))
		}
	}
}

// TestConceptUnmerge_CopyChangedSinceIsLeftAndListed: a copy an operator removed from
// the survivor after the merge is counted as changed since, and the rollback leaves it
// expired as the operator left it, and its original expired too; the other placements
// are restored.
func TestConceptUnmerge_CopyChangedSinceIsLeftAndListed(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		d, base, _ := documentFixture(t)
		assertUnmergeLeavesChanged(t, newUnmergeFixture(t, d, base))
	})
	t.Run("postgres", func(t *testing.T) {
		d, base := pgDocumentOrSkip(t)
		assertUnmergeLeavesChanged(t, newUnmergeFixture(t, d, base))
	})
}

func assertUnmergeLeavesChanged(t *testing.T, f *conceptMergeFixture) {
	t.Helper()
	f.mergeRisk()
	rel := f.preMergeRelease()
	copyID := f.strings(`SELECT e.id FROM chunk_edges e JOIN chunks c ON c.id = e.from_id WHERE e.to_id = ? AND c.document_id = ? AND e.expired_at IS NULL`,
		f.reporting, f.onlyRisk)
	if len(copyID) != 1 {
		t.Fatalf("live copies of only-on-risk on Reporting = %v, want one", copyID)
	}
	// Removed by hand, as the tree editor removes a placement.
	removed, err := f.d.OntologyPlacements(f.ctx, PlacementsRequest{Scheme: "topics",
		Changes: []PlacementChange{{DocumentID: f.onlyRisk, Remove: f.reporting}}})
	if err != nil || len(removed.Results) != 1 || removed.Results[0].Outcome != PlacementRemoved {
		t.Fatalf("remove the copy: %+v, %v", removed, err)
	}
	reason := f.strings(`SELECT judge_reason FROM chunk_edges WHERE id = ?`, copyID[0])
	orig := f.strings(`SELECT e.id FROM chunk_edges e JOIN chunks c ON c.id = e.from_id WHERE e.to_id = ? AND c.document_id = ?`, f.risk, f.onlyRisk)

	ch := unmergeChange(t, f.rollbackPlan(rel.Seq))
	if c := ch.Counts["placements_changed_since"]; c.N != 1 || !reflect.DeepEqual(c.Sample, orig) || c.Effect != connector.OntologyEffectKept {
		t.Errorf("placements_changed_since = %+v, want 1 kept, sampling only-on-risk's original %v", c, orig)
	}
	if c := ch.Counts["placements_restored"]; c.N != 2 {
		t.Errorf("placements_restored = %+v, want 2", c)
	}
	if _, err := f.rollBack(rel.Seq); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	want := map[string][]string{}
	for k, v := range wantUnmerged {
		want[k] = v
	}
	want["on risk"] = []string{"On both→asserted", "Proposed on risk→proposed", "Ruled off reporting→asserted"}
	want["tenant placed doc tags"] = []string{"On both→topics/reporting", "On both→topics/risk", "Only on risk→topics/reporting"}
	if got := f.unmergeState(); !reflect.DeepEqual(got, want) {
		t.Errorf("after the rollback:\n got %v\nwant %v", got, want)
	}
	if got := f.strings(`SELECT judge_reason FROM chunk_edges WHERE id = ?`, copyID[0]); !reflect.DeepEqual(got, reason) || reflect.DeepEqual(got, []string{conceptUnmergeReason}) {
		t.Errorf("the removed copy's judge_reason = %v, want the removal's %v, untouched", got, reason)
	}
}

// TestConceptUnmerge_DeletedDocumentIsNotReLived: a document deleted after the merge
// (a delete marks its rows, RFC HW) is counted as placements_deleted, and the rollback
// never re-lives its placement on the merged concept; the others are restored.
func TestConceptUnmerge_DeletedDocumentIsNotReLived(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		d, base, _ := documentFixture(t)
		assertUnmergeSkipsDeleted(t, newUnmergeFixture(t, d, base))
	})
	t.Run("postgres", func(t *testing.T) {
		d, base := pgDocumentOrSkip(t)
		assertUnmergeSkipsDeleted(t, newUnmergeFixture(t, d, base))
	})
}

func assertUnmergeSkipsDeleted(t *testing.T, f *conceptMergeFixture) {
	t.Helper()
	f.mergeRisk()
	rel := f.preMergeRelease()
	orig := f.strings(`SELECT e.id FROM chunk_edges e JOIN chunks c ON c.id = e.from_id WHERE e.to_id = ? AND c.document_id = ?`, f.risk, f.onlyRisk)
	if len(orig) != 1 {
		t.Fatalf("only-on-risk's original on Risk = %v, want one", orig)
	}
	f.must(map[string]any{"op": "delete_document", "scope": "tenant", "id": f.onlyRisk})
	if n := f.strings(`SELECT count(*) FROM documents WHERE id = ? AND deleted_at IS NOT NULL`, f.onlyRisk); !reflect.DeepEqual(n, []string{"1"}) {
		t.Fatalf("only-on-risk deleted rows = %v, want the document marked deleted", n)
	}

	ch := unmergeChange(t, f.rollbackPlan(rel.Seq))
	if c := ch.Counts["placements_deleted"]; c.N != 1 || !reflect.DeepEqual(c.Sample, orig) {
		t.Errorf("placements_deleted = %+v, want 1 sampling only-on-risk's original %v", c, orig)
	}
	if c := ch.Counts["placements_restored"]; c.N != 2 {
		t.Errorf("placements_restored = %+v, want 2", c)
	}
	if _, err := f.rollBack(rel.Seq); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if n := f.strings(`SELECT count(*) FROM chunk_edges WHERE id = ? AND expired_at IS NULL`, orig[0]); !reflect.DeepEqual(n, []string{"0"}) {
		t.Errorf("the deleted document's original is live = %v, want it left expired", n)
	}
	if got, want := f.liveOn(f.risk), []string{"On both→asserted", "Proposed on risk→proposed", "Ruled off reporting→asserted"}; !reflect.DeepEqual(got, want) {
		t.Errorf("live on Risk = %v, want %v", got, want)
	}
}

// TestRollback_RefusedWhenAMergeCannotBeUndone: the rollback plan, and so its apply,
// refuses without writing while the concept merge is unfinished, and when the merged
// concept carries @merged_into but no merge of it is recorded since the release.
func TestRollback_RefusedWhenAMergeCannotBeUndone(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		assertUnmergeRefusals(t, func(t *testing.T) *conceptMergeFixture {
			d, base, _ := documentFixture(t)
			return newUnmergeFixture(t, d, base)
		})
	})
	t.Run("postgres", func(t *testing.T) {
		pgDocumentOrSkip(t)
		assertUnmergeRefusals(t, func(t *testing.T) *conceptMergeFixture {
			d, base := pgDocumentOrSkip(t)
			return newUnmergeFixture(t, d, base)
		})
	})
}

func assertUnmergeRefusals(t *testing.T, newFixture func(*testing.T) *conceptMergeFixture) {
	t.Helper()
	refused := func(t *testing.T, f *conceptMergeFixture, seq int64, wantMsg string) {
		t.Helper()
		before := f.unmergeState()
		_, err := f.d.PlanOntology(f.ctx, []connector.OntologyChange{{Op: connector.OntologyPlanRelease, Seq: seq}})
		if !errors.Is(err, connector.ErrOntologyPlanInvalid) || !strings.Contains(err.Error(), wantMsg) {
			t.Errorf("plan = %v, want invalid naming %q", err, wantMsg)
		}
		if _, err := f.d.ApplyOntologyRollback(f.ctx, seq, "x"); !errors.Is(err, connector.ErrOntologyPlanInvalid) {
			t.Errorf("apply = %v, want the plan's refusal", err)
		}
		if got := f.unmergeState(); !reflect.DeepEqual(got, before) {
			t.Errorf("a refused rollback wrote:\n got %v\nwant %v", got, before)
		}
	}
	t.Run("merge unfinished", func(t *testing.T) {
		f := newFixture(t)
		f.d.renameJobStop = func(scope, s string) bool { return scope == "tenant" && s == conceptMergeFirstStep }
		f.mergeRisk()
		f.d.renameJobStop = nil
		rels := listedReleases(t, f.d, f.ctx)
		if len(rels) != 1 {
			t.Fatalf("releases = %+v, want the catch_up release alone (the stopped job took none)", rels)
		}
		refused(t, f, rels[0].Seq, "is unfinished")
	})
	t.Run("markers missing", func(t *testing.T) {
		f := newFixture(t)
		f.mergeRisk()
		rel := f.preMergeRelease()
		// The merge's job row as if recorded before the release: nothing since it to undo,
		// while Risk still says it was merged.
		if err := f.d.exec(f.ctx, f.key, `UPDATE ontology_jobs SET created_at = 0 WHERE kind = ?`, ontologyJobKindConceptMerge); err != nil {
			t.Fatal(err)
		}
		refused(t, f, rel.Seq, "@merged_into")
	})
	t.Run("concept deleted", func(t *testing.T) {
		f := newFixture(t)
		f.mergeRisk()
		rel := f.preMergeRelease()
		// Risk's chunk marked deleted, as a delete leaves it (RFC HW).
		if err := f.d.exec(f.ctx, f.key, `UPDATE chunks SET deleted_at = 1 WHERE id = ?`, f.risk); err != nil {
			t.Fatal(err)
		}
		refused(t, f, rel.Seq, "was deleted after the merge")
	})
}

// TestConceptUnmerge_InterruptedRollbackResumes: an unmerge stopped after its step is
// finished by the job resume; one that could not start (the ontology job lease held)
// leaves the rollback partially applied, and planning and applying it again restores
// the rest. Either way the state is a whole rollback's, and running the finished job's
// step again changes nothing.
func TestConceptUnmerge_InterruptedRollbackResumes(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		assertUnmergeResumes(t, func(t *testing.T) *conceptMergeFixture {
			d, base, _ := documentFixture(t)
			return newUnmergeFixture(t, d, base)
		})
	})
	t.Run("postgres", func(t *testing.T) {
		pgDocumentOrSkip(t)
		assertUnmergeResumes(t, func(t *testing.T) *conceptMergeFixture {
			d, base := pgDocumentOrSkip(t)
			return newUnmergeFixture(t, d, base)
		})
	})
}

func assertUnmergeResumes(t *testing.T, newFixture func(*testing.T) *conceptMergeFixture) {
	t.Helper()
	t.Run("stopped job", func(t *testing.T) {
		f := newFixture(t)
		f.mergeRisk()
		rel := f.preMergeRelease()
		f.d.renameJobStop = func(scope, s string) bool { return scope == "tenant" && s == conceptUnmergeFirstStep }
		rep, err := f.rollBack(rel.Seq)
		f.d.renameJobStop = nil
		if err != nil {
			t.Fatalf("rollback: %v", err)
		}
		job, _ := f.d.unfinishedOntologyJob(f.ctx, f.key)
		if job == nil || job.Kind != ontologyJobKindConceptUnmerge || job.Into != f.reporting || job.Merge == "" || len(rep.Warnings) == 0 {
			t.Fatalf("stopped: job %+v, warnings %v; want an unfinished concept_unmerge into Reporting, warned", job, rep.Warnings)
		}
		st, err := f.d.ResumeOntologyJob(f.ctx, job.ID)
		if err != nil || st.State != jobStateDone {
			t.Fatalf("resume: %+v, %v", st, err)
		}
		if got := f.unmergeState(); !reflect.DeepEqual(got, wantUnmerged) {
			t.Errorf("resumed:\n got %v\nwant %v", got, wantUnmerged)
		}
		// Its step run again from the start: every original is decided as before.
		done := st.Done[conceptUnmergeFirstStep]
		job.State, job.Step, job.Doc, job.Done, job.ScopesDone = jobStateRunning, conceptUnmergeFirstStep, "", "", 0
		job.Counts = st.Done
		if err := f.d.saveOntologyJob(f.ctx, f.key, job); err != nil {
			t.Fatal(err)
		}
		if st, err := f.d.ResumeOntologyJob(f.ctx, job.ID); err != nil || st.State != jobStateDone || st.Done[conceptUnmergeFirstStep] != done {
			t.Fatalf("run again: %+v, %v; want done, restoring nothing more than the %d", st, err, done)
		}
		if got := f.unmergeState(); !reflect.DeepEqual(got, wantUnmerged) {
			t.Errorf("run again:\n got %v\nwant %v", got, wantUnmerged)
		}
	})
	t.Run("start refused", func(t *testing.T) {
		f := newFixture(t)
		f.mergeRisk()
		rel := f.preMergeRelease()
		const held = "test:holder"
		f.d.unmergeStartHook = func() {
			if l, err := f.d.acquireDocumentLease(f.ctx, f.key, ontologyRenameLeaseName, held, time.Now(), time.Minute); err != nil || !l.Acquired {
				t.Fatalf("lease: %+v, %v", l, err)
			}
		}
		_, err := f.rollBack(rel.Seq)
		f.d.unmergeStartHook = nil
		if !errors.Is(err, ErrRollbackPartiallyApplied) {
			t.Fatalf("rollback with the lease held = %v, want partially_applied", err)
		}
		if got := f.liveOn(f.risk); !reflect.DeepEqual(got, []string{"Ruled off reporting→asserted"}) {
			t.Errorf("live on Risk after the stopped rollback = %v, want the placements still on Reporting", got)
		}
		plan := f.rollbackPlan(rel.Seq)
		if len(plan.Changes) != 1 || plan.Changes[0].Op != connector.OntologyPlanUnmerge {
			t.Fatalf("planned again = %s, want the unmerge alone", diffJSON(plan.Changes))
		}
		// Applied again while the lease is still held, nothing is written: unavailable.
		if _, err := f.d.ApplyOntologyRollback(f.ctx, rel.Seq, plan.Fingerprint); !errors.Is(err, connector.ErrOntologyPlanUnavailable) {
			t.Fatalf("the unmerge alone with the lease held = %v, want unavailable", err)
		}
		if _, err := f.d.releaseDocumentLease(f.ctx, f.key, ontologyRenameLeaseName, held); err != nil {
			t.Fatal(err)
		}
		if _, err := f.d.ApplyOntologyRollback(f.ctx, rel.Seq, plan.Fingerprint); err != nil {
			t.Fatalf("second apply: %v", err)
		}
		if got := f.unmergeState(); !reflect.DeepEqual(got, wantUnmerged) {
			t.Errorf("after the second apply:\n got %v\nwant %v", got, wantUnmerged)
		}
	})
}

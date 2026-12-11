package subjectmergetest

// Rolling a concept merge back (RFC HU P3 PR 2): the rollback plan's unmerge change and
// the rollback that applies it, over HTTP, gRPC and MCP of one server each.

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// TestOntologyRollback_UndoesAConceptMergeOnEveryTransport: after Risk is merged into
// Reporting, rolling back to the release before the merge plans an unmerge change and,
// applied on each transport, puts the placement back on Risk, reports the unmerge step
// and a done concept_unmerge job, and the reports are the same on all three.
func TestOntologyRollback_UndoesAConceptMergeOnEveryTransport(t *testing.T) {
	var first *connector.OntologyRollbackReport
	for _, s := range rollbackSurfaces {
		e := newEnv(t)
		risk, reporting := e.seedRetagPlan()
		doc := e.docCall(`{"op":"create_document","scope":"tenant","title":"Placed on risk"}`)
		e.docCall(fmt.Sprintf(`{"op":"link_chunks","scope":"tenant","from_id":%q,"to_id":%q,"kind":"subject"}`, doc["root_chunk_id"], risk))
		before, err := e.doc.ListOntologyReleases(e.docCtx())
		if err != nil {
			t.Fatal(err)
		}
		plan, o := e.planHTTP(operator, []connector.OntologyChange{{Op: connector.OntologyPlanMerge, Entry: risk, Into: reporting}})
		if !o.ok {
			t.Fatalf("%s: merge plan refused: %s %s", s.name, o.code, o.raw)
		}
		rev := e.opDocCall(fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, risk))["revision"]
		e.opDocCall(fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"revision":%v,"merge_into":%q,"plan_fingerprint":%q}`,
			risk, rev, reporting, plan.Fingerprint))
		rels, err := e.doc.ListOntologyReleases(e.docCtx())
		if err != nil || len(rels) < 2 {
			t.Fatalf("%s: releases after the merge = %+v, %v", s.name, rels, err)
		}
		seq := rels[1].Seq // the newest before the merge's apply release
		if len(before) > 0 && seq < before[0].Seq {
			t.Fatalf("%s: release %d is older than the newest before the merge (%d)", s.name, seq, before[0].Seq)
		}

		rp := e.releasePlan(seq)
		var unmerge *connector.OntologyPlannedChange
		for i := range rp.Changes {
			if rp.Changes[i].Op == connector.OntologyPlanUnmerge {
				unmerge = &rp.Changes[i]
			}
		}
		if unmerge == nil || unmerge.Entry.ChunkID != risk || unmerge.Counts["placements_restored"].N != 1 || unmerge.Job == nil || unmerge.Job.Kind != "concept_unmerge" {
			t.Fatalf("%s: rollback plan = %+v, want an unmerge of Risk restoring 1 placement", s.name, rp.Changes)
		}
		ro := s.rollback(e, operator, seq, rp.Fingerprint)
		if !ro.ok {
			t.Fatalf("%s: rollback refused: %s %s", s.name, ro.code, ro.raw)
		}
		rep := ro.res.Rollback
		var unmerged bool
		for _, st := range rep.Applied {
			unmerged = unmerged || (st.Op == connector.OntologyPlanUnmerge && st.Entry == risk)
		}
		var job *connector.OntologyJobStatus
		for i := range rep.RenameJobs {
			if rep.RenameJobs[i].Kind == "concept_unmerge" {
				job = &rep.RenameJobs[i]
			}
		}
		if !unmerged || job == nil || job.State != "done" {
			t.Errorf("%s: rollback = %+v, want an unmerge step of Risk and a done concept_unmerge job", s.name, rep)
		}
		// Planned again, nothing is left to undo.
		for _, ch := range e.releasePlan(seq).Changes {
			if ch.Op == connector.OntologyPlanUnmerge {
				t.Errorf("%s: planned again, the plan still undoes the merge", s.name)
			}
		}
		// Ids and times differ from server to server; the rest of the report must not.
		rep.ContentVersion, rep.ReleaseContentVersion = "", ""
		for i := range rep.Applied {
			rep.Applied[i].Entry, rep.Applied[i].NewID = "", ""
		}
		for i := range rep.RenameJobs {
			j := &rep.RenameJobs[i]
			j.ID, j.Entry, j.From, j.To, j.ToTags, j.CreatedAt, j.UpdatedAt = "", "", nil, "", nil, 0, 0
		}
		if first == nil {
			first = &rep
		} else if !reflect.DeepEqual(rep, *first) {
			t.Errorf("%s report = %+v\nhttp = %+v", s.name, rep, *first)
		}
	}
}

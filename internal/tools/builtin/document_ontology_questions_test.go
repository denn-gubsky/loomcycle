package builtin

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// RFC GQ P7.2 — the Questions section as the ontology reader reads it, and the guards
// that keep questions out of everything that is not about questions.

// questionsMD is the Questions section appended to retiredOntologyMD: a group with two
// questions, one nested group, a question at the top, and a question with no @expect.
const questionsMD = "\n## Questions\n@section questions\n\n" +
	"### Retention\n\n" +
	"#### Which document sets the retention period?\n@expect key policy:retention\n@expect path /policies/retention\n\n" +
	"#### Archives\n\n" +
	"##### Who may destroy an archived file?\n@expect work law:xx/1#article-2\n\n" +
	"### Is there a reporting duty?\n@expect key policy:reporting\n\n" +
	"### Nobody wrote the sources yet\n"

func newQuestionsFixture(t *testing.T) changeFixture {
	t.Helper()
	return newChangeFixture(t, retiredOntologyMD+questionsMD)
}

func questionOf(t *testing.T, read OntologyRead, text string) memrank.OntologyQuestion {
	t.Helper()
	for _, q := range read.Questions {
		if q.Question == text {
			return q
		}
	}
	t.Fatalf("no question %q in the read (%d questions; section issues %v)", text, len(read.Questions), read.QuestionIssues)
	return memrank.OntologyQuestion{}
}

// runCtx is an agent in a run holding the tenant grants: off the operator plane.
func (f changeFixture) runCtx() context.Context { return inRunCtx(f.ctx) }

func TestOntologyRead_QuestionsSectionIsReadAsQuestions(t *testing.T) {
	f := newQuestionsFixture(t)
	read := f.read()
	if !hasSection(read.Sections, memrank.SectionQuestions) {
		t.Fatalf("sections = %v, want questions among them (issues %v)", read.Sections, read.Issues)
	}
	for _, iss := range read.Issues {
		if strings.Contains(iss, "section kind") {
			t.Errorf("the Questions section was read as an unknown kind: %s", iss)
		}
	}
	if len(read.Questions) != 4 {
		t.Fatalf("questions = %d, want 4: %+v", len(read.Questions), read.Questions)
	}
	q := questionOf(t, read, "Which document sets the retention period?")
	want := []memrank.QuestionSource{{Form: "key", Value: "policy:retention"}, {Form: "path", Value: "/policies/retention"}}
	if q.ChunkID != f.chunk("Which document sets the retention period?") || !reflect.DeepEqual(q.Sources, want) ||
		!reflect.DeepEqual(q.Groups, []string{"Retention"}) || len(q.Issues) != 0 {
		t.Errorf("question = %+v", q)
	}
	for _, name := range []string{"Retention", "Archives", "Is there a reporting duty?", "Which document sets the retention period?"} {
		if _, ok := termByName(read, name); ok {
			t.Errorf("%q was read as a class", name)
		}
	}
	for _, p := range read.Proposals {
		if strings.Contains(p.Name, "?") {
			t.Errorf("a question was read as a proposal: %+v", p)
		}
	}
	if _, ok := termByName(read, "Provision"); !ok || len(read.Relations) == 0 {
		t.Error("the rest of the ontology is not in force beside the Questions section")
	}
}

// TestOntologyRead_GroupsNestAndMeanNothingElse: a heading with children and no @expect
// only groups; its title is in the group path of each question under it and nowhere
// else, and a chunk under a question is not read.
func TestOntologyRead_GroupsNestAndMeanNothingElse(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD+strings.Replace(questionsMD, "@expect key policy:reporting\n\n",
		"@expect key policy:reporting\n\n#### A note under the question\n@expect key policy:x\n\n", 1))
	read := f.read()
	q := questionOf(t, read, "Who may destroy an archived file?")
	if !reflect.DeepEqual(q.Groups, []string{"Retention", "Archives"}) || len(q.Issues) != 0 {
		t.Errorf("nested question = %+v, want groups [Retention Archives] and no issue", q)
	}
	if top := questionOf(t, read, "Is there a reporting duty?"); top.Groups != nil {
		t.Errorf("a question at the top reads groups %v", top.Groups)
	}
	for _, q := range read.Questions {
		if q.Question == "Retention" || q.Question == "Archives" || q.Question == "A note under the question" {
			t.Errorf("a group or a nested chunk was read as a question: %+v", q)
		}
	}
	parent := questionOf(t, read, "Is there a reporting duty?")
	if !strings.Contains(strings.Join(parent.Issues, "; "), "questions do not nest") {
		t.Errorf("the chunk under a question is not reported on it: %v", parent.Issues)
	}
	if len(read.QuestionIssues) != 0 {
		t.Errorf("section issues = %v, want none", read.QuestionIssues)
	}
}

// TestOntologyRead_ProposedChunkUnderQuestionsIsNotRead: questions take no proposals —
// a chunk under the section marked proposed is neither a question nor a proposal, and
// the section says so. (An agent cannot place one there: the section is withheld from
// it, so the parent reads as missing; the operator's chunk stands in for an old one.)
func TestOntologyRead_ProposedChunkUnderQuestionsIsNotRead(t *testing.T) {
	f := newQuestionsFixture(t)
	read := f.read()
	v := map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": read.DocumentID,
		"parent_id": read.SectionChunks[memrank.SectionQuestions], "title": "Is this proposed?",
		"body": "@expect key policy:proposed", "status": memrank.OntologyStatusProposed}
	if _, r := f.do(f.runCtx(), v); !r.IsError || !strings.Contains(r.Text, "no such parent_id") {
		t.Errorf("an agent filed a chunk under the withheld section: %s", r.Text)
	}
	if _, r := f.do(f.ctx, v); r.IsError {
		t.Fatalf("file a proposed chunk: %s", r.Text)
	}
	read = f.read()
	if len(read.Questions) != 4 {
		t.Errorf("questions = %d, want the 4 in force", len(read.Questions))
	}
	for _, p := range read.Proposals {
		if p.Name == "Is this proposed?" {
			t.Errorf("the chunk was read as a proposal: %+v", p)
		}
	}
	if !strings.Contains(strings.Join(read.QuestionIssues, "\n"), `"Is this proposed?": questions take no proposals`) {
		t.Errorf("section issues = %v, want the proposal named", read.QuestionIssues)
	}
	if strings.Contains(strings.Join(read.Issues, "\n"), "Is this proposed?") {
		t.Errorf("the section's issue reached the document's issues: %v", read.Issues)
	}
}

// TestOntologyRead_QuestionIssuesAreNotDocumentIssues: a question's issues stay on it —
// never in read.Issues, which agents are shown, nor in the plan's issue list.
func TestOntologyRead_QuestionIssuesAreNotDocumentIssues(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD+questionsMD+"\n### Bad lines?\n@expect sideways x\n@as_of 2020\n")
	read := f.read()
	bad := questionOf(t, read, "Bad lines?")
	if len(bad.Issues) != 2 {
		t.Errorf("issues on the question = %v, want two", bad.Issues)
	}
	empty := questionOf(t, read, "Nobody wrote the sources yet")
	if len(empty.Issues) != 1 || empty.Issues[0] != memrank.IssueQuestionNeedsExpect {
		t.Errorf("issues on the empty question = %v", empty.Issues)
	}
	all := strings.Join(append(append([]string{}, read.Issues...), ontologyIssues(read)...), "\n")
	for _, s := range append(bad.Issues, memrank.IssueQuestionNeedsExpect, "sideways", "Bad lines?") {
		if strings.Contains(all, s) {
			t.Errorf("a question's issue reached the document's issues: %q in %s", s, all)
		}
	}
}

// TestOntologyRead_QuestionsPastTheCapAreCut: the section reads at most
// MaxQuestionsPerSection questions; the rest are cut, with an issue of the section.
func TestOntologyRead_QuestionsPastTheCapAreCut(t *testing.T) {
	var b strings.Builder
	b.WriteString(retiredOntologyMD + "\n## Questions\n@section questions\n\n")
	for i := 0; i < memrank.MaxQuestionsPerSection+2; i++ {
		b.WriteString("### Question " + strconv.Itoa(i) + "?\n@expect key k:" + itoa(i) + "\n\n")
	}
	read := newChangeFixture(t, b.String()).read()
	if len(read.Questions) != memrank.MaxQuestionsPerSection {
		t.Errorf("questions = %d, want %d", len(read.Questions), memrank.MaxQuestionsPerSection)
	}
	if !strings.Contains(strings.Join(read.QuestionIssues, "\n"), "2 more were cut") {
		t.Errorf("section issues = %v, want the cut", read.QuestionIssues)
	}
}

// TestOntologyRead_ChunkDeeperThanEightIsNotRead: depth counts from the section; a chunk
// below MaxQuestionDepth is not read, with an issue of the section.
func TestOntologyRead_ChunkDeeperThanEightIsNotRead(t *testing.T) {
	f := newQuestionsFixture(t)
	read := f.read()
	parent := read.SectionChunks[memrank.SectionQuestions]
	for i := 1; i <= memrank.MaxQuestionDepth; i++ {
		out := f.must(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": read.DocumentID,
			"parent_id": parent, "title": "level " + strconv.Itoa(i)})
		parent = out["id"].(string)
	}
	f.must(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": read.DocumentID,
		"parent_id": parent, "title": "Too deep?", "body": "@expect key policy:deep"})
	read = f.read()
	for _, q := range read.Questions {
		if q.Question == "Too deep?" {
			t.Errorf("the chunk at depth %d was read: %+v", memrank.MaxQuestionDepth+1, q)
		}
	}
	if !strings.Contains(strings.Join(read.QuestionIssues, "\n"), `"Too deep?" is more than 8 levels`) {
		t.Errorf("section issues = %v", read.QuestionIssues)
	}
}

func TestLockedHeader_OnQuestionsSectionIsAnIssue(t *testing.T) {
	md := strings.Replace(retiredOntologyMD+questionsMD, "@section questions\n", "@section questions\n@locked\n", 1)
	read := newChangeFixture(t, md).read()
	if !strings.Contains(strings.Join(read.Issues, "\n"), "@locked on the questions section header has no effect") {
		t.Errorf("issues = %v, want the locked header named", read.Issues)
	}
	if len(read.Questions) != 4 {
		t.Errorf("questions = %d, want 4", len(read.Questions))
	}
}

// TestOntologyRead_RetiredStatusUnderQuestionsRaisesNoRetiredIssue: the retired checks
// skip the section, as they skip Review — a question is not an entry a status applies to.
func TestOntologyRead_RetiredStatusUnderQuestionsRaisesNoRetiredIssue(t *testing.T) {
	f := newQuestionsFixture(t)
	if text := f.setStatus(f.ctx, f.chunk("Retention"), memrank.OntologyStatusRetired); text != "" {
		t.Fatalf("set status: %s", text)
	}
	read := f.read()
	if strings.Contains(strings.Join(read.Issues, "\n"), "is live under the retired") {
		t.Errorf("a question raised a retired issue: %v", read.Issues)
	}
}

func TestOntologyRelease_QuestionsAreCopiedAndReadBack(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		f := changeFixture{retiredFixture: &retiredFixture{t: t, d: d,
			ctx: operatorCtx(installTenantOntology(t, d, base, retiredOntologyMD+questionsMD, memrank.OntologyConfirmedStatus))}}
		rel := takeRelease(t, d, f.ctx, OntologyReleaseConfirm)
		entries := releaseEntries(t, d, f.ctx, rel.Seq)
		id := f.chunk("Which document sets the retention period?")
		if e, ok := entries[id]; !ok || !strings.Contains(e.body, "@expect key policy:retention") {
			t.Fatalf("the question was not copied with its body: %+v (%v)", e, ok)
		}
		loaded, err := d.loadRelease(f.ctx, mustTenantKey(t, d, f.ctx), rel.Seq)
		if err != nil {
			t.Fatalf("load the release: %v", err)
		}
		if !reflect.DeepEqual(loaded.questions, f.read().Questions) {
			t.Errorf("read back %+v\nwant     %+v", loaded.questions, f.read().Questions)
		}
		for cid := range loaded.items {
			if cid == id {
				t.Error("a question is an item of the release diff")
			}
		}
	})
}

// --- guards (plan §3.5, P7.2) ---

// promptOf is what renderOntology builds for a run: the classes, relations and schemes.
func promptOf(f changeFixture) string {
	read := f.read()
	return memrank.RenderOntology(memrank.EffectiveOntology(read.Terms, read.Confirmed), read.Confirmed) +
		memrank.RenderRelations(f.d.EffectiveRelationsFor(f.ctx)) + memrank.RenderSchemes(f.d.EffectiveSchemesFor(f.ctx))
}

func TestRenderOntology_QuestionsLeaveThePromptByteIdentical(t *testing.T) {
	without := promptOf(newChangeFixture(t, retiredOntologyMD))
	with := promptOf(newQuestionsFixture(t))
	if without == "" || with != without {
		t.Errorf("the prompt changed with a Questions section:\nwithout %q\nwith    %q", without, with)
	}
}

func TestOntologyContentVersion_QuestionEditDoesNotChangeIt(t *testing.T) {
	f := newQuestionsFixture(t)
	before := currentContentVersion(t, f.d, f.ctx)
	id := f.chunk("Is there a reporting duty?")
	if r := f.change(f.ctx, "update_chunk", id, map[string]any{"title": "Is there a reporting duty, and to whom?",
		"body": "@expect key policy:reporting\n@expect path /policies/reporting"}); r.IsError {
		t.Fatalf("edit the question: %s", r.Text)
	}
	f.must(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": f.read().DocumentID,
		"parent_id": f.chunk("Retention"), "title": "A new question?", "body": "@expect key policy:new"})
	if after := currentContentVersion(t, f.d, f.ctx); after != before {
		t.Errorf("a question edit moved the content version %s → %s", before, after)
	}
}

// The pair: a class edit beside the questions does move it, so the test above is not
// passing because nothing moves the version.
func TestOntologyContentVersion_ClassEditBesideQuestionsChangesIt(t *testing.T) {
	f := newQuestionsFixture(t)
	before := currentContentVersion(t, f.d, f.ctx)
	if r := f.change(f.ctx, "update_chunk", f.chunk("event"), map[string]any{"body": "Something that happened.\n- `name` text\n"}); r.IsError {
		t.Fatalf("edit the class: %s", r.Text)
	}
	if after := currentContentVersion(t, f.d, f.ctx); after == before {
		t.Error("a class edit left the content version unchanged")
	}
}

func TestOntologyPlan_QuestionChunkIsNotAnEntry(t *testing.T) {
	f := newQuestionsFixture(t)
	read := f.read()
	id := f.chunk("Is there a reporting duty?")
	if _, ok := planEntries(read)[id]; ok {
		t.Fatal("a question chunk is a plan entry")
	}
	if _, ok := planEntries(read)[read.SectionChunks[memrank.SectionQuestions]]; ok {
		t.Fatal("the Questions header is a plan entry")
	}
	if _, err := f.d.PlanOntology(f.ctx, []connector.OntologyChange{{Op: connector.OntologyPlanRetire, Entry: id}}); err == nil {
		t.Error("planning a retire of a question was accepted")
	}
}

func TestOntologyGuard_AgentCannotWriteAQuestion(t *testing.T) {
	f := newQuestionsFixture(t)
	read := f.read()
	agent := f.runCtx()
	if _, r := f.do(agent, map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": read.DocumentID,
		"parent_id": read.SectionChunks[memrank.SectionQuestions], "title": "Planted?", "body": "@expect key policy:x"}); !r.IsError {
		t.Error("an agent added a question to the ontology")
	}
	id := f.chunk("Is there a reporting duty?")
	for _, op := range []string{"update_chunk", "delete_chunk"} {
		if r := f.change(agent, op, id, map[string]any{"body": "@expect key policy:elsewhere", "revision": 1}); !r.IsError {
			t.Errorf("an agent's %s of a question was applied", op)
		}
	}
	if _, r := f.propose(map[string]any{"section": memrank.SectionQuestions, "name": "Planted?"}); !r.IsError {
		t.Error("propose_entity filed a question")
	}
	if got := questionOf(t, f.read(), "Is there a reporting duty?"); got.Sources[0].Value != "policy:reporting" {
		t.Errorf("the question changed: %+v", got)
	}
}

func TestOntologyGuard_OperatorEditsAndDeletesAQuestionWithoutAPlan(t *testing.T) {
	f := newQuestionsFixture(t)
	id := f.chunk("Is there a reporting duty?")
	if r := f.change(f.ctx, "update_chunk", id, map[string]any{"title": "Who receives the report?", "body": "@expect key policy:reporting"}); r.IsError {
		t.Fatalf("edit: %s", r.Text)
	}
	questionOf(t, f.read(), "Who receives the report?")
	if r := f.change(f.ctx, "delete_chunk", id, nil); r.IsError {
		t.Fatalf("delete: %s", r.Text)
	}
	if len(f.read().Questions) != 3 {
		t.Errorf("questions = %d after the delete, want 3", len(f.read().Questions))
	}
}

func TestRollback_LeavesQuestionsAsTheyAre(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		f := changeFixture{retiredFixture: &retiredFixture{t: t, d: d,
			ctx: operatorCtx(installTenantOntology(t, d, base, retiredOntologyMD+questionsMD, memrank.OntologyConfirmedStatus))}}
		rel := takeRelease(t, d, f.ctx, OntologyReleaseConfirm)
		id := f.chunk("Is there a reporting duty?")
		if r := f.change(f.ctx, "update_chunk", id, map[string]any{"body": "@expect key policy:changed"}); r.IsError {
			t.Fatalf("edit the question: %s", r.Text)
		}
		added := f.must(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": f.read().DocumentID,
			"parent_id": f.chunk("Retention"), "title": "Added since?", "body": "@expect key policy:new"})["id"].(string)
		f.addClass("Ledger") // a difference the rollback does undo
		want := f.read().Questions

		plan := f.rollbackPlan(rel.Seq)
		for _, ch := range plan.Changes {
			if ch.Entry.ChunkID == id || ch.Entry.ChunkID == added {
				t.Errorf("the rollback plans a change of a question: %+v", ch)
			}
		}
		if _, err := d.ApplyOntologyRollback(f.ctx, rel.Seq, plan.Fingerprint); err != nil {
			t.Fatalf("apply: %v", err)
		}
		if got := f.read().Questions; !reflect.DeepEqual(got, want) {
			t.Errorf("questions after the rollback:\n%+v\nwant\n%+v", got, want)
		}
	})
}

package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// RFC GQ P7.4 — run_questions on the ontology plan: each competency question's title is
// searched in the tenant scope, and it passes when a source its @expect lines name is
// among the first ten documents; the plan's retires and deletes say which questions
// rest only on what they take out of force. Every test runs on both tiers.

// runQuestionsMD: document classes with a subclass and a title identity, a class known
// under a former name, an entity class with an instance, and a class whose meaning
// carries the query words — so an unexcluded search would find the ontology itself.
const runQuestionsMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n" +
	"### Document\n- `title` text\n\n" +
	"#### Policy\n@identity\n\n##### Internal Policy\n\n" +
	"#### Rule\n@identity\n@renamed_from Regulation\n\n" +
	"#### Memo\nalpha beta gamma, written down.\n\n" +
	"### Company\n\n" +
	"## Instances\n@section instances\n\n### Acme\n@a Company\n"

// The query of most questions, and the noise words that rank documents below it.
const runQ = "alpha beta"

func runVocab() []string {
	v := []string{"alpha", "beta", "gamma", "delta"}
	for i := 1; i <= 20; i++ {
		v = append(v, fmt.Sprintf("n%d", i))
	}
	return v
}

// rankedBody is a body the search ranks i-th for runQ: the query words and i noise words.
func rankedBody(i int) string {
	b := runQ
	for n := 1; n <= i; n++ {
		b += fmt.Sprintf(" n%d", n)
	}
	return b
}

type runQuestionsFixture struct {
	t   *testing.T
	d   *Document
	ctx context.Context // the tenant's operator
}

// eachRunQuestionsTier runs body on the sqlite tier and, with the aux DSN set, on the
// postgres tier. The store keeps vectors and the embedder is a fixed vocabulary, so a
// body's rank for runQ is fixed by its noise words.
func eachRunQuestionsTier(t *testing.T, body func(t *testing.T, d *Document, base context.Context)) {
	t.Run("sqlite", func(t *testing.T) {
		d, base, _ := documentFixture(t)
		body(t, d, base)
	})
	t.Run("postgres", func(t *testing.T) {
		d, base := pgDocumentOrSkip(t)
		body(t, d, base)
	})
}

// newRunQuestionsFixture installs runQuestionsMD with questions as its Questions
// section, confirmed, and adopts its instance.
func newRunQuestionsFixture(t *testing.T, d *Document, base context.Context, questions string) *runQuestionsFixture {
	t.Helper()
	d.Store = newVectorStore(d.Store)
	d.Embedder = newFakeEmbedder("fake", "m1", runVocab()...)
	md := runQuestionsMD
	if questions != "" {
		md += "\n## Questions\n@section questions\n\n" + questions
	}
	ctx := operatorCtx(installTenantOntology(t, d, base, md, memrank.OntologyConfirmedStatus))
	if _, err := d.AdoptInstances(ctx, false); err != nil {
		t.Fatalf("adopt instances: %v", err)
	}
	return &runQuestionsFixture{t: t, d: d, ctx: ctx}
}

func (f *runQuestionsFixture) exec(v map[string]any) map[string]any {
	f.t.Helper()
	b, _ := json.Marshal(v)
	out, r := docExec(f.t, f.d, f.ctx, string(b))
	if r.IsError {
		f.t.Fatalf("%v: %s", v["op"], r.Text)
	}
	return out
}

// doc files a tenant document at path, of typ (none for ""), titled title, with one
// chunk per body; it returns the document id.
func (f *runQuestionsFixture) doc(path, typ, title string, bodies ...string) string {
	f.t.Helper()
	v := map[string]any{"op": "create_document", "scope": "tenant", "title": title, "path": path}
	if typ != "" {
		v["type"] = typ
	}
	id := f.exec(v)["document_id"].(string)
	for i, b := range bodies {
		f.exec(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": id, "title": fmt.Sprintf("Part %d", i+1), "body": b})
	}
	return id
}

// ranked files n documents /kb/r1 … /kb/rn, the i-th ranked i-th for runQ.
func (f *runQuestionsFixture) ranked(n int) []string {
	f.t.Helper()
	ids := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		ids = append(ids, f.doc(fmt.Sprintf("/kb/r%d", i), "", fmt.Sprintf("Ranked %d", i), rankedBody(i)))
	}
	return ids
}

func (f *runQuestionsFixture) entry(title string) string {
	f.t.Helper()
	read, ok := f.d.tenantOntologyRead(f.ctx)
	if !ok {
		f.t.Fatal("the ontology could not be read")
	}
	res, err := f.d.query(f.ctx, mustTenantKey(f.t, f.d, f.ctx), `SELECT id FROM chunks WHERE document_id = ? AND title = ?`, read.DocumentID, title)
	if err != nil || len(res.Rows) != 1 {
		f.t.Fatalf("entry %q: %v %v", title, err, res)
	}
	return asStr(res.Rows[0][0])
}

// run plans changes with run_questions on the operator plane.
func (f *runQuestionsFixture) run(changes ...connector.OntologyChange) *connector.OntologyQuestionsRun {
	f.t.Helper()
	res, err := f.d.PlanOntologyWith(f.ctx, changes, PlanOntologyOptions{RunQuestions: true})
	if err != nil {
		f.t.Fatalf("plan with run_questions: %v", err)
	}
	if res.Questions == nil {
		f.t.Fatal("the plan carries no questions block")
	}
	return res.Questions
}

func questionResult(t *testing.T, run *connector.OntologyQuestionsRun, text string) connector.OntologyQuestionResult {
	t.Helper()
	for _, q := range run.Questions {
		if q.Question == text {
			return q
		}
	}
	t.Fatalf("no question %q in the run: %+v", text, run.Questions)
	return connector.OntologyQuestionResult{}
}

func question(title string, expects ...string) string {
	s := "### " + title + "\n"
	for _, e := range expects {
		s += "@expect " + e + "\n"
	}
	return s + "\n"
}

func TestRunQuestions_PassesWhenAnExpectedDocumentIsInTheFirstTen(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r10"))
		ids := f.ranked(11)
		q := questionResult(t, f.run(), "Alpha beta")
		if q.Result != connector.OntologyQuestionPass || q.Sources[0].DocumentID != ids[9] || q.Sources[0].Rank != 10 {
			t.Errorf("question = %+v, want pass with /kb/r10 at rank 10", q)
		}
	})
}

func TestRunQuestions_FailsWhenItIsEleventh(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r11"))
		f.ranked(11)
		run := f.run()
		q := questionResult(t, run, "Alpha beta")
		if q.Result != connector.OntologyQuestionFail || q.Sources[0].Rank != 11 || q.WouldFail {
			t.Errorf("question = %+v, want fail with /kb/r11 at rank 11", q)
		}
		if run.Fail != 1 || run.Pass != 0 || run.Ran != 1 || !run.Complete || run.TopDocuments != 10 || run.Backend != "in_process" {
			t.Errorf("run = %+v", run)
		}
	})
}

// TestRunQuestions_CountsDocumentsNotChunks: one document holds the five best chunks,
// so the expected document's chunk is fourteenth and the document is tenth.
func TestRunQuestions_CountsDocumentsNotChunks(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r14"))
		f.doc("/kb/r1", "", "Ranked 1-5", rankedBody(1), rankedBody(2), rankedBody(3), rankedBody(4), rankedBody(5))
		for i := 6; i <= 14; i++ {
			f.doc(fmt.Sprintf("/kb/r%d", i), "", fmt.Sprintf("Ranked %d", i), rankedBody(i))
		}
		q := questionResult(t, f.run(), "Alpha beta")
		if q.Result != connector.OntologyQuestionPass || q.Sources[0].Rank != 10 {
			t.Errorf("question = %+v, want pass at document rank 10", q)
		}
	})
}

// TestRunQuestions_OntologyDocumentIsNeverAHit: the Memo class's meaning holds the
// query words, so a search that did not leave the ontology out would rank it first and
// push the tenth document to eleventh; and a source naming the ontology resolves to
// nothing.
func TestRunQuestions_OntologyDocumentIsNeverAHit(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta gamma", "path /kb/r10", "path "+memrank.OntologyPath))
		ids := f.ranked(10)
		// Staging: a plain search on the operator plane ranks the ontology's own chunks
		// (the Memo class, the question itself) above every other document.
		read, _ := d.tenantOntologyRead(f.ctx)
		out := f.exec(map[string]any{"op": "search", "scope": "tenant", "query": "alpha beta gamma", "limit": 1})
		if hits := out["chunks"].([]any); len(hits) != 1 || hits[0].(map[string]any)["document_id"] != read.DocumentID {
			t.Fatalf("staging: the best match of a plain search is %v, want a chunk of the ontology", hits)
		}
		q := questionResult(t, f.run(), "Alpha beta gamma")
		if q.Result != connector.OntologyQuestionPass || q.Sources[0].DocumentID != ids[9] || q.Sources[0].Rank != 10 {
			t.Errorf("question = %+v, want pass with /kb/r10 at rank 10", q)
		}
		if s := q.Sources[1]; s.DocumentID != "" || !strings.Contains(s.Issue, "document of the ontology") {
			t.Errorf("the ontology source = %+v, want unresolved with an issue", s)
		}
	})
}

func TestRunQuestions_UnresolvedExpectIsAnIssueNotAFailure(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "key policy:nothing", "path /kb/nowhere", "path /kb", "work law:none#a-1"))
		f.ranked(1)
		run := f.run()
		q := questionResult(t, run, "Alpha beta")
		if q.Result != connector.OntologyQuestionUnresolved || run.Unresolved != 1 || run.Fail != 0 || run.Ran != 1 || !run.Complete {
			t.Fatalf("run = %+v, want one unresolved question", run)
		}
		for _, s := range q.Sources {
			if s.DocumentID != "" || s.Issue == "" {
				t.Errorf("source %+v resolved or carries no issue", s)
			}
		}
	})
}

func TestRunQuestions_KeyUnderAFormerClassNameResolves(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "key Regulation:Retention", "key rule:retention"))
		id := f.doc("/kb/retention", "Rule", "Retention", rankedBody(1))
		q := questionResult(t, f.run(), "Alpha beta")
		for _, s := range q.Sources {
			if s.DocumentID != id || s.Issue != "" {
				t.Errorf("source %+v, want document %s", s, id)
			}
		}
		if q.Result != connector.OntologyQuestionPass {
			t.Errorf("question = %+v, want pass", q)
		}
	})
}

// TestRunQuestions_AnchorIsReadNotAssigned: a work's parts get anchors lazily. The run
// reads them and never assigns one: before resolve_anchor the source is unresolved and
// the document still has no anchor; after it, the source resolves.
func TestRunQuestions_AnchorIsReadNotAssigned(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "work law:xx/1#article-2"))
		out := f.exec(map[string]any{"op": "import_md", "scope": "tenant", "work_key": "law:xx/1", "reimport": true,
			"markdown": "# Act\n\n## Article 2\n\n" + rankedBody(1) + "\n"})
		docID := out["document_id"].(string)
		key := mustTenantKey(t, d, f.ctx)
		// A work whose parts have no anchor yet: imported before anchors, or by a path
		// that leaves them to resolve_anchor.
		if err := d.exec(f.ctx, key, `UPDATE chunks SET anchor = NULL, stable_id = NULL WHERE document_id = ?`, docID); err != nil {
			t.Fatal(err)
		}
		anchored := func() int64 {
			res, err := d.query(f.ctx, key, `SELECT count(*) FROM chunks WHERE document_id = ? AND anchor IS NOT NULL`, docID)
			if err != nil {
				if schemaMissing(err) {
					return 0
				}
				t.Fatal(err)
			}
			return asInt64Val(res.Rows[0][0])
		}
		if n := anchored(); n != 0 {
			t.Fatalf("staging: the import assigned %d anchors; the test needs a work with none", n)
		}
		q := questionResult(t, f.run(), "Alpha beta")
		if q.Result != connector.OntologyQuestionUnresolved || !strings.Contains(q.Sources[0].Issue, "anchor") {
			t.Errorf("before resolve_anchor: %+v, want unresolved for the anchor", q)
		}
		if n := anchored(); n != 0 {
			t.Fatalf("the run assigned %d anchors", n)
		}
		r := f.exec(map[string]any{"op": "resolve_anchor", "scope": "tenant", "work_key": "law:xx/1", "anchor": "article-2"})
		if r["chunk_id"] == nil {
			t.Fatalf("staging: resolve_anchor found no part article-2: %v", r)
		}
		q = questionResult(t, f.run(), "Alpha beta")
		if q.Result != connector.OntologyQuestionPass || q.Sources[0].DocumentID != docID {
			t.Errorf("after resolve_anchor: %+v, want pass on the work", q)
		}
	})
}

// TestRunQuestions_RetiringTheClassOfTheOnlyExpectedSourceWouldFail: retiring Policy
// takes its subclass's documents out of force. A question whose only passing source is
// one would fail; one with a second passing source elsewhere would not.
func TestRunQuestions_RetiringTheClassOfTheOnlyExpectedSourceWouldFail(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/internal")+
			question("Alpha beta delta", "path /kb/internal", "path /kb/memo"))
		f.doc("/kb/internal", "Internal Policy", "Internal", rankedBody(1))
		f.doc("/kb/memo", "Memo", "A memo", rankedBody(2)+" delta")
		run := f.run(connector.OntologyChange{Op: connector.OntologyPlanRetire, Entry: f.entry("Policy")})
		only := questionResult(t, run, "Alpha beta")
		if only.Result != connector.OntologyQuestionPass || !only.OutOfForce || !only.WouldFail || !only.Sources[0].OutOfForce {
			t.Errorf("only source retired: %+v, want pass, out of force, would fail", only)
		}
		two := questionResult(t, run, "Alpha beta delta")
		if two.Result != connector.OntologyQuestionPass || !two.OutOfForce || two.WouldFail || two.Sources[1].OutOfForce {
			t.Errorf("a second source in force: %+v, want pass, out of force, not would fail", two)
		}
		if run.Note == "" {
			t.Error("a counted retire carries no note that documents stay searchable")
		}
	})
}

func TestRunQuestions_RetiringAnotherClassLeavesItPassing(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/internal"))
		f.doc("/kb/internal", "Internal Policy", "Internal", rankedBody(1))
		q := questionResult(t, f.run(connector.OntologyChange{Op: connector.OntologyPlanRetire, Entry: f.entry("Memo")}), "Alpha beta")
		if q.Result != connector.OntologyQuestionPass || q.OutOfForce || q.WouldFail {
			t.Errorf("question = %+v, want pass, in force, not would fail", q)
		}
	})
}

// TestRunQuestions_InstanceDeleteTakesItsSubjectOutOfForce: Acme was adopted as a
// subject; deleting the instance takes the subject's document out of force.
func TestRunQuestions_InstanceDeleteTakesItsSubjectOutOfForce(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /facts/acme"))
		subject := f.exec(map[string]any{"op": "get_document", "scope": "tenant", "path": "/facts/acme"})["document_id"].(string)
		f.exec(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": subject, "title": "About", "body": rankedBody(1)})
		q := questionResult(t, f.run(connector.OntologyChange{Op: connector.OntologyPlanDelete, Entry: f.entry("Acme")}), "Alpha beta")
		if q.Result != connector.OntologyQuestionPass || q.Sources[0].DocumentID != subject || !q.OutOfForce || !q.WouldFail {
			t.Errorf("question = %+v, want pass on the subject, out of force, would fail", q)
		}
	})
}

// TestRunQuestions_RetireProposalCountsAsTheRetire: a plan of an agent's retire proposal
// counts as the retire it stands for.
func TestRunQuestions_RetireProposalCountsAsTheRetire(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/internal"))
		f.doc("/kb/internal", "Internal Policy", "Internal", rankedBody(1))
		out, r := docExec(t, d, inRunCtx(base), `{"op":"propose_entity","change":"retire","entry":"`+f.entry("Policy")+`","body":"Unused."}`)
		if r.IsError {
			t.Fatalf("propose: %s", r.Text)
		}
		q := questionResult(t, f.run(connector.OntologyChange{Op: connector.OntologyPlanProposal, ID: out["chunk_id"].(string)}), "Alpha beta")
		if !q.OutOfForce || !q.WouldFail {
			t.Errorf("question = %+v, want out of force and would fail under the proposal", q)
		}
	})
}

func TestRunQuestions_WithoutAnEmbedderAnswersNotRun(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r1")+question("Gamma", "path /kb/none"))
		f.ranked(1)
		d.Embedder = nil
		run := f.run()
		if q := questionResult(t, run, "Alpha beta"); q.Result != connector.OntologyQuestionNotRun || q.Sources[0].DocumentID == "" {
			t.Errorf("resolved question = %+v, want not_run with its source resolved", q)
		}
		if q := questionResult(t, run, "Gamma"); q.Result != connector.OntologyQuestionUnresolved {
			t.Errorf("unresolved question = %+v, want unresolved", q)
		}
		if run.NotRun != 1 || run.Complete || run.Unavailable == "" || run.Ran != 1 {
			t.Errorf("run = %+v, want one not_run, incomplete, unavailable named", run)
		}
	})
}

// budgetEmbedder moves a fake clock on by step at each search.
type budgetEmbedder struct {
	*fakeEmbedder
	at   *time.Time
	step time.Duration
}

func (e budgetEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	*e.at = e.at.Add(e.step)
	return e.fakeEmbedder.Embed(ctx, texts)
}

// TestRunQuestions_BudgetCutMarksTheRestNotRun: each search takes 15 seconds of a
// 20-second budget, so the first two questions run and the third is not reached.
func TestRunQuestions_BudgetCutMarksTheRestNotRun(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r1")+
			question("Alpha", "path /kb/r1")+question("Beta", "path /kb/r1"))
		f.ranked(1)
		at := time.Unix(0, 0)
		d.Embedder = budgetEmbedder{fakeEmbedder: d.Embedder.(*fakeEmbedder), at: &at, step: 15 * time.Second}
		res, err := d.planOntologyWith(f.ctx, nil, PlanOntologyOptions{RunQuestions: true},
			questionsRunClock{budget: 20 * time.Second, now: func() time.Time { return at }})
		if err != nil {
			t.Fatal(err)
		}
		run := res.Questions
		got := []string{}
		for _, q := range run.Questions {
			got = append(got, q.Result)
		}
		if strings.Join(got, ",") != "pass,pass,not_run" || run.Complete || run.NotRun != 1 || run.Ran != 2 {
			t.Errorf("results %v, run %+v; want pass,pass,not_run and incomplete", got, run)
		}
	})
}

// TestRunQuestions_WithheldQuestionsAreStillRun: the plan reads the Questions section
// whole even when the ctx carries the withholding a read off the operator plane gets.
func TestRunQuestions_WithheldQuestionsAreStillRun(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r1"))
		f.ranked(1)
		w, err := d.questionWithholdingFor(inRunCtx(base), mustTenantKey(t, d, f.ctx))
		if err != nil || !w.active() {
			t.Fatalf("staging: no withholding for a run: %v", err)
		}
		res, err := d.PlanOntologyWith(withQuestionWithholding(f.ctx, w), nil, PlanOntologyOptions{RunQuestions: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Questions.Questions) != 1 || res.Questions.Questions[0].Result != connector.OntologyQuestionPass {
			t.Errorf("questions = %+v, want the one question passing", res.Questions)
		}
	})
}

// TestRunQuestions_QuestionEditMovesThePlanFingerprint (plan §8 risk 4): editing a
// question stales the plans computed before it, as an entry edit does.
func TestRunQuestions_QuestionEditMovesThePlanFingerprint(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r1"))
		plan := func() string {
			res, err := d.PlanOntologyWith(f.ctx, nil, PlanOntologyOptions{RunQuestions: true})
			if err != nil {
				t.Fatal(err)
			}
			return res.Fingerprint
		}
		before := plan()
		id := f.entry("Alpha beta")
		rev := f.exec(map[string]any{"op": "get_chunk", "scope": "tenant", "id": id})["revision"]
		f.exec(map[string]any{"op": "update_chunk", "scope": "tenant", "id": id, "body": "@expect path /kb/r2\n", "revision": rev})
		if after := plan(); after == before {
			t.Errorf("a question edit left the plan fingerprint at %s", before)
		}
	})
}

func TestPlanOntology_WithoutRunQuestionsAnswersAsBefore(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r1"))
		f.ranked(1)
		ch := connector.OntologyChange{Op: connector.OntologyPlanRetire, Entry: f.entry("Memo")}
		got, err := d.PlanOntologyWith(f.ctx, []connector.OntologyChange{ch}, PlanOntologyOptions{})
		if err != nil {
			t.Fatal(err)
		}
		want, err := d.PlanOntology(f.ctx, []connector.OntologyChange{ch})
		if err != nil {
			t.Fatal(err)
		}
		gb, _ := json.Marshal(got)
		wb, _ := json.Marshal(want)
		if string(gb) != string(wb) || strings.Contains(string(gb), `"questions"`) {
			t.Errorf("plan without run_questions\n %s\nwant\n %s", gb, wb)
		}
	})
}

func TestPlanOntology_RunQuestionsAloneNeedsNoChanges(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r1"))
		f.ranked(1)
		res, err := d.PlanOntologyWith(f.ctx, nil, PlanOntologyOptions{RunQuestions: true})
		if err != nil {
			t.Fatalf("run_questions with no changes: %v", err)
		}
		other, err := d.PlanOntology(f.ctx, []connector.OntologyChange{{Op: connector.OntologyPlanRetire, Entry: f.entry("Memo")}})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Changes) != 0 || res.Fingerprint == "" || res.Fingerprint != other.Fingerprint || res.ContentVersion != other.ContentVersion ||
			res.Questions == nil || res.Questions.Pass != 1 || res.Questions.Note != "" {
			t.Errorf("plan = %+v, want no change, the ontology's fingerprint and one passing question", res)
		}
	})
}

func TestPlanOntology_NoChangesWithoutRunQuestionsIsRefused(t *testing.T) {
	eachRunQuestionsTier(t, func(t *testing.T, d *Document, base context.Context) {
		f := newRunQuestionsFixture(t, d, base, question("Alpha beta", "path /kb/r1"))
		_, err := d.PlanOntologyWith(f.ctx, nil, PlanOntologyOptions{})
		if !errors.Is(err, connector.ErrOntologyPlanInvalid) {
			t.Errorf("plan of no changes = %v, want invalid", err)
		}
	})
}

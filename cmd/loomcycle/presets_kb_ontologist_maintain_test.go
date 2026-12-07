package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// kb/ontologist with signals "maintain" (RFC GQ P7.11): report mode over the four
// opt-in signals of ontology_signals, against the real Document tool.

// ontMaintainOntologyMD has an instanced class (organization, by Head Office), a class
// whose chunks carry an undeclared field (Invoice), two pairs of near-duplicate classes
// (Contract and Contracts, whose rows share no identity value; Ticket and Tickets,
// whose rows do) and three entries nothing uses (Archive, Ledger, oversees).
const ontMaintainOntologyMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n### Document\n\n#### Guide\nA how-to guide.\n\n" +
	"### organization\nAn organisation the tenant deals with.\n\n" +
	"### Invoice\nA bill sent.\n- `total` number\n\n" +
	"### Contract\nAn agreement.\n- `number` text @identity\n- `party` text\n\n" +
	"### Contracts\nAn agreement, again.\n- `number` text @identity\n- `party` text\n\n" +
	"### Ticket\nA support ticket.\n- `number` text @identity\n\n" +
	"### Tickets\nA support ticket, again.\n- `number` text @identity\n\n" +
	"### Archive\nNothing is filed as one.\n\n" +
	"### Ledger\nNothing is filed as one either.\n\n" +
	"## Relations\n@section relations\n\n### oversees\nOne body oversees another.\n\n" +
	"## Instances\n@section instances\n\n### Head Office\n@a organization\n"

// newOntMaintainFixture is ontMaintainOntologyMD confirmed, with a corpus each of the
// four signals finds something in: five recurring subjects (one more than the
// instances' cap), a field on six Invoice chunks of two documents, both class pairs
// with rows, and the three unused entries older than the unused age (one more than
// the retirements' cap).
func newOntMaintainFixture(t *testing.T) (*ontFixture, map[string]string) {
	t.Helper()
	d, author, _, op := annRealDocumentOp(t)
	withRealOntology(t, d, author, ontMaintainOntologyMD)
	f := &ontFixture{t: t, d: d, op: op}

	for i := 0; i < 5; i++ {
		key := fmt.Sprintf("organization:org-%d", i)
		// Each subject its own title: maintain propose names an instance by it.
		subj := realDoc(t, d, op, fmt.Sprintf(`{"op":"create_document","scope":"tenant","title":%q,"type":"organization","subject":%q,"natural_key":%q,"path":"/facts/org-%d"}`,
			ontMaintainSubjectTitle(i), ontTitleMark+fmt.Sprintf(" org %d", i), key, i))
		// Three other documents point at the subject; the first subject gets a
		// fourth, so it ranks first.
		n := 3
		if i == 0 {
			n = 4
		}
		for j := 0; j < n; j++ {
			from := realDoc(t, d, op, fmt.Sprintf(`{"op":"create_document","scope":"tenant","title":%q,"type":"Guide"}`, ontTitleMark+" pointer"))
			f.edge(from["root_chunk_id"].(string), subj["root_chunk_id"].(string), "related", "asserted")
		}
	}

	a, b := f.doc("Guide"), f.doc("Guide")
	typed := func(docID, class string, n int, fields string) {
		for i := 0; i < n; i++ {
			realDoc(t, d, op, fmt.Sprintf(`{"op":"create_chunk","scope":"tenant","document_id":%q,"title":%q,"type":%q,"body":%q,"fields":%s}`,
				docID, ontTitleMark+" part", class, ontBodyMark, fields))
		}
	}
	typed(a, "Invoice", 3, `{"total":5,"currency":"EUR"}`)
	typed(b, "Invoice", 3, `{"total":7,"currency":"USD"}`)
	typed(a, "Contract", 1, `{"number":"C-1","party":"x"}`)
	typed(a, "Contract", 1, `{"number":"C-2","party":"x"}`)
	typed(b, "Contracts", 1, `{"number":"C-9","party":"y"}`)
	typed(a, "Ticket", 1, `{"number":"T-1"}`)
	typed(b, "Tickets", 1, `{"number":"T-1"}`)

	ids := ontEntryIDs(t, f)
	for _, name := range []string{"Archive", "Ledger", "oversees"} {
		f.backdate(ids[name])
	}
	return f, ids
}

// ontMaintainSubjectTitle is the title of the fixture's i-th recurring subject.
func ontMaintainSubjectTitle(i int) string { return fmt.Sprintf("%s org %d", ontTitleMark, i) }

// ontEntryIDs maps each chunk title of the ontology document to its id.
func ontEntryIDs(t *testing.T, f *ontFixture) map[string]string {
	t.Helper()
	o := realDoc(t, f.d, f.op, `{"op":"describe_ontology"}`)
	cs := realDoc(t, f.d, f.op, fmt.Sprintf(`{"op":"query_chunks","scope":"tenant","document_id":%q,"limit":1000}`, o["document_id"]))["chunks"].([]any)
	ids := map[string]string{}
	for _, c := range cs {
		m := c.(map[string]any)
		ids[fmt.Sprint(m["title"])] = fmt.Sprint(m["id"])
	}
	return ids
}

// backdate makes a tenant chunk older than the unused-entry age (90 days).
func (f *ontFixture) backdate(id string) {
	f.t.Helper()
	key := sqlmem.ScopeKey{Tenant: "tnt", Scope: "tenant", ScopeID: "tnt"}
	sql := f.d.SqlMem.DocPlane()
	at := time.Now().Add(-100 * 24 * time.Hour).UnixNano()
	if _, err := sql.Exec(context.Background(), key, sql.Rebind(`UPDATE chunks SET created_at = ? WHERE id = ?`), []any{at, id}, 0); err != nil {
		f.t.Fatalf("backdate %s: %v", id, err)
	}
}

// ontRecording wraps the Document tool and records each call's op, whether the
// tool classifies it as a read, and the signals ontology_signals was asked for.
type ontRecording struct {
	tools.Tool
	mu      sync.Mutex
	ops     []string
	writes  []string
	signals [][]string
}

func (c *ontRecording) CallIsRead(input json.RawMessage) (string, bool, error) {
	return c.Tool.(tools.ModalTool).CallIsRead(input)
}

func (c *ontRecording) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	op, read, _ := c.Tool.(tools.ModalTool).CallIsRead(raw)
	var in struct {
		Signals []string `json:"signals"`
	}
	_ = json.Unmarshal(raw, &in)
	c.mu.Lock()
	c.ops = append(c.ops, op)
	if !read {
		c.writes = append(c.writes, op)
	}
	if op == "ontology_signals" {
		c.signals = append(c.signals, in.Signals)
	}
	c.mu.Unlock()
	return c.Tool.Execute(ctx, raw)
}

func ontMaintainCandidates(rep map[string]any, kind string) []map[string]any {
	var out []map[string]any
	cs, _ := rep["candidates"].([]any)
	for _, c := range cs {
		if m, _ := c.(map[string]any); m["kind"] == kind {
			out = append(out, m)
		}
	}
	return out
}

// TestKBOntologist_MaintainReportCallsNoModelAndWritesNothing: signals maintain asks
// ontology_signals for the four maintain lists and reports what each found and the
// proposals a pass would file, within the per-pass caps: four of five recurring
// subjects as instance adds (the most pointed at first), the Invoice field as a class
// edit, the Contract pair as a merge (the Ticket pair, whose rows share an identity
// value, held as collisions), and two of three unused entries as retirements (the
// longest unused first). It spends no model call, makes only read calls, files
// nothing, and carries no title or body.
func TestKBOntologist_MaintainReportCallsNoModelAndWritesNothing(t *testing.T) {
	f, ids := newOntMaintainFixture(t)
	before := f.openProposals()
	doc := &ontRecording{Tool: f.d}
	model := &ontNoModel{}
	r := runOntologistThrough(t, doc, knowledgeBaseConfig(t).Agents["kb/ontologist"].Code, ontShippedPolicy(t),
		`{"signals":"maintain"}`, model, "run-ontologist")
	rep := r.report

	if rep["status"] != "complete" || rep["mode"] != "report" || rep["pass"] != "maintain" ||
		rep["model_calls"] != float64(0) || model.calls.Load() != 0 {
		t.Fatalf("report = %v (model calls %d); want a complete maintain report with no model call", rep, model.calls.Load())
	}
	if len(doc.writes) != 0 || f.openProposals() != before {
		t.Errorf("maintain report wrote: write ops %v, open proposals %d -> %d", doc.writes, before, f.openProposals())
	}
	want := "near_duplicates,recurring_subjects,undeclared_fields,unused_entries"
	if len(doc.signals) != 1 {
		t.Fatalf("ontology_signals called %d times, want once (ops %v)", len(doc.signals), doc.ops)
	}
	got := append([]string(nil), doc.signals[0]...)
	sort.Strings(got)
	if strings.Join(got, ",") != want {
		t.Errorf("ontology_signals asked for %v, want the four maintain signals", doc.signals[0])
	}

	s, _ := rep["signals"].(map[string]any)
	found := func(sig, key string) any { m, _ := s[sig].(map[string]any); return m[key] }
	if found("recurring_subjects", "listed") != float64(5) || found("undeclared_fields", "fields") != float64(1) ||
		found("near_duplicates", "classes") != float64(2) || found("unused_entries", "listed") != float64(3) {
		t.Errorf("signals = %v, want 5 subjects, 1 field, 2 class pairs and 3 unused entries", s)
	}
	caps, _ := rep["caps"].(map[string]any)
	for k, v := range map[string]float64{"instances": 4, "fields": 2, "merges": 2, "retirements": 2, "total": 10} {
		if caps[k] != v {
			t.Errorf("caps = %v, want %s %v", caps, k, v)
		}
	}

	inst := ontMaintainCandidates(rep, "instance")
	if len(inst) != 4 || inst[0]["parent"] != "organization" || inst[0]["documents"] != float64(4) ||
		inst[0]["signal"] != "recurring_subject" || inst[1]["documents"] != float64(3) {
		t.Errorf("instances = %v, want four adds under organization, the subject of 4 documents first", inst)
	}
	fl := ontMaintainCandidates(rep, "fields")
	if len(fl) != 1 || fl[0]["class"] != "Invoice" || fl[0]["entry"] != ids["Invoice"] || fl[0]["change"] != "edit" {
		t.Fatalf("fields = %v, want one edit of Invoice", fl)
	}
	af, _ := fl[0]["add_fields"].([]any)
	if len(af) != 1 || af[0].(map[string]any)["name"] != "currency" || af[0].(map[string]any)["type"] != "text" {
		t.Errorf("add_fields = %v, want currency as text", af)
	}
	mg := ontMaintainCandidates(rep, "merge")
	if len(mg) != 1 {
		t.Fatalf("merges = %v, want one", mg)
	}
	pair := []string{fmt.Sprint(mg[0]["class"]), fmt.Sprint(mg[0]["merge_into"])}
	sort.Strings(pair)
	if strings.Join(pair, ",") != "Contract,Contracts" || mg[0]["change"] != "retire" || mg[0]["identity_collisions"] != float64(0) {
		t.Errorf("merges = %v, want Contract and Contracts merged, no collision", mg)
	}
	nf, _ := rep["not_filed"].([]any)
	if len(nf) != 1 || nf[0].(map[string]any)["reason"] != "collisions" {
		t.Errorf("not_filed = %v, want the Ticket pair held for its collision", nf)
	}
	rt := ontMaintainCandidates(rep, "retire")
	if len(rt) != 2 || rt[0]["signal"] != "unused" {
		t.Errorf("retirements = %v, want two unused entries", rt)
	}
	for _, c := range rt {
		if e := c["entry"]; e != ids["Archive"] && e != ids["Ledger"] && e != ids["oversees"] {
			t.Errorf("retire %v is not one of the unused entries", c)
		}
	}
	dropped, _ := rep["dropped"].(map[string]any)
	if dropped["cap"] != float64(2) || dropped["collisions"] != float64(1) || dropped["same_target"] != float64(0) {
		t.Errorf("dropped = %v, want cap 2 (a subject and an entry), collisions 1", dropped)
	}
	if b, _ := rep["backlog"].(map[string]any); b["open"] != float64(0) || rep["next_pass"] != "propose" {
		t.Errorf("backlog %v next_pass %v, want none open and propose", b, rep["next_pass"])
	}
	if strings.Contains(r.text, ontTitleMark) || strings.Contains(r.text, ontBodyMark) || strings.Contains(r.text, "EUR") {
		t.Error("the report carries a title, a body or a field value")
	}
}

// TestKBOntologist_MaintainReportSaysABacklogOfChangesStopsThePass: a maintain pass
// files change proposals, so 30 open retire proposals filed by kb/ontologist make the
// backlog that stops it; the same 30 filed by another agent do not.
func TestKBOntologist_MaintainReportSaysABacklogOfChangesStopsThePass(t *testing.T) {
	var md strings.Builder
	md.WriteString("# Tenant Ontology\n\n## Classes\n@section classes\n\n### Document\n\n")
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&md, "### Spare%02d\nA class to retire.\n\n", i)
	}
	for _, tc := range []struct {
		agent string
		open  float64
		next  string
	}{{"kb/ontologist", 30, "backlog"}, {"kb/someone-else", 0, "nothing"}} {
		t.Run(tc.agent, func(t *testing.T) {
			d, author, _, op := annRealDocumentOp(t)
			withRealOntology(t, d, author, md.String())
			f := &ontFixture{t: t, d: d, op: op}
			for i := 0; i < 30; i++ {
				// Ten per run: the runtime's own per-run cap.
				ctx := tools.WithRunID(tools.WithAgentName(ontRunCtx(ontShippedPolicy(t)), tc.agent), fmt.Sprintf("run-%d", i/10))
				ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.ToolModes = nil })
				realDoc(t, d, ctx, fmt.Sprintf(`{"op":"propose_entity","scope":"tenant","change":"retire","entry":"Spare%02d","signal":"unused"}`, i))
			}
			rep := runOntologist(t, f, ontShippedPolicy(t), `{"signals":"maintain"}`).report
			b, _ := rep["backlog"].(map[string]any)
			if rep["status"] != "complete" || b["open"] != tc.open || b["check"] != "complete" || rep["next_pass"] != tc.next {
				t.Errorf("report = %v, want backlog open %v and next_pass %s", rep, tc.open, tc.next)
			}
		})
	}
}

// TestKBOntologist_RefusesBootstrapWithMaintain: maintain with bootstrap is refused
// before any call; maintain with report or propose (P7.12) is not.
func TestKBOntologist_RefusesBootstrapWithMaintain(t *testing.T) {
	f := newOntFixture(t)
	in := `{"signals":"maintain","mode":"bootstrap"}`
	r := runOntologist(t, f, ontShippedPolicy(t), in)
	if r.report["status"] != "refused" || r.docCalls != 0 || r.modelCall != 0 ||
		!strings.Contains(fmt.Sprint(r.report["reason"]), "signals maintain does not take bootstrap mode") {
		t.Errorf("%s = %v (%d tool calls), want refused before any call", in, r.report, r.docCalls)
	}
	for _, mode := range []string{"report", "propose"} {
		r := runOntologist(t, f, ontShippedPolicy(t), `{"signals":"maintain","mode":"`+mode+`"}`)
		if r.report["status"] != "complete" || r.report["pass"] != "maintain" || r.report["mode"] != mode {
			t.Errorf("maintain %s = %v, want a complete maintain pass", mode, r.report)
		}
	}
}

// TestKBOntologist_BuildSignalsIsTheDefault: signals "build" answers exactly as no
// signals does: today's report.
func TestKBOntologist_BuildSignalsIsTheDefault(t *testing.T) {
	f := newOntFixture(t)
	plain := runOntologist(t, f, ontShippedPolicy(t), `{"mode":"report"}`).text
	build := runOntologist(t, f, ontShippedPolicy(t), `{"mode":"report","signals":"build"}`).text
	if plain != build {
		t.Errorf("signals build answered differently:\n%s\n%s", build, plain)
	}
}

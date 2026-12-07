package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// kb/ontologist with signals "maintain" in propose mode (RFC GQ P7.12): the shipped
// body against the real Document tool, with a fake kb/ontology-writer, on the P7.11
// maintain fixture (five recurring subjects, an undeclared field on Invoice, the
// Contract and Ticket class pairs, three unused entries).

const ontMaintainProposeInput = `{"signals":"maintain","mode":"propose"}`

// ontMaintainYes calls every subject a fixed entry and every class pair one kind.
func ontMaintainYes(_ int, a ontAsk) (string, string) {
	if a.kind == "instance" {
		return "completed", `{"verdict":"instance","meaning":"A fixed organisation."}`
	}
	return "completed", `{"verdict":"same","meaning":""}`
}

// runMaintainPropose runs a maintain propose pass with doc as its Document tool.
func runMaintainPropose(t *testing.T, doc tools.Tool, w tools.Tool) ontRun {
	t.Helper()
	return runOntologistThrough(t, doc, knowledgeBaseConfig(t).Agents["kb/ontologist"].Code, ontShippedPolicy(t),
		ontMaintainProposeInput, w, "run-ontologist")
}

type ontProposal struct {
	id     string
	title  string
	fields map[string]any
}

// mark is the proposal's entry_proposal or change_proposal mark.
func (p ontProposal) mark(name string) map[string]any {
	m, _ := p.fields[name].(map[string]any)
	return m
}

func (p ontProposal) filedByOntologist() bool {
	for _, n := range []string{"entry_proposal", "change_proposal"} {
		if fb, _ := p.mark(n)["filed_by"].(map[string]any); fb["agent"] == "kb/ontologist" {
			return true
		}
	}
	return false
}

// ontProposals reads every chunk of the ontology document with status.
func ontProposals(t *testing.T, f *ontFixture, status string) []ontProposal {
	t.Helper()
	o := realDoc(t, f.d, f.op, `{"op":"describe_ontology"}`)
	cs := realDoc(t, f.d, f.op, fmt.Sprintf(`{"op":"query_chunks","scope":"tenant","document_id":%q,"status":%q,"limit":1000}`,
		o["document_id"], status))["chunks"].([]any)
	var out []ontProposal
	for _, c := range cs {
		id := c.(map[string]any)["id"].(string)
		ch := realDoc(t, f.d, f.op, fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, id))
		fs, _ := ch["fields"].(map[string]any)
		out = append(out, ontProposal{id: id, title: fmt.Sprint(ch["title"]), fields: fs})
	}
	return out
}

// ontChanges is the open change proposals of op on target (a chunk id).
func ontChanges(ps []ontProposal, op, target string) []ontProposal {
	var out []ontProposal
	for _, p := range ps {
		if m := p.mark("change_proposal"); m != nil && m["op"] == op && m["target"] == target {
			out = append(out, p)
		}
	}
	return out
}

// ontNamed is the proposals titled name.
func ontNamed(ps []ontProposal, name string) []ontProposal {
	var out []ontProposal
	for _, p := range ps {
		if p.title == name {
			out = append(out, p)
		}
	}
	return out
}

// ontFileAndReject files a proposal as the operator and, when reject is set, rejects it.
func ontFileAndReject(t *testing.T, f *ontFixture, body string, reject bool) {
	t.Helper()
	id := realDoc(t, f.d, f.op, body)["chunk_id"].(string)
	if !reject {
		return
	}
	c := realDoc(t, f.d, f.op, fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, id))
	realDoc(t, f.d, f.op, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"status":"rejected","revision":%v}`, id, c["revision"]))
}

func ontMaintainCandidateFor(rep map[string]any, key, value string) map[string]any {
	cs, _ := rep["candidates"].([]any)
	for _, c := range cs {
		if m, _ := c.(map[string]any); m[key] == value {
			return m
		}
	}
	return nil
}

// ontMergePair names the Contract pair's retired class and its survivor, as the
// maintain report says.
func ontMergeCandidate(t *testing.T, rep map[string]any) map[string]any {
	t.Helper()
	mg := ontMaintainCandidates(rep, "merge")
	if len(mg) != 1 {
		t.Fatalf("merges = %v, want the Contract pair", mg)
	}
	return mg[0]
}

// TestKBOntologist_MaintainProposesTheKnownInstanceFieldMergeAndRetire: a maintain
// propose pass files four instance adds (the four subjects most pointed at, each asked
// twice and named by its title, @a its class, its title quoted as evidence), the
// Invoice field edit and two retirements with no model call, and the Contract merge
// (asked twice, quotes from the rows of both classes): eight proposals, filed by
// kb/ontologist. The report carries no title, body or meaning, and the lease is free.
func TestKBOntologist_MaintainProposesTheKnownInstanceFieldMergeAndRetire(t *testing.T) {
	f, ids := newOntMaintainFixture(t)
	w := &ontWriter{reply: ontMaintainYes}
	r := runMaintainPropose(t, f.d, w)
	rep := r.report
	if rep["status"] != "complete" || rep["pass"] != "maintain" || rep["mode"] != "propose" ||
		rep["filed"] != float64(8) || rep["model_calls"] != float64(10) || rep["next_pass"] != "review" {
		t.Fatalf("report = %v; want a complete maintain pass, 8 filed, 10 model calls", rep)
	}
	// The subject of four documents first, then three of the four subjects of three
	// documents (the order among those is the ids'): the fifth is past the cap.
	asked := w.asked()
	var filedSubjects []int
	for i := 0; i < 5; i++ {
		switch asked[ontMaintainSubjectTitle(i)] {
		case 2:
			filedSubjects = append(filedSubjects, i)
		case 0:
		default:
			t.Errorf("subject %d asked %d times, want 2 or (past the cap) 0", i, asked[ontMaintainSubjectTitle(i)])
		}
	}
	if len(filedSubjects) != 4 || filedSubjects[0] != 0 {
		t.Errorf("subjects asked about %v (%v), want four, the subject of four documents among them", filedSubjects, asked)
	}
	for _, a := range w.asks {
		if a.kind != "instance" && a.kind != "merge" {
			t.Errorf("the writer was asked a %q request", a.kind)
		}
	}
	mc := ontMergeCandidate(t, rep)
	if asked[fmt.Sprint(mc["class"])] != 2 {
		t.Errorf("the merge was asked %d times, want 2", asked[fmt.Sprint(mc["class"])])
	}
	var mergeAsk string
	for _, a := range w.asks {
		if a.kind == "merge" {
			mergeAsk = a.untrusted
		}
	}
	if !strings.Contains(mergeAsk, "SURVIVOR: "+fmt.Sprint(mc["merge_into"])) || strings.Count(mergeAsk, ontBodyMark) < 2 {
		t.Errorf("merge request = %q, want the survivor and quotes of rows of both classes", mergeAsk)
	}

	open := ontProposals(t, f, "proposed")
	for _, i := range filedSubjects {
		ps := ontNamed(open, ontMaintainSubjectTitle(i))
		if len(ps) != 1 {
			t.Fatalf("instance proposals for subject %d = %d, want 1", i, len(ps))
		}
		m := ps[0].mark("entry_proposal")
		dirs, _ := m["directives"].([]any)
		ev, _ := m["evidence"].([]any)
		if m["kind"] != "instance" || m["signal"] != "recurring_subject" || m["meaning"] != "A fixed organisation." ||
			!ps[0].filedByOntologist() || len(dirs) != 1 || fmt.Sprint(dirs[0]) != "map[name:a value:organization]" ||
			len(ev) == 0 || ev[0].(map[string]any)["quote"] != ontMaintainSubjectTitle(i) {
			t.Errorf("subject %d mark = %v, want an instance of organization filed by kb/ontologist, its title quoted", i, m)
		}
	}
	edits := ontChanges(open, "edit", ids["Invoice"])
	if len(edits) != 1 {
		t.Fatalf("Invoice edits = %d, want 1", len(edits))
	}
	em := edits[0].mark("change_proposal")
	if em["signal"] != "undeclared_field" || fmt.Sprint(em["add_fields"]) != "[map[name:currency type:text]]" || !edits[0].filedByOntologist() {
		t.Errorf("Invoice edit = %v, want add_fields currency (text), signal undeclared_field", em)
	}
	merges := ontChanges(open, "retire", fmt.Sprint(mc["entry"]))
	if len(merges) != 1 {
		t.Fatalf("merge proposals = %d, want 1", len(merges))
	}
	mm := merges[0].mark("change_proposal")
	pair := []string{fmt.Sprint(mm["target"]), fmt.Sprint(mm["merge_into"])}
	sort.Strings(pair)
	want := []string{ids["Contract"], ids["Contracts"]}
	sort.Strings(want)
	if mm["signal"] != "near_duplicate" || strings.Join(pair, ",") != strings.Join(want, ",") {
		t.Errorf("merge mark = %v, want Contract and Contracts, signal near_duplicate", mm)
	}
	if ev, _ := mm["evidence"].([]any); len(ev) < 2 {
		t.Errorf("merge evidence = %v, want quotes from the rows of both classes", mm["evidence"])
	}
	retired := 0
	for _, name := range []string{"Archive", "Ledger", "oversees"} {
		for _, p := range ontChanges(open, "retire", ids[name]) {
			if p.mark("change_proposal")["signal"] == "unused" && p.filedByOntologist() {
				retired++
			}
		}
	}
	if retired != 2 {
		t.Errorf("unused retirements filed = %d, want 2", retired)
	}
	for _, mark := range []string{ontTitleMark, ontBodyMark, "fixed organisation"} {
		if strings.Contains(r.text, mark) {
			t.Errorf("the report carries %q", mark)
		}
	}
	if l, _ := rep["lease"].(map[string]any); l["held"] != true || l["released"] != true || !ontLeaseFree(t, f) {
		t.Errorf("lease = %v, want held then released", rep["lease"])
	}
}

// TestKBOntologist_MaintainNothingRejectedIsProposedAgain: an instance, a merge (either
// way round), a field and a retirement an operator rejected, and a retirement already
// open, are never filed again nor asked about; the rest of the pass files.
func TestKBOntologist_MaintainNothingRejectedIsProposedAgain(t *testing.T) {
	f, ids := newOntMaintainFixture(t)
	ontFileAndReject(t, f, fmt.Sprintf(`{"op":"propose_entity","scope":"tenant","section":"instances","parent":"organization","name":%q,"signal":"recurring_subject"}`,
		ontMaintainSubjectTitle(0)), true)
	ontFileAndReject(t, f, fmt.Sprintf(`{"op":"propose_entity","scope":"tenant","change":"retire","entry":%q,"signal":"unused"}`, ids["Archive"]), true)
	ontFileAndReject(t, f, fmt.Sprintf(`{"op":"propose_entity","scope":"tenant","change":"retire","entry":%q,"merge_into":%q,"signal":"near_duplicate"}`,
		ids["Contract"], ids["Contracts"]), true)
	ontFileAndReject(t, f, fmt.Sprintf(`{"op":"propose_entity","scope":"tenant","change":"retire","entry":%q,"merge_into":%q,"signal":"near_duplicate"}`,
		ids["Contracts"], ids["Contract"]), true)
	ontFileAndReject(t, f, fmt.Sprintf(`{"op":"propose_entity","scope":"tenant","change":"edit","entry":%q,"add_fields":[{"name":"currency","type":"text"}],"signal":"undeclared_field"}`,
		ids["Invoice"]), true)
	ontFileAndReject(t, f, fmt.Sprintf(`{"op":"propose_entity","scope":"tenant","change":"retire","entry":%q,"signal":"unused"}`, ids["Ledger"]), false)

	w := &ontWriter{reply: ontMaintainYes}
	rep := runMaintainPropose(t, f.d, w).report
	if rep["status"] != "complete" {
		t.Fatalf("report = %v", rep)
	}
	asked := w.asked()
	if asked[ontMaintainSubjectTitle(0)] != 0 || asked["Contract"] != 0 || asked["Contracts"] != 0 {
		t.Errorf("asked %v; want neither the rejected subject nor the rejected merge asked about", asked)
	}
	others := 0
	for i := 1; i < 5; i++ {
		if asked[ontMaintainSubjectTitle(i)] == 2 {
			others++
		}
	}
	if others != 3 {
		t.Errorf("asked %v; want three other subjects asked about (the rejected one keeps its place)", asked)
	}
	inst := ontMaintainCandidates(rep, "instance")
	if len(inst) == 0 || inst[0]["outcome"] != "rejected" {
		t.Errorf("instances = %v, want the first (rejected earlier) not filed: rejected", inst)
	}
	d, _ := rep["dropped"].(map[string]any)
	if d["rejected"] != float64(3) || d["proposed"] != float64(1) {
		t.Errorf("dropped = %v, want 3 rejected (the merge, the field, Archive) and 1 proposed (Ledger)", d)
	}
	open := ontProposals(t, f, "proposed")
	if len(ontNamed(open, ontMaintainSubjectTitle(0))) != 0 {
		t.Error("the rejected instance is open again")
	}
	for _, name := range []string{"Archive", "Contract", "Contracts"} {
		if ps := ontChanges(open, "retire", ids[name]); len(ps) != 0 {
			t.Errorf("a rejected retire of %s is open again: %v", name, ps[0].fields)
		}
	}
	if ps := ontChanges(open, "edit", ids["Invoice"]); len(ps) != 0 {
		t.Errorf("the rejected Invoice edit is open again: %v", ps[0].fields)
	}
	if ps := ontChanges(open, "retire", ids["Ledger"]); len(ps) != 1 || ps[0].filedByOntologist() {
		t.Errorf("Ledger retires = %d, want only the operator's", len(ps))
	}
	if ps := ontChanges(open, "retire", ids["oversees"]); len(ps) != 1 || !ps[0].filedByOntologist() {
		t.Errorf("oversees retires = %d, want one filed by kb/ontologist", len(ps))
	}
}

// TestKBOntologist_MaintainMergeWithCollisionsIsNotFiled: the Ticket pair, whose rows
// share an identity value, is reported under not_filed, never asked about and never
// filed, while the Contract pair beside it is.
func TestKBOntologist_MaintainMergeWithCollisionsIsNotFiled(t *testing.T) {
	f, ids := newOntMaintainFixture(t)
	w := &ontWriter{reply: ontMaintainYes}
	rep := runMaintainPropose(t, f.d, w).report
	nf, _ := rep["not_filed"].([]any)
	if len(nf) != 1 || nf[0].(map[string]any)["reason"] != "collisions" {
		t.Fatalf("not_filed = %v, want the Ticket pair held for its collision", nf)
	}
	if asked := w.asked(); asked["Ticket"] != 0 || asked["Tickets"] != 0 {
		t.Errorf("the Ticket pair was asked about: %v", asked)
	}
	open := ontProposals(t, f, "proposed")
	for _, name := range []string{"Ticket", "Tickets"} {
		if ps := ontChanges(open, "retire", ids[name]); len(ps) != 0 {
			t.Errorf("a retire of %s was filed: %v", name, ps[0].fields)
		}
	}
	if mc := ontMergeCandidate(t, rep); mc["outcome"] != "filed" {
		t.Errorf("the Contract merge = %v, want filed", mc)
	}
}

// TestKBOntologist_MaintainRetireCallsNoModel: the field edit and the retirements are
// filed with no writer run, whether the writer says no to everything (one run per
// instance and merge, a first "no" ending it) or is down (the pass stops asking after
// three failures and still files them).
func TestKBOntologist_MaintainRetireCallsNoModel(t *testing.T) {
	no := func(_ int, a ontAsk) (string, string) {
		if a.kind == "instance" {
			return "completed", `{"verdict":"not_an_instance","meaning":""}`
		}
		return "completed", `{"verdict":"different","meaning":""}`
	}
	down := func(int, ontAsk) (string, string) { return "failed", "" }
	for _, tc := range []struct {
		name  string
		reply func(int, ontAsk) (string, string)
		asks  int
	}{{"writer says no", no, 5}, {"writer down", down, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			f, ids := newOntMaintainFixture(t)
			w := &ontWriter{reply: tc.reply}
			rep := runMaintainPropose(t, f.d, w).report
			if rep["filed"] != float64(3) || len(w.asks) != tc.asks {
				t.Fatalf("report = %v (%d asks); want 3 filed with %d writer runs", rep, len(w.asks), tc.asks)
			}
			for _, a := range w.asks {
				if a.kind != "instance" && a.kind != "merge" {
					t.Errorf("the writer was asked a %q request", a.kind)
				}
			}
			open := ontProposals(t, f, "proposed")
			retired := 0
			for _, name := range []string{"Archive", "Ledger", "oversees"} {
				retired += len(ontChanges(open, "retire", ids[name]))
			}
			if retired != 2 || len(ontChanges(open, "edit", ids["Invoice"])) != 1 {
				t.Errorf("retirements %d and Invoice edits %d, want 2 and 1", retired, len(ontChanges(open, "edit", ids["Invoice"])))
			}
			for _, c := range ontMaintainCandidates(rep, "retire") {
				if c["outcome"] != "filed" {
					t.Errorf("retire = %v, want filed", c)
				}
			}
			if tc.name == "writer says no" {
				if inst := ontMaintainCandidates(rep, "instance"); inst[0]["outcome"] != "not_an_instance" {
					t.Errorf("instance = %v, want not_an_instance", inst[0])
				}
				if mc := ontMergeCandidate(t, rep); mc["outcome"] != "different" {
					t.Errorf("merge = %v, want different", mc)
				}
			} else if rep["stopped"] != "provider_unavailable" {
				t.Errorf("stopped = %v, want provider_unavailable", rep["stopped"])
			}
		})
	}
}

// TestKBOntologist_MaintainRunsThatDisagreeFileNothing: a writer whose second run says
// no files no instance and no merge; the field edit and retirements still file.
func TestKBOntologist_MaintainRunsThatDisagreeFileNothing(t *testing.T) {
	f, _ := newOntMaintainFixture(t)
	w := &ontWriter{reply: func(n int, a ontAsk) (string, string) {
		if n%2 == 1 {
			return ontMaintainYes(n, a)
		}
		if a.kind == "instance" {
			return "completed", `{"verdict":"not_an_instance","meaning":""}`
		}
		return "completed", `{"verdict":"different","meaning":""}`
	}}
	rep := runMaintainPropose(t, f.d, w).report
	if rep["filed"] != float64(3) || len(w.asks) != 10 {
		t.Fatalf("report = %v (%d asks); want 3 filed (no instance, no merge) after 10 writer runs", rep, len(w.asks))
	}
	for _, c := range append(ontMaintainCandidates(rep, "instance"), ontMaintainCandidates(rep, "merge")...) {
		if c["outcome"] != "disagreed" {
			t.Errorf("candidate = %v, want disagreed", c)
		}
	}
	for _, p := range ontProposals(t, f, "proposed") {
		if p.mark("entry_proposal")["kind"] == "instance" || p.mark("change_proposal")["merge_into"] != nil {
			t.Errorf("filed %q although the runs disagreed", p.title)
		}
	}
}

// newOntMaintainTenFixture holds more of each maintain proposal than a pass files:
// five recurring subjects, three classes with an undeclared field, three class pairs
// to merge and three unused entries (fourteen in all against caps of 4, 2, 2 and 2).
func newOntMaintainTenFixture(t *testing.T) *ontFixture {
	t.Helper()
	var md strings.Builder
	md.WriteString("# Tenant Ontology\n\n## Classes\n@section classes\n\n### Document\n\n#### Guide\nA how-to guide.\n\n" +
		"### organization\nAn organisation.\n\n")
	for _, c := range []string{"Invoice", "Payment", "Refund"} {
		fmt.Fprintf(&md, "### %s\nA money record.\n- `total` number\n\n", c)
	}
	for _, c := range []string{"Contract", "Order", "Receipt"} {
		for _, n := range []string{c, c + "s"} {
			fmt.Fprintf(&md, "### %s\nA record.\n- `number` text @identity\n- `party` text\n\n", n)
		}
	}
	md.WriteString("### Archive\nUnused.\n\n### Ledger\nUnused.\n\n## Relations\n@section relations\n\n### oversees\nUnused.\n\n" +
		"## Instances\n@section instances\n\n### Head Office\n@a organization\n")
	d, author, _, op := annRealDocumentOp(t)
	withRealOntology(t, d, author, md.String())
	f := &ontFixture{t: t, d: d, op: op}
	for i := 0; i < 5; i++ {
		subj := realDoc(t, d, op, fmt.Sprintf(`{"op":"create_document","scope":"tenant","title":%q,"type":"organization","subject":%q,"natural_key":"organization:org-%d","path":"/facts/org-%d"}`,
			ontMaintainSubjectTitle(i), ontTitleMark+fmt.Sprintf(" org %d", i), i, i))
		for j := 0; j < 3; j++ {
			from := realDoc(t, d, op, fmt.Sprintf(`{"op":"create_document","scope":"tenant","title":%q,"type":"Guide"}`, ontTitleMark+" pointer"))
			f.edge(from["root_chunk_id"].(string), subj["root_chunk_id"].(string), "related", "asserted")
		}
	}
	a, b := f.doc("Guide"), f.doc("Guide")
	typed := func(docID, class, fields string) {
		realDoc(t, d, op, fmt.Sprintf(`{"op":"create_chunk","scope":"tenant","document_id":%q,"title":%q,"type":%q,"body":%q,"fields":%s}`,
			docID, ontTitleMark+" part", class, ontBodyMark, fields))
	}
	for k, c := range []string{"Invoice", "Payment", "Refund"} {
		for i := 0; i < 3; i++ {
			typed(a, c, fmt.Sprintf(`{"total":%d,"note%d":"x"}`, i, k))
			typed(b, c, fmt.Sprintf(`{"total":%d,"note%d":"y"}`, i, k))
		}
	}
	for _, c := range []string{"Contract", "Order", "Receipt"} {
		typed(a, c, fmt.Sprintf(`{"number":"%s-1","party":"x"}`, c))
		typed(a, c, fmt.Sprintf(`{"number":"%s-2","party":"x"}`, c))
		typed(b, c+"s", fmt.Sprintf(`{"number":"%s-9","party":"y"}`, c))
	}
	ids := ontEntryIDs(t, f)
	for _, name := range []string{"Archive", "Ledger", "oversees"} {
		f.backdate(ids[name])
	}
	return f
}

// TestKBOntologist_MaintainNoPassExceedsTenProposals: with fourteen maintain proposals
// to make, one pass files ten — four instances, two field edits, two merges, two
// retirements — and makes no eleventh propose_entity call.
func TestKBOntologist_MaintainNoPassExceedsTenProposals(t *testing.T) {
	f := newOntMaintainTenFixture(t)
	doc := &ontRecording{Tool: f.d}
	r := runMaintainPropose(t, doc, &ontWriter{reply: ontMaintainYes})
	rep := r.report
	s, _ := rep["signals"].(map[string]any)
	found := func(sig, key string) any { m, _ := s[sig].(map[string]any); return m[key] }
	if found("recurring_subjects", "listed") != float64(5) || found("undeclared_fields", "classes") != float64(3) ||
		found("near_duplicates", "classes") != float64(3) || found("unused_entries", "listed") != float64(3) {
		t.Fatalf("signals = %v, want 5 subjects, 3 field classes, 3 class pairs and 3 unused entries", s)
	}
	proposes := 0
	for _, op := range doc.writes {
		if op == "propose_entity" {
			proposes++
		}
	}
	if rep["filed"] != float64(10) || proposes != 10 {
		t.Errorf("filed %v with %d propose_entity calls, want 10 and 10", rep["filed"], proposes)
	}
	for kind, n := range map[string]int{"instance": 4, "fields": 2, "merge": 2, "retire": 2} {
		cs := ontMaintainCandidates(rep, kind)
		filed := 0
		for _, c := range cs {
			if c["outcome"] == "filed" {
				filed++
			}
		}
		if len(cs) != n || filed != n {
			t.Errorf("%s: %d candidates, %d filed; want %d of each", kind, len(cs), filed, n)
		}
	}
	mine := 0
	for _, p := range ontProposals(t, f, "proposed") {
		if p.filedByOntologist() {
			mine++
		}
	}
	if mine != 10 {
		t.Errorf("open kb/ontologist proposals = %d, want 10", mine)
	}
}

// ontInjecting wraps the Document tool and changes what ontology_signals answers.
type ontInjecting struct {
	tools.Tool
	edit func(map[string]any)
	fail string // an op answered with an error
}

func (c *ontInjecting) CallIsRead(input json.RawMessage) (string, bool, error) {
	return c.Tool.(tools.ModalTool).CallIsRead(input)
}

func (c *ontInjecting) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	op, _, _ := c.Tool.(tools.ModalTool).CallIsRead(raw)
	if c.fail != "" && op == c.fail {
		return tools.Result{IsError: true, Text: op + ": injected failure"}, nil
	}
	res, err := c.Tool.Execute(ctx, raw)
	if err != nil || res.IsError || op != "ontology_signals" || c.edit == nil {
		return res, err
	}
	var m map[string]any
	if json.Unmarshal([]byte(res.Text), &m) != nil {
		return res, nil
	}
	c.edit(m)
	return okResult(m)
}

// TestKBOntologist_MaintainNameOnlyOtherScopesUseIsNeverFiled: a subject the tenant
// scope does not hold (a user's own document) and a field no tenant-scope chunk
// carries would each show a user's own name to the whole tenant: the subject is
// private_only, never asked about or filed, and the field is left out of the Invoice
// edit, which files with currency alone.
func TestKBOntologist_MaintainNameOnlyOtherScopesUseIsNeverFiled(t *testing.T) {
	f, ids := newOntMaintainFixture(t)
	const private = "PRIVATE-SUBJECT-MARK"
	u := realDoc(t, f.d, f.op, fmt.Sprintf(`{"op":"create_document","scope":"user","title":%q,"type":"organization"}`, private))
	doc := &ontInjecting{Tool: f.d, edit: func(m map[string]any) {
		rs, _ := m["recurring_subjects"].(map[string]any)
		subs, _ := rs["subjects"].([]any)
		rs["subjects"] = append([]any{map[string]any{"document_id": u["document_id"], "root_chunk_id": u["root_chunk_id"],
			"class": "organization", "documents": 9, "statements": 9}}, subs...)
		uf, _ := m["undeclared_fields"].(map[string]any)
		cls, _ := uf["classes"].([]any)
		for _, c := range cls {
			cm := c.(map[string]any)
			if cm["class"] == "Invoice" {
				fs, _ := cm["fields"].([]any)
				cm["fields"] = append(fs, map[string]any{"name": "privatefield", "type": "text", "chunks": 0, "documents": 0})
			}
		}
	}}
	w := &ontWriter{reply: ontMaintainYes}
	r := runMaintainPropose(t, doc, w)
	c := ontMaintainCandidateFor(r.report, "document_id", fmt.Sprint(u["document_id"]))
	if c == nil || c["outcome"] != "private_only" {
		t.Fatalf("the user's subject = %v, want a candidate, private_only", c)
	}
	if w.asked()[private] != 0 {
		t.Error("the user's subject reached the writer")
	}
	open := ontProposals(t, f, "proposed")
	if len(ontNamed(open, private)) != 0 {
		t.Error("the user's subject was filed")
	}
	edits := ontChanges(open, "edit", ids["Invoice"])
	if len(edits) != 1 || fmt.Sprint(edits[0].mark("change_proposal")["add_fields"]) != "[map[name:currency type:text]]" {
		t.Errorf("Invoice edits = %v, want one adding currency alone", edits)
	}
	if fc := ontMaintainCandidates(r.report, "fields"); len(fc) != 1 || fc[0]["private_fields"] != float64(1) || fc[0]["outcome"] != "filed" {
		t.Errorf("fields = %v, want filed with one private field left out", fc)
	}
	if strings.Contains(r.text, private) {
		t.Error("the report carries the user's subject's title")
	}
}

// TestKBOntologist_MaintainLeaseIsReleasedOnEveryPath: after a maintain pass that
// files, one whose writer is down, one stopped by the backlog and one that fails on a
// read, the lease is free; a pass that finds it held stops before any other call.
func TestKBOntologist_MaintainLeaseIsReleasedOnEveryPath(t *testing.T) {
	released := func(t *testing.T, f *ontFixture, rep map[string]any) {
		t.Helper()
		if l, _ := rep["lease"].(map[string]any); l["held"] != true || l["released"] != true || !ontLeaseFree(t, f) {
			t.Errorf("lease = %v (report %v), want held then released", rep["lease"], rep)
		}
	}
	t.Run("filed", func(t *testing.T) {
		f, _ := newOntMaintainFixture(t)
		rep := runMaintainPropose(t, f.d, &ontWriter{reply: ontMaintainYes}).report
		if rep["filed"] != float64(8) {
			t.Errorf("filed = %v, want 8", rep["filed"])
		}
		released(t, f, rep)
	})
	t.Run("writer down", func(t *testing.T) {
		f, _ := newOntMaintainFixture(t)
		rep := runMaintainPropose(t, f.d, &ontWriter{reply: func(int, ontAsk) (string, string) { return "failed", "" }}).report
		if rep["stopped"] != "provider_unavailable" {
			t.Errorf("stopped = %v, want provider_unavailable", rep["stopped"])
		}
		released(t, f, rep)
	})
	t.Run("backlog", func(t *testing.T) {
		f, _ := newOntMaintainFixture(t)
		ontFileBacklog(t, f)
		w := &ontWriter{reply: ontMaintainYes}
		rep := runMaintainPropose(t, f.d, w).report
		if rep["next_pass"] != "backlog" || rep["filed"] != float64(0) || len(w.asks) != 0 {
			t.Errorf("report = %v (%d asks); want the backlog stop, nothing asked or filed", rep, len(w.asks))
		}
		released(t, f, rep)
	})
	t.Run("read fails", func(t *testing.T) {
		f, _ := newOntMaintainFixture(t)
		rep := runMaintainPropose(t, &ontInjecting{Tool: f.d, fail: "query_chunks"}, &ontWriter{reply: ontMaintainYes}).report
		if rep["status"] != "failed" || rep["filed"] != float64(0) {
			t.Errorf("report = %v; want failed with nothing filed", rep)
		}
		released(t, f, rep)
	})
	t.Run("held", func(t *testing.T) {
		f, _ := newOntMaintainFixture(t)
		if r := realDoc(t, f.d, f.op, `{"op":"lease","scope":"tenant","name":"ontologist"}`); r["acquired"] != true {
			t.Fatalf("operator lease = %v", r)
		}
		doc := &ontCounting{Tool: f.d}
		w := &ontWriter{reply: ontMaintainYes}
		r := runMaintainPropose(t, doc, w)
		if r.report["status"] != "busy" || len(w.asks) != 0 || doc.n.Load() != 1 {
			t.Errorf("report = %v (%d asks, %d tool calls); want busy after the one lease call", r.report, len(w.asks), doc.n.Load())
		}
	})
}

package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC GM P8.2 — the declared measures: the pass stage and the read.

// declaredOntologyMD declares a small press corpus and one measure per behaviour under
// test. Concepts: traits/honesty with candour and integrity under it, traits/competence.
const declaredOntologyMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n" +
	"### Document\n- `title` text\n\n" +
	"### Claim\n- `published` date\n- `confidence` number\n\n" +
	"### Outlet\n- `reliability` number\n\n" +
	"### Story\n\n" +
	"### Person\n\n" +
	"## Relations\n@section relations\n\n" +
	"### subject\n@qualifiers polarity\n\n" +
	"### published_by\n@domain Claim\n@range Outlet\n\n" +
	"### story\n@domain Claim\n@range Story\n\n" +
	"### concerns\n@domain Claim\n@range Person\n\n" +
	"## Schemes\n@section schemes\n\n" +
	"### traits\n\n#### honesty\n\n##### candour\n\n##### integrity\n\n#### competence\n\n" +
	"## Measures\n@section measures\n\n" +
	"### standing\n@taxonomy traits\n@members Claim\n@period day by published\n" +
	"@factor polarity = placement.polarity\n@factor confidence = member.confidence\n" +
	"@factor reliability = path published_by.reliability\n@acl analysts\n\n" +
	"### story-max\n@taxonomy traits\n@members Claim\n@period day by published\n@factor confidence = member.confidence\n@distinct_by story max\n@acl analysts\n\n" +
	"### story-mean\n@taxonomy traits\n@members Claim\n@period day by published\n@factor confidence = member.confidence\n@distinct_by story mean\n@acl analysts\n\n" +
	"### story-first\n@taxonomy traits\n@members Claim\n@period day by published\n@factor confidence = member.confidence\n@distinct_by story first\n@acl analysts\n\n" +
	"### weighted\n@taxonomy traits\n@members Claim\n@period day by published\n@factor confidence = member.confidence\n@factor w = 2\n@acl analysts\n\n" +
	"### scaled\n@taxonomy traits\n@members Claim\n@period day by published\n@factor confidence = member.confidence\n@decay 10d\n@scale -100 100 per 10\n@acl analysts\n\n" +
	"### clamped\n@taxonomy traits\n@members Claim\n@period day by published\n@factor confidence = member.confidence\n@factor w = 20\n@scale -1 1 per 10\n@acl analysts\n\n" +
	"### flat\n@taxonomy traits\n@members Claim\n@period day by published\n@factor confidence = member.confidence\n@rollup no\n@acl analysts\n\n" +
	"### per-person\n@taxonomy traits\n@members Claim\n@subject concerns Person\n@period day by published\n@factor confidence = member.confidence\n@acl analysts\n\n" +
	"### ghostly\n@taxonomy traits\n@members Claim\n@period day by published\n@factor confidence = member.confidence\n@acl ghosts\n\n" +
	"### rumours\n@taxonomy traits\n@members Rumour\n@period day by published\n@factor one = 1\n@acl analysts\n"

// declaredFixture is a corpus of claims under declaredOntologyMD, with the analysts
// group created and a reader in it.
type declaredFixture struct {
	changeFixture
	concepts map[string]string // tag → concept chunk id
	roots    map[string]string // document → root chunk
	n        int
}

func newDeclaredFixture(t *testing.T) *declaredFixture {
	t.Helper()
	d, base, _ := documentFixture(t)
	return newDeclaredFixtureOn(t, d, base)
}

// newDeclaredFixtureOn is the fixture over d (either SQL Memory tier).
func newDeclaredFixtureOn(t *testing.T, d *Document, base context.Context) *declaredFixture {
	t.Helper()
	rf := &retiredFixture{t: t, d: d, ctx: operatorCtx(installTenantOntology(t, d, base, declaredOntologyMD, memrank.OntologyConfirmedStatus))}
	f := &declaredFixture{changeFixture: changeFixture{retiredFixture: rf, agent: inRunCtx(base)}, concepts: map[string]string{}, roots: map[string]string{}}
	read := f.read()
	for tag, c := range schemeConcepts(read) {
		f.concepts[tag] = c.ChunkID
	}
	if f.concepts["traits/honesty/candour"] == "" || f.concepts["traits/competence"] == "" {
		t.Fatalf("concepts = %v (issues %v)", f.concepts, read.Issues)
	}
	addGroup(t, f.changeFixture, "analysts")
	return f
}

// doc makes a document of typ with fields on its root.
func (f *declaredFixture) doc(typ string, fields map[string]any) string {
	f.t.Helper()
	f.n++
	out := f.must(map[string]any{"op": "create_document", "scope": "tenant", "type": typ,
		"title": fmt.Sprintf("%s %d", typ, f.n), "path": fmt.Sprintf("/kb/d%d", f.n)})
	doc, root := out["document_id"].(string), out["root_chunk_id"].(string)
	f.roots[doc] = root
	if len(fields) > 0 {
		g := f.must(map[string]any{"op": "get_chunk", "scope": "tenant", "id": root})
		f.must(map[string]any{"op": "update_chunk", "scope": "tenant", "id": root, "fields": fields, "revision": g["revision"]})
	}
	return doc
}

// claim makes a Claim published at when with confidence conf, placed under each tag
// with polarity 1.
func (f *declaredFixture) claim(when string, conf float64, tags ...string) string {
	f.t.Helper()
	doc := f.doc("Claim", map[string]any{"published": when, "confidence": conf})
	for _, tag := range tags {
		f.place(doc, tag, 1)
	}
	return doc
}

func (f *declaredFixture) place(doc, tag string, polarity float64) {
	f.t.Helper()
	f.must(map[string]any{"op": "link_chunks", "scope": "tenant", "from_id": f.roots[doc], "to_id": f.concepts[tag],
		"kind": "subject", "attributes": map[string]any{"polarity": polarity}})
}

func (f *declaredFixture) link(from, to, kind string) {
	f.t.Helper()
	f.must(map[string]any{"op": "link_chunks", "scope": "tenant", "from_id": f.roots[from], "to_id": f.roots[to], "kind": kind})
}

func (f *declaredFixture) setField(doc, field string, v any) {
	f.t.Helper()
	g := f.must(map[string]any{"op": "get_chunk", "scope": "tenant", "id": f.roots[doc]})
	fields, _ := g["fields"].(map[string]any)
	if fields == nil {
		fields = map[string]any{}
	}
	fields[field] = v
	f.must(map[string]any{"op": "update_chunk", "scope": "tenant", "id": f.roots[doc], "fields": fields, "revision": g["revision"]})
}

// compute runs node_stats mode=compute as the operator and returns the declared part.
func (f *declaredFixture) compute() map[string]declaredMeasureStatus {
	f.t.Helper()
	ans := nodeStatsRun(f.t, f.d, f.ctx, computeAll)
	if ans.Declared == nil {
		f.t.Fatalf("node_stats answered without a declared part: %+v", ans)
	}
	out := map[string]declaredMeasureStatus{}
	for _, m := range ans.Declared.Measures {
		out[m.Name] = m
	}
	return out
}

// reader is a run whose subject is in groups.
func (f *declaredFixture) reader(groups ...string) context.Context {
	f.t.Helper()
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "tnt", ID: "reader", Groups: groups}, Now: time.Now()})
	if err != nil {
		f.t.Fatal(err)
	}
	return tools.WithRunPolicy(f.ctx, tools.RunPolicy{
		Memory: tools.MemoryPolicyValue{AllowedScopes: []string{"tenant"}},
		SqlMem: tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant"}},
		ACL:    eff,
	})
}

// read runs op=measure as ctx; it fails the test on a refusal.
func (f *declaredFixture) readMeasure(ctx context.Context, v map[string]any) declaredAnswer {
	f.t.Helper()
	v["op"] = "measure"
	b, _ := json.Marshal(v)
	_, res := docExec(f.t, f.d, ctx, string(b))
	if res.IsError {
		f.t.Fatalf("measure %v: %s", v, refusalText(res))
	}
	var out declaredAnswer
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		f.t.Fatalf("decode: %v\n%s", err, res.Text)
	}
	return out
}

// refused runs op=measure as ctx and wants a refusal naming want.
func (f *declaredFixture) refused(ctx context.Context, v map[string]any, want string) {
	f.t.Helper()
	v["op"] = "measure"
	b, _ := json.Marshal(v)
	_, res := docExec(f.t, f.d, ctx, string(b))
	if !res.IsError || !strings.Contains(refusalText(res), want) {
		f.t.Errorf("measure %v = %q (error %v), want a refusal naming %q", v, refusalText(res), res.IsError, want)
	}
}

// point is the only point of node (and subject) in the answer.
func (a declaredAnswer) point(t *testing.T, node, subject string) declaredPoint {
	t.Helper()
	for _, n := range a.Nodes {
		if n.NodeID == node && n.SubjectID == subject {
			if len(n.Points) != 1 {
				t.Fatalf("node %s subject %q has %d points: %+v", node, subject, len(n.Points), n.Points)
			}
			return n.Points[0]
		}
	}
	t.Fatalf("no series for node %s subject %q in %+v", node, subject, a.Nodes)
	return declaredPoint{}
}

func (a declaredAnswer) hasNode(node string) bool {
	for _, n := range a.Nodes {
		if n.NodeID == node && len(n.Points) > 0 {
			return true
		}
	}
	return false
}

// declaredRowCount counts the stored rows of a declared measure.
func (f *declaredFixture) declaredRowCount(measure string) int {
	f.t.Helper()
	key, _, err := f.d.ontologyTenantKey(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	res, err := f.d.query(f.ctx, key, `SELECT count(*) FROM measure_points WHERE measure = ?`, measure)
	if err != nil {
		f.t.Fatal(err)
	}
	return asInt(res.Rows[0][0])
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// decayedOf is a point's decayed sum; NaN when the read applied no decay, so a
// comparison fails instead of panicking.
func decayedOf(p declaredPoint) float64 {
	if p.DecayedSum == nil {
		return math.NaN()
	}
	return *p.DecayedSum
}

// TestMeasure_UnknownFactorPathIsAnIssueNotAZero (RFC GM plan P8.2, the confirmed
// syntax's choice 2): a member whose path factor reaches nothing contributes nothing
// and is listed under the point's issues with the factor's name; it is never counted
// as a zero, so the point's sum and member count are the other member's alone.
func TestMeasure_UnknownFactorPathIsAnIssueNotAZero(t *testing.T) {
	f := newDeclaredFixture(t)
	outlet := f.doc("Outlet", map[string]any{"reliability": 0.8})
	a := f.claim("2026-03-02", 0.5, "traits/honesty/candour")
	f.link(a, outlet, "published_by")
	b := f.claim("2026-03-02", 0.9, "traits/honesty/candour") // published by nothing
	f.compute()
	ans := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "standing", "node": "traits/honesty/candour"})
	p := ans.point(t, f.concepts["traits/honesty/candour"], "")
	if p.Members != 1 || !near(p.Sum, 1*0.5*0.8) {
		t.Errorf("point: members %d sum %v, want 1 member and sum 0.4 (the member without an outlet left out)", p.Members, p.Sum)
	}
	issues := strings.Join(p.Issues, "; ")
	if p.IssuesTotal != 1 || !strings.Contains(issues, "member "+b) || !strings.Contains(issues, "factor reliability") {
		t.Errorf("issues = %v (total %d), want member %s's reliability", p.Issues, p.IssuesTotal, b)
	}
}

// TestMeasure_DistinctByCombinesEachGroupAndBreaksTiesByLowestMemberID: max takes the
// largest value, mean the mean, first the earliest by the period field; a tie goes to
// the lowest member id; a member with no story is a group of its own; the groups are
// summed.
func TestMeasure_DistinctByCombinesEachGroupAndBreaksTiesByLowestMemberID(t *testing.T) {
	f := newDeclaredFixture(t)
	story := f.doc("Story", nil)
	c1 := f.claim("2026-03-02T10:00:00Z", 0.5, "traits/competence")
	c2 := f.claim("2026-03-02T08:00:00Z", 0.9, "traits/competence")
	c3 := f.claim("2026-03-02T08:00:00Z", 0.9, "traits/competence")
	for _, c := range []string{c1, c2, c3} {
		f.link(c, story, "story")
	}
	f.claim("2026-03-02T12:00:00Z", 0.25, "traits/competence") // no story: its own group
	f.compute()
	tie := c2 // c2 and c3 tie on value and on date: the lower id wins
	if c3 < c2 {
		tie = c3
	}
	node := f.concepts["traits/competence"]
	for _, tc := range []struct {
		measure string
		sum     float64
		winner  string
	}{
		{"story-max", 0.9 + 0.25, tie},
		{"story-mean", (0.5+0.9+0.9)/3 + 0.25, ""},
		{"story-first", 0.9 + 0.25, tie},
	} {
		ans := f.readMeasure(f.reader("analysts"), map[string]any{"measure": tc.measure, "node": node, "explain": true})
		p := ans.point(t, node, "")
		if !near(p.Sum, tc.sum) || p.Groups != 2 || p.Members != 4 {
			t.Errorf("%s: sum %v groups %d members %d, want sum %v, 2 groups, 4 members", tc.measure, p.Sum, p.Groups, p.Members, tc.sum)
		}
		if tc.winner == "" {
			continue
		}
		for _, term := range ans.Explain.Terms {
			grouped := term.Member == c1 || term.Member == c2 || term.Member == c3
			if grouped && (term.Contribution != 0) != (term.Member == tc.winner) {
				t.Errorf("%s: %s contributes %v; the group's winner should be %s alone", tc.measure, term.Member, term.Contribution, tc.winner)
			}
		}
	}
}

// TestMeasure_RollupCountsAMemberUnderTwoNarrowerNodesOnce: with @rollup a member placed
// under candour and integrity counts once in honesty; without it, honesty holds no point.
func TestMeasure_RollupCountsAMemberUnderTwoNarrowerNodesOnce(t *testing.T) {
	f := newDeclaredFixture(t)
	f.claim("2026-03-02", 0.5, "traits/honesty/candour", "traits/honesty/integrity")
	f.compute()
	honesty := f.concepts["traits/honesty"]
	p := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "weighted", "node": honesty}).point(t, honesty, "")
	if p.Members != 1 || !near(p.Sum, 0.5*2) {
		t.Errorf("rolled up: members %d sum %v, want the member once (1, 1.0)", p.Members, p.Sum)
	}
	if ans := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "flat", "node": honesty}); ans.hasNode(honesty) {
		t.Errorf("@rollup no: honesty holds a point: %+v", ans.Nodes)
	}
}

// TestMeasure_DecayIsAppliedAtReadAndNeverStored: the stored sums are each period's own;
// a read decays the earlier periods by the half-life and scales; changing @decay
// appends no row and changes what is read. as_of takes the decay at that moment.
func TestMeasure_DecayIsAppliedAtReadAndNeverStored(t *testing.T) {
	f := newDeclaredFixture(t)
	f.claim("2026-03-01", 1, "traits/competence")
	f.claim("2026-03-11", 1, "traits/competence")
	f.compute()
	node := f.concepts["traits/competence"]
	ans := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "scaled", "node": node})
	pts := ans.Nodes[0].Points
	if len(pts) != 2 || pts[0].Sum != 1 || pts[1].Sum != 1 {
		t.Fatalf("stored sums = %+v, want 1 and 1", pts)
	}
	// Day 1 ends ten days before day 11 ends: one half-life.
	if !near(decayedOf(pts[1]), 1.5) || !near(pts[1].Value, 15) || !near(pts[0].Value, 10) {
		t.Errorf("decayed %v value %v (day 1 value %v), want 1.5 → 15 and 10", decayedOf(pts[1]), pts[1].Value, pts[0].Value)
	}
	asOf := time.Date(2026, 3, 22, 0, 0, 0, 0, time.UTC).UnixNano() // ten days after day 11 ends
	at := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "scaled", "node": node, "as_of": asOf}).Nodes[0].Points
	if !near(decayedOf(at[1]), 0.75) {
		t.Errorf("as_of a half-life later: decayed %v, want 0.75", decayedOf(at[1]))
	}
	rows := f.declaredRowCount("scaled")
	id := f.chunk("scaled")
	if text := f.update(f.ctx, id, map[string]any{"body": strings.Replace(f.body(id), "@decay 10d", "@decay 5d", 1)}); text != "" {
		t.Fatalf("edit @decay: %s", text)
	}
	if st := f.compute()["scaled"]; st.Written != 0 || f.declaredRowCount("scaled") != rows {
		t.Errorf("changing @decay wrote %d rows (%d stored, %d before)", st.Written, f.declaredRowCount("scaled"), rows)
	}
	re := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "scaled", "node": node}).Nodes[0].Points
	if !near(decayedOf(re[1]), 1.25) {
		t.Errorf("after @decay 5d: decayed %v, want 1.25", decayedOf(re[1]))
	}
}

// TestMeasure_ScaleClampsToItsBounds: clamp(sum/per, -1, 1) mapped onto [lo, hi].
func TestMeasure_ScaleClampsToItsBounds(t *testing.T) {
	f := newDeclaredFixture(t)
	f.claim("2026-03-01", 1, "traits/competence")  // 20/10 → clamped to hi
	f.claim("2026-03-02", -1, "traits/competence") // -20/10 → clamped to lo
	f.claim("2026-03-03", 0.25, "traits/competence")
	f.compute()
	node := f.concepts["traits/competence"]
	pts := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "clamped", "node": node}).Nodes[0].Points
	if len(pts) != 3 || pts[0].Value != 1 || pts[1].Value != -1 || !near(pts[2].Value, 0.5) {
		t.Errorf("values = %+v, want 1, -1 and 0.5", pts)
	}
}

// TestMeasure_PointKeepsItsContentVersionAfterReweighting: a re-weighting appends new
// rows under the new content version; the old rows keep the old one, and shown_at
// before the re-weighting reads them as they were stored (RFC GM 6A.5, the P8 gate).
func TestMeasure_PointKeepsItsContentVersionAfterReweighting(t *testing.T) {
	f := newDeclaredFixture(t)
	f.claim("2026-03-02", 0.5, "traits/competence")
	f.compute()
	node := f.concepts["traits/competence"]
	before := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "weighted", "node": node}).point(t, node, "")
	if before.ContentVersion == "" || !near(before.Sum, 1) {
		t.Fatalf("first point: %+v", before)
	}
	id := f.chunk("weighted")
	if text := f.update(f.ctx, id, map[string]any{"body": strings.Replace(f.body(id), "@factor w = 2", "@factor w = 3", 1)}); text != "" {
		t.Fatalf("re-weight: %s", text)
	}
	if st := f.compute()["weighted"]; st.Stale != 1 || st.Written != 1 {
		t.Errorf("re-weighting: stale %d written %d, want the one point", st.Stale, st.Written)
	}
	after := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "weighted", "node": node}).point(t, node, "")
	if !near(after.Sum, 1.5) || after.ContentVersion == before.ContentVersion {
		t.Errorf("after: sum %v version %s (before %s), want 1.5 under a new version", after.Sum, after.ContentVersion, before.ContentVersion)
	}
	old := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "weighted", "node": node, "shown_at": before.ComputedAt}).point(t, node, "")
	if !near(old.Sum, 1) || old.ContentVersion != before.ContentVersion {
		t.Errorf("shown_at before the re-weighting: sum %v version %s, want 1 under %s", old.Sum, old.ContentVersion, before.ContentVersion)
	}
}

// TestMeasure_RecomputeIsIdenticalAndAChangedNumberMarksOnlyItsPeriods (the P8 gate): a
// second pass writes nothing; changing one outlet's reliability marks stale exactly
// the points its claims contributed to.
func TestMeasure_RecomputeIsIdenticalAndAChangedNumberMarksOnlyItsPeriods(t *testing.T) {
	f := newDeclaredFixture(t)
	o1 := f.doc("Outlet", map[string]any{"reliability": 0.8})
	o2 := f.doc("Outlet", map[string]any{"reliability": 0.6})
	a := f.claim("2026-03-01", 1, "traits/competence")
	b := f.claim("2026-03-02", 1, "traits/competence")
	f.link(a, o1, "published_by")
	f.link(b, o2, "published_by")
	f.compute()
	if st := f.compute()["standing"]; st.Written != 0 || st.Fresh != 2 {
		t.Fatalf("second pass: %+v, want nothing written and 2 fresh", st)
	}
	// The built-in stage never reads a declared row: it finds nothing of theirs stale.
	if s := nodeStatsRun(t, f.d, f.ctx, computeAll).Series; s.Stale != 0 || s.Missing != 0 {
		t.Errorf("built-in series after two passes: %+v", s)
	}
	f.setField(o1, "reliability", 0.4)
	if st := f.compute()["standing"]; st.Stale != 1 || st.Written != 1 || st.Fresh != 1 {
		t.Errorf("after o1 changed: %+v, want only day 1 stale", st)
	}
}

// TestMeasure_ExplainSumsToTheValue: the listed contributions plus rest are the sum; a
// term's member title is shown only to a reader who may read the member; the
// sensitivity names every factor.
func TestMeasure_ExplainSumsToTheValue(t *testing.T) {
	f := newDeclaredFixture(t)
	outlet := f.doc("Outlet", map[string]any{"reliability": 0.5})
	var claims []string
	for _, c := range []float64{0.2, 0.3, 0.7} {
		doc := f.claim("2026-03-02", c, "traits/competence")
		f.link(doc, outlet, "published_by")
		claims = append(claims, doc)
	}
	f.compute()
	node := f.concepts["traits/competence"]
	hidden := claims[0]
	ctx := tools.UpdateRunPolicy(f.reader("analysts"), func(rp *tools.RunPolicy) {
		rp.ACL = withGroups(aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"document:tenant:/kb/d2"}}), "analysts")
	})
	ex := f.readMeasure(ctx, map[string]any{"measure": "standing", "node": node, "explain": true}).Explain
	if ex == nil || len(ex.Terms) != 3 {
		t.Fatalf("explain = %+v", ex)
	}
	total := ex.Rest
	for _, term := range ex.Terms {
		total += term.Contribution
		if (term.Title == "") != (term.Member == hidden || strings.HasPrefix(term.Member, "withheld-")) {
			t.Errorf("term %s title %q: only the unreadable member's title is withheld", term.Member, term.Title)
		}
	}
	if !near(total, ex.Sum) || !near(ex.Sum, (0.2+0.3+0.7)*0.5) || ex.Rest != 0 {
		t.Errorf("terms + rest = %v, sum %v, rest %v", total, ex.Sum, ex.Rest)
	}
	if len(ex.Sensitivity) != 3 || ex.Sensitivity[2].Factor != "reliability" || !near(ex.Sensitivity[2].WithoutSum, 1.2) {
		t.Errorf("sensitivity = %+v, want polarity, confidence, reliability (without it: 1.2)", ex.Sensitivity)
	}
}

// withGroups is eff with its subject in groups.
func withGroups(eff *authz.Effective, groups ...string) *authz.Effective {
	eff.Subject.ID, eff.Subject.Groups = "reader", groups
	return eff
}

// TestMeasure_ReaderOutsideTheGroupIsRefused (RFC GM 6A.9, the P8 gate): a reader not in
// the measure's @acl group gets nothing, and neither does an operator acting for no
// subject; per subject, a member of the group reads the subject's series.
func TestMeasure_ReaderOutsideTheGroupIsRefused(t *testing.T) {
	f := newDeclaredFixture(t)
	person := f.doc("Person", nil)
	c := f.claim("2026-03-02", 0.5, "traits/competence")
	f.link(c, person, "concerns")
	f.compute()
	node := f.concepts["traits/competence"]
	f.refused(f.reader("others"), map[string]any{"measure": "standing", "node": node}, `"standing" is not a built-in series, nor a declared measure you may read`)
	f.refused(f.ctx, map[string]any{"measure": "standing"}, `"standing" is not a built-in series, nor a declared measure you may read`)
	p := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "per-person", "node": node, "subject": f.roots[person]}).point(t, node, f.roots[person])
	if p.Members != 1 || !near(p.Sum, 0.5) {
		t.Errorf("per subject: %+v", p)
	}
}

// TestMeasure_RetiredOrOutOfForceMeasureIsNotComputed: a retired measure computes no new
// point and its stored points stay readable to its group; a measure out of force is
// never computed.
func TestMeasure_RetiredOrOutOfForceMeasureIsNotComputed(t *testing.T) {
	f := newDeclaredFixture(t)
	f.claim("2026-03-02", 0.5, "traits/competence")
	st := f.compute()
	if r := st["rumours"]; r.Computed || !strings.Contains(r.Reason, "out of force") || f.declaredRowCount("rumours") != 0 {
		t.Errorf("rumours (out of force): %+v, %d rows", r, f.declaredRowCount("rumours"))
	}
	rows := f.declaredRowCount("weighted")
	if text := f.setStatus(f.ctx, f.chunk("weighted"), "retired"); text != "" {
		t.Fatalf("retire: %s", text)
	}
	f.claim("2026-03-03", 0.5, "traits/competence")
	if w := f.compute()["weighted"]; w.Computed || !strings.Contains(w.Reason, "retired") || f.declaredRowCount("weighted") != rows {
		t.Errorf("retired weighted: %+v, %d rows (%d before)", w, f.declaredRowCount("weighted"), rows)
	}
	node := f.concepts["traits/competence"]
	ans := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "weighted", "node": node})
	if ans.EntryStatus != "retired" || len(ans.Nodes) != 1 || len(ans.Nodes[0].Points) != 1 {
		t.Errorf("a retired measure's stored points: %+v", ans)
	}
}

// TestMeasure_MissingGroupRefuses: a measure whose @acl group the tenant lacks is not
// computed, and nobody reads it, not even a reader whose set claims the group.
func TestMeasure_MissingGroupRefuses(t *testing.T) {
	f := newDeclaredFixture(t)
	f.claim("2026-03-02", 0.5, "traits/competence")
	if g := f.compute()["ghostly"]; g.Computed || !strings.Contains(g.Reason, "not a group of this tenant") || f.declaredRowCount("ghostly") != 0 {
		t.Errorf("ghostly: %+v, %d rows", g, f.declaredRowCount("ghostly"))
	}
	f.refused(f.reader("ghosts"), map[string]any{"measure": "ghostly"}, `"ghostly" is not a built-in series, nor a declared measure you may read`)
}

// measureRefusal runs op=measure as ctx and returns the refusal, failing on an answer.
func (f *declaredFixture) measureRefusal(ctx context.Context, v map[string]any) tools.Result {
	f.t.Helper()
	v["op"] = "measure"
	b, _ := json.Marshal(v)
	_, res := docExec(f.t, f.d, ctx, string(b))
	if !res.IsError {
		f.t.Fatalf("measure %v answered: %s", v, res.Text)
	}
	return res
}

// TestMeasure_UnknownAndForbiddenMeasuresRefuseAlike (security review of P8.2): a
// caller outside a measure's group, or asking for a measure whose group is missing, gets
// the refusal an unknown name gets — it learns neither that the measure exists nor its
// group's name. A caller the ontology document is hidden from is refused by that rule
// first, before any measure name is looked up.
func TestMeasure_UnknownAndForbiddenMeasuresRefuseAlike(t *testing.T) {
	f := newDeclaredFixture(t)
	text := func(r tools.Result, name string) string {
		return strings.ReplaceAll(refusalText(r), strconv.Quote(name), `"NAME"`)
	}
	unknown := f.measureRefusal(f.reader("others"), map[string]any{"measure": "nosuch"})
	for name, ctx := range map[string]context.Context{"standing": f.reader("others"), "ghostly": f.reader("ghosts")} {
		r := f.measureRefusal(ctx, map[string]any{"measure": name})
		if text(r, name) != text(unknown, "nosuch") || r.Error.Category != unknown.Error.Category {
			t.Errorf("%s refused as %q, an unknown name as %q", name, refusalText(r), refusalText(unknown))
		}
		if strings.Contains(refusalText(r), "analysts") || strings.Contains(refusalText(r), "ghosts") {
			t.Errorf("%s: the refusal names the group: %s", name, refusalText(r))
		}
	}
	hidden := tools.UpdateRunPolicy(f.reader("analysts"), func(rp *tools.RunPolicy) {
		rp.ACL = withGroups(aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"read"},
			Resources: []string{"document:tenant:" + memrank.OntologyPath}}), "analysts")
	})
	refusedByACL(t, "an unknown measure with the ontology hidden", f.measureRefusal(hidden, map[string]any{"measure": "nosuch"}))
}

// TestMeasure_ExplainWithholdsUnreadableMembers (security review of P8.2, RFC GM 6A.9):
// a term whose member the reader may not read carries its contribution only, under an
// opaque index — no member id, group, factors, value or title — and the member's id is
// withheld from the explain and point issues too.
func TestMeasure_ExplainWithholdsUnreadableMembers(t *testing.T) {
	f := newDeclaredFixture(t)
	outlet := f.doc("Outlet", map[string]any{"reliability": 0.5})  // /kb/d1
	shown := f.claim("2026-03-02", 0.2, "traits/competence")       // /kb/d2
	hiddenTerm := f.claim("2026-03-02", 0.4, "traits/competence")  // /kb/d3
	hiddenIssue := f.claim("2026-03-02", 0.6, "traits/competence") // /kb/d4: no outlet
	f.link(shown, outlet, "published_by")
	f.link(hiddenTerm, outlet, "published_by")
	f.compute()
	ctx := tools.UpdateRunPolicy(f.reader("analysts"), func(rp *tools.RunPolicy) {
		rp.ACL = withGroups(aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"read"},
			Resources: []string{"document:tenant:/kb/d3", "document:tenant:/kb/d4"}}), "analysts")
	})
	node := f.concepts["traits/competence"]
	body, _ := json.Marshal(map[string]any{"op": "measure", "measure": "standing", "node": node, "explain": true})
	_, res := docExec(t, f.d, ctx, string(body))
	if res.IsError {
		t.Fatalf("explain: %s", refusalText(res))
	}
	raw := []byte(res.Text)
	var ans declaredAnswer
	if err := json.Unmarshal(raw, &ans); err != nil || ans.Explain == nil {
		t.Fatalf("decode: %v %s", err, raw)
	}
	for _, id := range []string{hiddenTerm, hiddenIssue} {
		if strings.Contains(string(raw), id) {
			t.Errorf("the answer names unreadable member %s: %s", id, raw)
		}
	}
	if !strings.Contains(string(raw), shown) {
		t.Errorf("the readable member is missing: %s", raw)
	}
	// Read the terms as JSON: what matters is which keys reach the caller.
	var wire struct {
		Explain struct {
			Terms []map[string]any `json:"terms"`
		} `json:"explain"`
	}
	_ = json.Unmarshal(raw, &wire)
	var withheld, issues int
	for _, term := range wire.Explain.Terms {
		if term["member_id"] == shown {
			if term["title"] == nil || term["factors"] == nil || term["value"] == nil {
				t.Errorf("readable term lost its content: %v", term)
			}
			continue
		}
		withheld++
		id, _ := term["member_id"].(string)
		_, hasContribution := term["contribution"]
		if !strings.HasPrefix(id, "withheld-") || len(term) != 2 || !hasContribution {
			t.Errorf("withheld term carries more than an opaque id and its contribution: %v", term)
		}
	}
	for _, iss := range ans.Explain.Issues {
		if strings.Contains(iss, "withheld-") {
			issues++
		}
	}
	if withheld != 1 || issues != 1 {
		t.Errorf("withheld terms %d, withheld issues %d; want 1 and 1: %s", withheld, issues, raw)
	}
}

// TestMeasure_StoresExplainsAndReadsAsStoredOnBothTiers: the pass's rows and terms, the
// latest-row and shown_at reads and explain agree on SQLite and Postgres; a late
// member appends a row and overwrites none.
func TestMeasure_StoresExplainsAndReadsAsStoredOnBothTiers(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		f := newDeclaredFixtureOn(t, d, base)
		story := f.doc("Story", nil)
		for _, c := range []float64{0.2, 0.6} {
			f.link(f.claim("2026-03-02", c, "traits/competence"), story, "story")
		}
		f.compute()
		node := f.concepts["traits/competence"]
		first := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "story-mean", "node": node, "explain": true})
		p := first.point(t, node, "")
		if !near(p.Sum, 0.4) || p.Groups != 1 || first.Explain == nil || len(first.Explain.Terms) != 2 {
			t.Fatalf("first read: %+v explain %+v", p, first.Explain)
		}
		f.claim("2026-03-02", 1, "traits/competence") // a late member: its own group
		if st := f.compute()["story-mean"]; st.Stale != 1 || st.Written != 1 {
			t.Errorf("late member: %+v", st)
		}
		now := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "story-mean", "node": node}).point(t, node, "")
		then := f.readMeasure(f.reader("analysts"), map[string]any{"measure": "story-mean", "node": node, "shown_at": p.ComputedAt}).point(t, node, "")
		if !near(now.Sum, 1.4) || !near(then.Sum, 0.4) || f.declaredRowCount("story-mean") != 2 {
			t.Errorf("latest sum %v, shown_at sum %v, %d rows; want 1.4, 0.4 and 2 rows", now.Sum, then.Sum, f.declaredRowCount("story-mean"))
		}
	})
}

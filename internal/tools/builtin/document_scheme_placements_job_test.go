package builtin

// RFC HU P6 PR4 — the placements job a generated scheme drawn from a draft starts on
// accept. The fixture is op=cluster's form corpus clustered in the plain (raw) lens
// into two clusters of four (document_cluster_edit_test.go), and a scheme proposal
// drawing its two level-2 concepts, East and West, from them under one top concept with
// no cluster, so the default thresholds (level 2: 0.03) apply.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/projection"
)

// placementsFixture is the plain draft with a scheme proposal drawn from it.
type placementsFixture struct {
	d      *Document
	k      *lensStatsCorpus
	op     context.Context
	cl     []string // the draft's clusters, East's and West's
	scheme string   // the proposal's chunk id
	// held is the worker an accept started while the fixture holds workers back.
	held []func()
}

// newPlacementsFixture clusters the form corpus into the plain draft and files the
// scheme proposal. Workers run inline unless hold is set.
func newPlacementsFixture(t *testing.T, hold bool) *placementsFixture {
	t.Helper()
	d, k := newClusterCorpus(t, false)
	return newPlacementsFixtureOn(t, d, k, hold)
}

func newPlacementsFixtureOn(t *testing.T, d *Document, k *lensStatsCorpus, hold bool) *placementsFixture {
	t.Helper()
	rep := clusterCall(t, d, k.f.operator, `"lens":"plain","name":"plain"`)
	if rep.Draft == nil || len(rep.Clusters) != 2 {
		t.Fatalf("draft %+v with %d clusters; want two", rep.Draft, len(rep.Clusters))
	}
	f := &placementsFixture{d: d, k: k, op: k.f.operator, cl: []string{rep.Clusters[0].ChunkID, rep.Clusters[1].ChunkID}}
	d.runBackground = func(_ context.Context, _ string, fn func()) {
		if hold {
			f.held = append(f.held, fn)
			return
		}
		fn()
	}
	concepts := []map[string]any{{"name": "Subjects", "children": []map[string]any{
		{"name": "East", "cluster": f.cl[0]}, {"name": "West", "cluster": f.cl[1]}}}}
	out, r := docExec(t, d, f.op, draftLinkedProposal("plain", clusterEditDraft, nil, concepts))
	if r.IsError {
		t.Fatalf("propose: %s", refusalText(r))
	}
	f.scheme = out["chunk_id"].(string)
	return f
}

// accept accepts the scheme with margins and answers the job's id.
func (f *placementsFixture) accept(t *testing.T, margins map[string]float64) string {
	t.Helper()
	handled, rep, err := f.d.AcceptSchemeProposal(f.op, "tenant", f.scheme, margins)
	if !handled || err != nil {
		t.Fatalf("accept = %v, %v", handled, err)
	}
	if rep.Job == "" {
		t.Fatalf("the accept of a draft-linked scheme reported no job: %+v", rep)
	}
	return rep.Job
}

// runHeld runs the workers the accepts held back.
func (f *placementsFixture) runHeld() {
	held := f.held
	f.held = nil
	for _, fn := range held {
		fn()
	}
}

// concept is the accepted concept's chunk id by name.
func (f *placementsFixture) concept(t *testing.T, name string) string {
	t.Helper()
	s := schemeNamed(readOntologyNow(t, f.d, f.op), "Stances")
	if s == nil {
		t.Fatal("the scheme is not in force")
	}
	for _, c := range s.Concepts {
		if c.Name == name {
			return c.ChunkID
		}
	}
	t.Fatalf("no concept %s in %+v", name, s.Concepts)
	return ""
}

// job is the tenant's ontology job as the status reads it, which must be id.
func (f *placementsFixture) job(t *testing.T, id string) map[string]int {
	t.Helper()
	st, err := f.d.OntologyJob(f.op)
	if err != nil || st == nil || st.ID != id || st.Kind != ontologyJobKindPlacements {
		t.Fatalf("job status = %+v, %v; want placements job %s", st, err, id)
	}
	return st.Done
}

func (f *placementsFixture) jobState(t *testing.T) (state, why string) {
	t.Helper()
	st, err := f.d.OntologyJob(f.op)
	if err != nil || st == nil {
		t.Fatalf("job status = %+v, %v", st, err)
	}
	return st.State, st.Error
}

// members is each draft cluster's members, from the side table.
func (f *placementsFixture) members(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for id, r := range draftRowsOf(t, f.d, f.op) {
		out[id] = ids(r.members)
	}
	return out
}

// filedPlacement is a subject statement the job filed.
type filedPlacement struct {
	to, status string
	confidence float64
	margin     float64
}

// filed is the rule:cluster statements by the document whose root they leave.
func (f *placementsFixture) filed(t *testing.T) map[string]filedPlacement {
	t.Helper()
	key := mustTenantKey(t, f.d, f.op)
	res, err := f.d.query(f.op, key, `SELECT c.document_id, e.to_id, e.status, e.confidence, e.attributes FROM chunk_edges e
		JOIN chunks c ON c.id = e.from_id WHERE e.method = ? AND e.kind = 'subject'`, clusterPlacementsMethod)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]filedPlacement{}
	for _, r := range res.Rows {
		doc := asStr(r[0])
		if _, dup := out[doc]; dup {
			t.Errorf("document %s has two rule:cluster placements", doc)
		}
		var attrs struct {
			Margin float64 `json:"margin"`
		}
		_ = json.Unmarshal([]byte(asStr(r[4])), &attrs)
		out[doc] = filedPlacement{to: asStr(r[1]), status: asStr(r[2]), confidence: asF64(r[3]), margin: attrs.Margin}
	}
	return out
}

// cosine is the cosine of a float32 vector with a float64 one.
func cosine(a []float32, b []float64) float64 {
	var ab, aa, bb float64
	for i := range a {
		x, y := float64(a[i]), b[i]
		ab, aa, bb = ab+x*y, aa+x*x, bb+y*y
	}
	return ab / math.Sqrt(aa*bb)
}

// TestAcceptSchemeProposal_DraftLinkedSchemeStartsThePlacementsJob: accepting a
// generated scheme drawn from a draft answers the job's id at once, and the job files
// one rule:cluster proposal per draft member under its own cluster's concept.
func TestAcceptSchemeProposal_DraftLinkedSchemeStartsThePlacementsJob(t *testing.T) {
	f := newPlacementsFixture(t, true)
	id := f.accept(t, nil)
	if len(f.held) != 1 {
		t.Fatalf("workers started = %d, want one", len(f.held))
	}
	if st, _ := f.jobState(t); st != jobStateRunning {
		t.Errorf("before its worker ran the job is %s, want running", st)
	}
	if got := f.filed(t); len(got) != 0 {
		t.Errorf("the accept filed %d placements itself; the job files them", len(got))
	}
	f.runHeld()
	done := f.job(t, id)
	if st, why := f.jobState(t); st != jobStateDone {
		t.Fatalf("job = %s (%s), want done", st, why)
	}
	if done[placementsFiled] != 8 {
		t.Errorf("counts = %v, want 8 filed", done)
	}
	east, west := f.concept(t, "East"), f.concept(t, "West")
	want := map[string]string{}
	for cluster, ms := range f.members(t) {
		to := east
		if cluster == f.cl[1] {
			to = west
		}
		for _, m := range ms {
			want[m] = to
		}
	}
	got := f.filed(t)
	if len(got) != len(want) {
		t.Fatalf("filed %d placements, want %d", len(got), len(want))
	}
	for doc, to := range want {
		if p := got[doc]; p.to != to || p.status != edgeStatusProposed {
			t.Errorf("document %s: filed %+v, want a proposal to %s", doc, p, to)
		}
	}
}

// TestSchemePlacementsJob_ConfidenceIsAssignsMarginOnTheSameVectors: each filed
// confidence is the cosine of the member's vector with its own cluster's centroid less
// the cosine with the sibling's, the centroids taken as the normalised means of the
// clusters' members (computed here from the fixture's own vectors).
func TestSchemePlacementsJob_ConfidenceIsAssignsMarginOnTheSameVectors(t *testing.T) {
	f := newPlacementsFixture(t, false)
	f.accept(t, nil)
	ms := f.members(t)
	cen := map[string][]float64{f.cl[0]: meanOf(f.k, ms[f.cl[0]]), f.cl[1]: meanOf(f.k, ms[f.cl[1]])}
	got := f.filed(t)
	for i, own := range f.cl {
		other := f.cl[1-i]
		for _, m := range ms[own] {
			want := cosine(f.k.vecs[m], cen[own]) - cosine(f.k.vecs[m], cen[other])
			p, ok := got[m]
			if !ok {
				t.Errorf("member %s was not filed", m)
				continue
			}
			if math.Abs(p.margin-want) > 1e-5 || math.Abs(p.confidence-math.Min(1, math.Max(0, want))) > 1e-5 {
				t.Errorf("member %s: margin %v confidence %v, want %v", m, p.margin, p.confidence, want)
			}
		}
	}
}

// TestSchemePlacementsJob_BelowMarginAndNotNearestStayUnplaced: a member whose margin
// does not clear the level's threshold, and a member listed in a cluster whose concept
// is not its nearest, are counted and left unplaced; the second is never filed under
// the concept it is nearer either.
func TestSchemePlacementsJob_BelowMarginAndNotNearestStayUnplaced(t *testing.T) {
	f := newPlacementsFixture(t, true)
	ms := f.members(t)
	// Move one of West's members into East's list: East is not its nearest.
	moved := ms[f.cl[1]][0]
	key := mustTenantKey(t, f.d, f.op)
	setMembers := func(cluster string, ids []string) {
		var out []draftMember
		for _, id := range ids {
			out = append(out, draftMember{ID: id})
		}
		b, _ := json.Marshal(out)
		if err := f.d.exec(f.op, key, `UPDATE taxonomy_draft_clusters SET members = ? WHERE chunk_id = ?`, string(b), cluster); err != nil {
			t.Fatal(err)
		}
	}
	setMembers(f.cl[0], append(append([]string{}, ms[f.cl[0]]...), moved))
	setMembers(f.cl[1], ms[f.cl[1]][1:])
	// A threshold between the members' margins: the members above it are filed.
	cen := map[string][]float64{f.cl[0]: meanOf(f.k, ms[f.cl[0]]), f.cl[1]: meanOf(f.k, ms[f.cl[1]])}
	var margins []float64
	byDoc := map[string]float64{}
	for i, own := range f.cl {
		for _, m := range ms[own] {
			if m == moved {
				continue
			}
			g := cosine(f.k.vecs[m], cen[own]) - cosine(f.k.vecs[m], cen[f.cl[1-i]])
			margins = append(margins, g)
			byDoc[m] = g
		}
	}
	// The fixture's margins come in tied groups: the threshold lies between the lowest
	// group and the next, so some members fall below it and the rest clear it.
	sort.Float64s(margins)
	thr := math.NaN()
	for _, g := range margins[1:] {
		if g-margins[0] > 1e-4 {
			thr = (margins[0] + g) / 2
			break
		}
	}
	if math.IsNaN(thr) {
		t.Fatalf("every member has the same margin (%v); the fixture cannot split them", margins)
	}
	below := 0
	for _, g := range margins {
		if g < thr {
			below++
		}
	}
	f.accept(t, map[string]float64{"2": thr})
	f.runHeld()
	done := f.job(t, f.jobID(t))
	if done[placementsNotNearest] != 1 || done[placementsBelowMargin] != below || done[placementsFiled] != len(margins)-below {
		t.Errorf("counts = %v, want 1 not_nearest, %d below_margin, %d filed", done, below, len(margins)-below)
	}
	got := f.filed(t)
	if _, ok := got[moved]; ok {
		t.Errorf("the member nearer another concept was filed: %+v", got[moved])
	}
	for doc, g := range byDoc {
		if _, ok := got[doc]; ok != (g >= thr) {
			t.Errorf("member %s (margin %.4f, threshold %.4f): filed %v", doc, g, thr, ok)
		}
	}
}

// jobID is the tenant's job id as the status reads it.
func (f *placementsFixture) jobID(t *testing.T) string {
	t.Helper()
	st, err := f.d.OntologyJob(f.op)
	if err != nil || st == nil {
		t.Fatalf("job status = %+v, %v", st, err)
	}
	return st.ID
}

// TestSchemePlacementsJob_LivePlacementIsCountedBlocked: a member already placed under
// its concept live is counted blocked and not filed again.
func TestSchemePlacementsJob_LivePlacementIsCountedBlocked(t *testing.T) {
	f := newPlacementsFixture(t, true)
	id := f.accept(t, nil)
	placed := f.members(t)[f.cl[0]][0]
	if _, r := docExec(t, f.d, f.op, fmt.Sprintf(`{"op":"link_chunks","scope":"tenant","from_id":%q,"to_id":%q,"kind":"subject"}`,
		f.k.docs[placed], f.concept(t, "East"))); r.IsError {
		t.Fatalf("place a member live: %s", refusalText(r))
	}
	f.runHeld()
	done := f.job(t, id)
	if done[placementsBlocked] != 1 || done[placementsFiled] != 7 {
		t.Errorf("counts = %v, want 1 blocked, 7 filed", done)
	}
	if _, ok := f.filed(t)[placed]; ok {
		t.Error("the member placed live got a rule:cluster proposal too")
	}
}

// TestSchemePlacementsJob_SecondRunFilesNothingNew: the job run again over the same
// scheme files nothing: every placement is already proposed, so each is blocked.
func TestSchemePlacementsJob_SecondRunFilesNothingNew(t *testing.T) {
	f := newPlacementsFixture(t, false)
	f.accept(t, nil)
	if n := len(f.filed(t)); n != 8 {
		t.Fatalf("first run filed %d, want 8", n)
	}
	key, mscope, err := f.d.ontologyTenantKey(f.op)
	if err != nil {
		t.Fatal(err)
	}
	var link schemeDraftLink
	b, err := f.d.readBody(f.op, mscope, key, f.scheme)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(b.Fields, &fields)
	_ = json.Unmarshal(fields[schemeDraftLinkField], &link)
	again, err := f.d.startPlacementsJob(f.op, key, mscope, placementsStart{scheme: f.scheme, draftDoc: link.DocumentID,
		lens: "plain", margins: assignDefaultMargins})
	if err != nil {
		t.Fatal(err)
	}
	done := f.job(t, again)
	if done[placementsFiled] != 0 || done[placementsBlocked] != 8 {
		t.Errorf("second run counts = %v, want 0 filed, 8 blocked", done)
	}
	if n := len(f.filed(t)); n != 8 {
		t.Errorf("after the second run %d placements, want still 8", n)
	}
}

// TestSchemePlacementsJob_RestartResumesWhereItStopped: a job stopped part-way (its
// worker lost, as on a restart) keeps its place and counts; the resume carries it on
// from the next member, and the two runs file each placement once.
func TestSchemePlacementsJob_RestartResumesWhereItStopped(t *testing.T) {
	f := newPlacementsFixture(t, true)
	id := f.accept(t, nil)
	f.held = nil // the worker is lost
	seen := 0
	f.d.placementsJobStop = func(string) bool { seen++; return seen == 3 }
	st, err := f.d.ResumeOntologyJob(f.op, id)
	if err != nil || st.State != jobStateRunning || st.Done[placementsFiled] != 3 {
		t.Fatalf("stopped slice = %+v, %v; want running with 3 filed", st, err)
	}
	if n := len(f.filed(t)); n != 3 {
		t.Fatalf("after the stop %d placements, want 3", n)
	}
	f.d.placementsJobStop = nil
	st, err = f.d.ResumeOntologyJob(f.op, id)
	if err != nil || st.State != jobStateDone || st.Done[placementsFiled] != 8 || st.Done[placementsBlocked] != 0 {
		t.Fatalf("resumed = %+v, %v; want done with 8 filed and none blocked", st, err)
	}
	if n := len(f.filed(t)); n != 8 {
		t.Errorf("after the resume %d placements, want 8", n)
	}
}

// TestSchemePlacementsJob_LensRefitRecomputesTheCentroids: the side table's centroids
// are swapped between the clusters. Under the basis version they were written in, they
// are ranked as stored, so every member is nearer the other concept; with the rows
// naming another basis version (a refit since clustering), each centroid is recomputed
// from its members' current vectors and every member is filed under its own concept.
func TestSchemePlacementsJob_LensRefitRecomputesTheCentroids(t *testing.T) {
	swap := func(t *testing.T, f *placementsFixture, version int) {
		t.Helper()
		key := mustTenantKey(t, f.d, f.op)
		rows := draftRowsOf(t, f.d, f.op)
		for i, id := range f.cl {
			c := rows[f.cl[1-i]].centroid
			if err := f.d.exec(f.op, key, `UPDATE taxonomy_draft_clusters SET centroid = ?, lens_version = ? WHERE chunk_id = ?`,
				projection.EncodeFloat32s(c), version, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("same basis", func(t *testing.T) {
		f := newPlacementsFixture(t, true)
		swap(t, f, 0)
		id := f.accept(t, nil)
		f.runHeld()
		if done := f.job(t, id); done[placementsNotNearest] != 8 || done[placementsFiled] != 0 {
			t.Errorf("counts = %v, want 8 not_nearest under the stored centroids", done)
		}
	})
	t.Run("refitted", func(t *testing.T) {
		f := newPlacementsFixture(t, true)
		swap(t, f, 7)
		id := f.accept(t, nil)
		f.runHeld()
		if done := f.job(t, id); done[placementsFiled] != 8 {
			t.Errorf("counts = %v, want 8 filed with recomputed centroids", done)
		}
	})
}

// TestSchemePlacementsJob_UnusableLensFailsWithNothingFiled: a lens taken out of force
// between the accept and the job fails the job with the reason, and nothing is filed.
func TestSchemePlacementsJob_UnusableLensFailsWithNothingFiled(t *testing.T) {
	f := newPlacementsFixture(t, true)
	f.accept(t, nil)
	var plain string
	for _, l := range readOntologyNow(t, f.d, f.op).Lenses {
		if l.Name == "plain" {
			plain = l.ChunkID
		}
	}
	g, _ := docExec(t, f.d, f.op, `{"op":"get_chunk","scope":"tenant","id":"`+plain+`"}`)
	// An anchor on a raw lens is an issue: the lens goes out of force.
	if _, r := docExec(t, f.d, f.op, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"revision":%d,"body":"@kind raw\n@anchors a\n"}`,
		plain, int(g["revision"].(float64)))); r.IsError {
		t.Fatalf("take the lens out of force: %s", refusalText(r))
	}
	f.runHeld()
	st, why := f.jobState(t)
	if st != jobStateFailed || !strings.Contains(why, lensUnavailablePrefix+"plain") {
		t.Errorf("job = %s (%s), want failed with lens_unavailable", st, why)
	}
	if n := len(f.filed(t)); n != 0 {
		t.Errorf("a failed job filed %d placements", n)
	}
}

// TestAcceptSchemeProposal_SchemeWithoutDraftLinkStartsNoJob: a scheme with no draft
// link is accepted as before, with no job.
func TestAcceptSchemeProposal_SchemeWithoutDraftLinkStartsNoJob(t *testing.T) {
	d, opCtx, agentCtx := schemeProposalFixture(t, draftLinkOntologyMD)
	started := 0
	d.runBackground = func(context.Context, string, func()) { started++ }
	out, r := docExec(t, d, agentCtx, draftLinkedProposal("plain", "", map[string]any{"draft": nil}, []map[string]any{{"name": "A"}}))
	if r.IsError {
		t.Fatalf("propose: %s", refusalText(r))
	}
	handled, rep, err := d.AcceptSchemeProposal(opCtx, "tenant", out["chunk_id"].(string), nil)
	if !handled || err != nil || rep.Concepts != 1 {
		t.Fatalf("accept = %v %+v %v", handled, rep, err)
	}
	if rep.Job != "" || started != 0 {
		t.Errorf("job = %q, workers started = %d; want none", rep.Job, started)
	}
	if st, err := d.OntologyJob(opCtx); err != nil || st != nil {
		t.Errorf("job status = %+v, %v; want no job", st, err)
	}
}

// TestAcceptSchemeProposal_MarginsOverrideTheDefaults: margins on the accept replace
// assign's defaults (a negative margin turns level 2 off, so nothing is filed), and a
// margin over 1 refuses the accept before anything is written.
func TestAcceptSchemeProposal_MarginsOverrideTheDefaults(t *testing.T) {
	f := newPlacementsFixture(t, false)
	handled, _, err := f.d.AcceptSchemeProposal(f.op, "tenant", f.scheme, map[string]float64{"2": 1.5})
	if !handled || !errors.Is(err, ErrSchemeProposalInvalid) || !strings.Contains(err.Error(), "margins") {
		t.Fatalf("accept with margin 1.5 = %v, %v; want refused", handled, err)
	}
	if schemeNamed(readOntologyNow(t, f.d, f.op), "Stances") != nil {
		t.Fatal("a refused accept put the scheme in force")
	}
	id := f.accept(t, map[string]float64{"2": -1})
	if done := f.job(t, id); done[placementsLevelOff] != 8 || done[placementsFiled] != 0 {
		t.Errorf("counts = %v, want 8 level_off and nothing filed", done)
	}
}

// TestSchemePlacementsJob_FilesOnBothTiers: on both SQL Memory tiers the job reads the
// side table (the centroid as BLOB or BYTEA), files every member and keeps its state.
func TestSchemePlacementsJob_FilesOnBothTiers(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		k := newLensStatsCorpusOn(t, d, ctx, clusterLensesMD, false)
		f := newPlacementsFixtureOn(t, d, k, false)
		id := f.accept(t, nil)
		if done := f.job(t, id); done[placementsFiled] != 8 {
			t.Errorf("counts = %v, want 8 filed", done)
		}
		if st, why := f.jobState(t); st != jobStateDone {
			t.Errorf("job = %s (%s), want done", st, why)
		}
		if n := len(f.filed(t)); n != 8 {
			t.Errorf("filed %d placements, want 8", n)
		}
	})
}

// TestSchemePlacementsJob_OneLevelSchemeFilesItsMembersByDefault: a draft accepted as
// a one-level scheme (its clusters as top concepts, the shape a levels:1 clustering
// gives) files its members with no margins on the accept. Assign leaves level 1 off,
// but here every member was already placed by the clustering; off, the accept of a
// one-level draft would file nothing (owner, 2026-12-16).
func TestSchemePlacementsJob_OneLevelSchemeFilesItsMembersByDefault(t *testing.T) {
	d, k := newClusterCorpus(t, false)
	rep := clusterCall(t, d, k.f.operator, `"lens":"plain","name":"plain"`)
	if rep.Draft == nil || len(rep.Clusters) != 2 {
		t.Fatalf("draft %+v with %d clusters; want two", rep.Draft, len(rep.Clusters))
	}
	f := &placementsFixture{d: d, k: k, op: k.f.operator, cl: []string{rep.Clusters[0].ChunkID, rep.Clusters[1].ChunkID}}
	d.runBackground = func(_ context.Context, _ string, fn func()) { fn() }
	concepts := []map[string]any{{"name": "East", "cluster": f.cl[0]}, {"name": "West", "cluster": f.cl[1]}}
	out, r := docExec(t, d, f.op, draftLinkedProposal("plain", clusterEditDraft, nil, concepts))
	if r.IsError {
		t.Fatalf("propose: %s", refusalText(r))
	}
	f.scheme = out["chunk_id"].(string)
	done := f.job(t, f.accept(t, nil))
	if done[placementsLevelOff] != 0 || done[placementsFiled] == 0 {
		t.Fatalf("counts = %v, want level 1 on by default and members filed", done)
	}
}

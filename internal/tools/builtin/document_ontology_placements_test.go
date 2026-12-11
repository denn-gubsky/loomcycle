package builtin

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HU P3 — placing documents under a scheme's concepts in bulk.

// onBothTiers runs body on the sqlite tier and, when a Postgres DSN is set, on the
// Postgres tier, each over a fresh membership fixture.
func onBothTiers(t *testing.T, body func(t *testing.T, f *memberFixture)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		d, ctx, _ := documentFixture(t)
		body(t, newMemberFixture(t, d, ctx))
	})
	t.Run("postgres", func(t *testing.T) {
		d, ctx := pgDocumentOrSkip(t)
		body(t, newMemberFixture(t, d, ctx))
	})
}

// placements calls OntologyPlacements as ctx and fails the test on an error.
func (f *memberFixture) placements(ctx context.Context, dryRun bool, changes ...PlacementChange) Placements {
	f.t.Helper()
	out, err := f.d.OntologyPlacements(ctx, PlacementsRequest{Scheme: "topics", Changes: changes, DryRun: dryRun})
	if err != nil {
		f.t.Fatalf("OntologyPlacements(%+v): %v", changes, err)
	}
	if len(out.Results) != len(changes) {
		f.t.Fatalf("%d results for %d changes: %+v", len(out.Results), len(changes), out.Results)
	}
	return out
}

// root is doc's root chunk id.
func (f *memberFixture) root(doc string) string {
	f.t.Helper()
	return f.exec(map[string]any{"op": "get_document", "scope": "tenant", "id": doc})["root_chunk_id"].(string)
}

// placementRow is one subject statement from doc to a concept, as stored.
type placementRow struct {
	id, status, method, reason string
	expired                    bool
}

// rows lists every subject statement from any chunk of doc to the concept at tag,
// live or not, by id.
func (f *memberFixture) rows(doc, tag string) []placementRow {
	f.t.Helper()
	key, _, err := f.d.ontologyTenantKey(f.op)
	if err != nil {
		f.t.Fatal(err)
	}
	res, err := f.d.query(f.op, key, `SELECT e.id, e.status, e.method, COALESCE(e.judge_reason, ''), e.expired_at FROM chunk_edges e
		JOIN chunks c ON c.id = e.from_id WHERE c.document_id = ? AND e.to_id = ? AND e.kind = 'subject' ORDER BY e.id`, doc, f.concepts[tag])
	if err != nil {
		f.t.Fatal(err)
	}
	var out []placementRow
	for _, r := range res.Rows {
		out = append(out, placementRow{id: asStr(r[0]), status: asStr(r[1]), method: asStr(r[2]), reason: asStr(r[3]), expired: r[4] != nil})
	}
	return out
}

// runCtx is a run inside the tenant scope, with the given statement_methods.
func (f *memberFixture) runCtx(methods ...string) context.Context {
	ctx := tools.WithRunID(tools.WithCallerTier(f.op, tools.TierRun), "run-placements")
	return tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.StatementMethods = methods })
}

func outcomes(p Placements) []string {
	var out []string
	for _, r := range p.Results {
		s := r.Outcome
		if r.Reason != "" {
			s += ":" + r.Reason
		}
		out = append(out, s)
	}
	return out
}

// TestOntologyPlacements_OperatorAddAssertsAManualPlacementOnTheRoot — an operator's add
// writes one asserted subject statement, method manual, from the document's root to the
// concept, and the tree counts it; the same add again is exists and writes nothing.
func TestOntologyPlacements_OperatorAddAssertsAManualPlacementOnTheRoot(t *testing.T) {
	onBothTiers(t, func(t *testing.T, f *memberFixture) {
		doc := f.doc("/kb/a", "Report")
		out := f.placements(f.op, false, PlacementChange{DocumentID: doc, Add: "topics/risk"})
		if got := outcomes(out); !reflect.DeepEqual(got, []string{PlacementAdded}) || out.Results[0].StatementID == "" {
			t.Fatalf("add = %v %+v, want added with a statement id", got, out.Results)
		}
		rows := f.rows(doc, "topics/risk")
		if len(rows) != 1 || rows[0].status != edgeStatusAsserted || rows[0].method != edgeMethodManual || rows[0].expired {
			t.Fatalf("rows = %+v, want one live asserted manual placement", rows)
		}
		key, _, _ := f.d.ontologyTenantKey(f.op)
		s, _ := f.d.statementByID(f.op, key, rows[0].id)
		if s == nil || s.FromID != f.root(doc) {
			t.Errorf("placement %+v, want it from the document's root", s)
		}
		tree := schemeTree(t, f.d, f.reader, SchemeTreeRequest{Scheme: "topics", Node: "topics/risk"})
		if tree.Node.DirectMembers != 1 || !reflect.DeepEqual(treeDocIDs(tree.Documents), []string{doc}) {
			t.Errorf("tree after add = %+v %v, want the document listed and counted", tree.Node, treeDocIDs(tree.Documents))
		}
		again := f.placements(f.op, false, PlacementChange{DocumentID: doc, Add: f.concepts["topics/risk"]})
		if got := outcomes(again); !reflect.DeepEqual(got, []string{PlacementExists}) || again.Results[0].StatementID != rows[0].id {
			t.Errorf("add again = %v %+v, want exists naming %s", got, again.Results, rows[0].id)
		}
		if n := len(f.rows(doc, "topics/risk")); n != 1 {
			t.Errorf("after exists: %d rows, want 1", n)
		}
	})
}

// TestOntologyPlacements_AddAcceptsAHeldProposal — an operator's add of a placement the
// document holds as a proposal accepts that proposal: one row, now asserted.
func TestOntologyPlacements_AddAcceptsAHeldProposal(t *testing.T) {
	onBothTiers(t, func(t *testing.T, f *memberFixture) {
		doc := f.doc("/kb/a", "Report")
		pid := f.place(doc, "topics/reporting", "propose_statement")
		out := f.placements(f.op, false, PlacementChange{DocumentID: doc, Add: "topics/reporting"})
		if got := outcomes(out); !reflect.DeepEqual(got, []string{PlacementAccepted}) || out.Results[0].StatementID != pid {
			t.Fatalf("add = %v %+v, want accepted naming the proposal %s", got, out.Results, pid)
		}
		rows := f.rows(doc, "topics/reporting")
		if len(rows) != 1 || rows[0].id != pid || rows[0].status != edgeStatusAsserted {
			t.Errorf("rows = %+v, want the proposal alone, asserted", rows)
		}
	})
}

// TestOntologyPlacements_RemoveExpiresRejectsOrFindsNothing — a remove expires a live
// asserted placement with reason removed, rejects a proposed one, and is absent where
// there is none.
func TestOntologyPlacements_RemoveExpiresRejectsOrFindsNothing(t *testing.T) {
	onBothTiers(t, func(t *testing.T, f *memberFixture) {
		asserted := f.doc("/kb/asserted", "Report")
		f.place(asserted, "topics/risk", "link_chunks")
		proposed := f.doc("/kb/proposed", "Report")
		f.place(proposed, "topics/risk", "propose_statement")
		bare := f.doc("/kb/bare", "Report")
		out := f.placements(f.op, false,
			PlacementChange{DocumentID: asserted, Remove: "topics/risk"},
			PlacementChange{DocumentID: proposed, Remove: "topics/risk"},
			PlacementChange{DocumentID: bare, Remove: "topics/risk"})
		if got, want := outcomes(out), []string{PlacementRemoved, PlacementRejected, PlacementAbsent}; !reflect.DeepEqual(got, want) {
			t.Fatalf("removes = %v, want %v", got, want)
		}
		if r := f.rows(asserted, "topics/risk"); len(r) != 1 || !r[0].expired || r[0].reason != placementRemovedReason {
			t.Errorf("asserted after remove = %+v, want expired with reason removed", r)
		}
		if r := f.rows(proposed, "topics/risk"); len(r) != 1 || r[0].status != edgeStatusRejected {
			t.Errorf("proposed after remove = %+v, want rejected", r)
		}
		if out.Counts[PlacementRemoved] != 1 || out.Counts[PlacementRejected] != 1 || out.Counts[PlacementAbsent] != 1 {
			t.Errorf("counts = %v", out.Counts)
		}
	})
}

// TestOntologyPlacements_MoveAddsThenRemoves — add and remove in one change is a move:
// the document ends on the new concept only, with both halves reported.
func TestOntologyPlacements_MoveAddsThenRemoves(t *testing.T) {
	onBothTiers(t, func(t *testing.T, f *memberFixture) {
		doc := f.doc("/kb/a", "Report")
		f.place(doc, "topics/risk", "link_chunks")
		out := f.placements(f.op, false, PlacementChange{DocumentID: doc, Add: "topics/reporting", Remove: "topics/risk"})
		r := out.Results[0]
		if r.Outcome != PlacementMoved || r.AddOutcome != PlacementAdded || r.RemoveOutcome != PlacementRemoved {
			t.Fatalf("move = %+v, want moved (added, removed)", r)
		}
		if rows := f.rows(doc, "topics/risk"); len(rows) != 1 || !rows[0].expired {
			t.Errorf("old concept rows = %+v, want expired", rows)
		}
		if rows := f.rows(doc, "topics/reporting"); len(rows) != 1 || rows[0].expired || rows[0].status != edgeStatusAsserted {
			t.Errorf("new concept rows = %+v, want one live asserted", rows)
		}
	})
}

// TestOntologyPlacements_ReAddRevivesTheRemovedPlacement — after a remove, the same add
// brings the document's placement back live (its key is taken, so the same row).
func TestOntologyPlacements_ReAddRevivesTheRemovedPlacement(t *testing.T) {
	onBothTiers(t, func(t *testing.T, f *memberFixture) {
		doc := f.doc("/kb/a", "Report")
		first := f.placements(f.op, false, PlacementChange{DocumentID: doc, Add: "topics/risk"}).Results[0].StatementID
		f.placements(f.op, false, PlacementChange{DocumentID: doc, Remove: "topics/risk"})
		out := f.placements(f.op, false, PlacementChange{DocumentID: doc, Add: "topics/risk"})
		if out.Results[0].Outcome != PlacementAdded || out.Results[0].StatementID != first {
			t.Fatalf("re-add = %+v, want added naming %s", out.Results[0], first)
		}
		if rows := f.rows(doc, "topics/risk"); len(rows) != 1 || rows[0].expired || rows[0].status != edgeStatusAsserted {
			t.Errorf("rows = %+v, want the one placement live again", rows)
		}
		tree := schemeTree(t, f.d, f.reader, SchemeTreeRequest{Scheme: "topics", Node: "topics/risk"})
		if tree.Node.DirectMembers != 1 {
			t.Errorf("tree direct members = %d, want 1", tree.Node.DirectMembers)
		}
	})
}

// TestOntologyPlacements_RefusesEachBadChangeAndMakesTheRest — every per-change refusal
// has its reason, and a refused change does not stop the others.
func TestOntologyPlacements_RefusesEachBadChangeAndMakesTheRest(t *testing.T) {
	onBothTiers(t, func(t *testing.T, f *memberFixture) {
		good := f.doc("/kb/good", "Report")
		drawing := f.doc("/kb/drawing", "Drawing") // topics projects Report only
		denied := f.doc("/kb/denied", "Report")
		retireConcept(t, f.d, f.op, f.concepts["topics/reporting"])
		ctx := tools.UpdateRunPolicy(f.op, func(p *tools.RunPolicy) {
			p.ACL = aclSet(t,
				authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "delete", "link", "browse", "propose", "review"}, Resources: []string{"document:tenant:*"}},
				authz.Rule{Effect: authz.Deny, Actions: []string{"link"}, Resources: []string{"document:tenant:/kb/denied"}})
		})
		out := f.placements(ctx, false,
			PlacementChange{DocumentID: good},                                            // nothing to do
			PlacementChange{DocumentID: good, Add: "topics/risk", Remove: "topics/risk"}, // same concept twice
			PlacementChange{DocumentID: "nope", Add: "topics/risk"},                      // no such document
			PlacementChange{DocumentID: good, Add: "topics/nope"},                        // no such concept
			PlacementChange{DocumentID: good, Add: f.concepts["systems/hydraulics"]},     // another scheme's concept
			PlacementChange{DocumentID: drawing, Add: "topics/risk"},                     // not projected
			PlacementChange{DocumentID: good, Add: "topics/reporting"},                   // retired
			PlacementChange{DocumentID: denied, Add: "topics/risk"},                      // link denied
			PlacementChange{DocumentID: good, Add: "topics/risk/outsourcing"})            // made
		want := []string{
			"refused:" + PlacementReasonInvalid, "refused:" + PlacementReasonInvalid, "refused:" + PlacementReasonNotFound,
			"refused:" + PlacementReasonNotFound, "refused:" + PlacementReasonNotFound, "refused:" + PlacementReasonNotProjected,
			"refused:" + PlacementReasonRetired, "refused:" + PlacementReasonForbidden, PlacementAdded,
		}
		if got := outcomes(out); !reflect.DeepEqual(got, want) {
			t.Errorf("outcomes =\n %v\nwant\n %v", got, want)
		}
		if out.Counts[PlacementRefused] != 8 || out.Counts[PlacementAdded] != 1 {
			t.Errorf("counts = %v", out.Counts)
		}
		for _, doc := range []string{drawing, denied} {
			if rows := f.rows(doc, "topics/risk"); len(rows) != 0 {
				t.Errorf("refused change wrote %+v", rows)
			}
		}
	})
}

// TestOntologyPlacements_DryRunWritesNothingAndPredictsTheOutcomes — a dry run reports
// what the same call would do and writes no statement.
func TestOntologyPlacements_DryRunWritesNothingAndPredictsTheOutcomes(t *testing.T) {
	onBothTiers(t, func(t *testing.T, f *memberFixture) {
		fresh := f.doc("/kb/fresh", "Report")
		held := f.doc("/kb/held", "Report")
		f.place(held, "topics/risk", "link_chunks")
		pending := f.doc("/kb/pending", "Report")
		f.place(pending, "topics/reporting", "propose_statement")
		changes := []PlacementChange{
			{DocumentID: fresh, Add: "topics/risk"},
			{DocumentID: held, Add: "topics/risk"},
			{DocumentID: pending, Add: "topics/reporting"},
			{DocumentID: held, Add: "topics/reporting", Remove: "topics/risk"},
			{DocumentID: fresh, Remove: "topics/reporting"},
		}
		before := map[string][]placementRow{}
		for _, doc := range []string{fresh, held, pending} {
			for _, tag := range []string{"topics/risk", "topics/reporting"} {
				before[doc+tag] = f.rows(doc, tag)
			}
		}
		dry := f.placements(f.op, true, changes...)
		for _, doc := range []string{fresh, held, pending} {
			for _, tag := range []string{"topics/risk", "topics/reporting"} {
				if got := f.rows(doc, tag); !reflect.DeepEqual(got, before[doc+tag]) {
					t.Errorf("dry run changed %s on %s: %+v -> %+v", doc, tag, before[doc+tag], got)
				}
			}
		}
		if !dry.DryRun || dry.Wrote() {
			t.Errorf("dry run answer: dry_run %v wrote %v", dry.DryRun, dry.Wrote())
		}
		want := []string{PlacementAdded, PlacementExists, PlacementAccepted, PlacementMoved, PlacementAbsent}
		if got := outcomes(dry); !reflect.DeepEqual(got, want) {
			t.Errorf("dry outcomes = %v, want %v", got, want)
		}
		real := f.placements(f.op, false, changes...)
		if got := outcomes(real); !reflect.DeepEqual(got, want) {
			t.Errorf("real outcomes = %v, want the dry run's %v", got, want)
		}
	})
}

// TestOntologyPlacements_RunWithoutRuleIsRefused — inside a run, an agent without
// statement_methods: rule is refused the whole call, and a member off-run too.
func TestOntologyPlacements_RunWithoutRuleIsRefused(t *testing.T) {
	onBothTiers(t, func(t *testing.T, f *memberFixture) {
		doc := f.doc("/kb/a", "Report")
		req := PlacementsRequest{Scheme: "topics", Changes: []PlacementChange{{DocumentID: doc, Add: "topics/risk"}}}
		for name, ctx := range map[string]context.Context{
			"run without grants":       f.runCtx(),
			"run granted link":         f.runCtx("link", "extractor"),
			"member off the run plane": tools.WithCallerTier(f.op, tools.TierMember),
		} {
			if _, err := f.d.OntologyPlacements(ctx, req); !errors.Is(err, ErrPlacementsForbidden) {
				t.Errorf("%s: err = %v, want ErrPlacementsForbidden", name, err)
			}
		}
		if rows := f.rows(doc, "topics/risk"); len(rows) != 0 {
			t.Errorf("a refused call wrote %+v", rows)
		}
	})
}

// TestOntologyPlacements_RunWithRuleFilesProposalsOnly — a run granted rule may add, and
// each add is a proposal, method rule:placements; a remove or a move is refused
// run_plane, and nothing it does is asserted or expired.
func TestOntologyPlacements_RunWithRuleFilesProposalsOnly(t *testing.T) {
	onBothTiers(t, func(t *testing.T, f *memberFixture) {
		doc := f.doc("/kb/a", "Report")
		placed := f.doc("/kb/placed", "Report")
		f.place(placed, "topics/risk", "link_chunks")
		out := f.placements(f.runCtx("rule"), false,
			PlacementChange{DocumentID: doc, Add: "topics/risk"},
			PlacementChange{DocumentID: placed, Add: "topics/risk"},
			PlacementChange{DocumentID: placed, Remove: "topics/risk"},
			PlacementChange{DocumentID: placed, Add: "topics/reporting", Remove: "topics/risk"})
		want := []string{PlacementProposed, PlacementExists, "refused:" + PlacementReasonRunPlane, "refused:" + PlacementReasonRunPlane}
		if got := outcomes(out); !reflect.DeepEqual(got, want) {
			t.Fatalf("run outcomes = %v, want %v", got, want)
		}
		rows := f.rows(doc, "topics/risk")
		if len(rows) != 1 || rows[0].status != edgeStatusProposed || rows[0].method != placementsMethod {
			t.Errorf("run's add = %+v, want one proposal, method %s", rows, placementsMethod)
		}
		if rows := f.rows(placed, "topics/risk"); len(rows) != 1 || rows[0].expired || rows[0].status != edgeStatusAsserted {
			t.Errorf("placed after the run = %+v, want untouched", rows)
		}
		if rows := f.rows(placed, "topics/reporting"); len(rows) != 0 {
			t.Errorf("refused move wrote %+v", rows)
		}
		again := f.placements(f.runCtx("rule"), false, PlacementChange{DocumentID: doc, Add: "topics/risk"})
		if again.Results[0].Outcome != PlacementProposed || again.Results[0].StatementID != rows[0].id {
			t.Errorf("proposing again = %+v, want the same proposal", again.Results[0])
		}
	})
}

// TestOntologyPlacements_WholeCallRefusals — an unknown scheme, no changes, and more than
// the cap are refused before anything is read or written.
func TestOntologyPlacements_WholeCallRefusals(t *testing.T) {
	d, base, _ := documentFixture(t)
	f := newMemberFixture(t, d, base)
	doc := f.doc("/kb/a", "Report")
	tooMany := make([]PlacementChange, PlacementsMaxChanges+1)
	for i := range tooMany {
		tooMany[i] = PlacementChange{DocumentID: doc, Add: "topics/risk"}
	}
	for _, tc := range []struct {
		req  PlacementsRequest
		want error
	}{
		{PlacementsRequest{Scheme: "nope", Changes: tooMany[:1]}, ErrSchemeNotInForce},
		{PlacementsRequest{Changes: tooMany[:1]}, ErrPlacementsInvalid},
		{PlacementsRequest{Scheme: "topics"}, ErrPlacementsInvalid},
		{PlacementsRequest{Scheme: "topics", Changes: tooMany}, ErrPlacementsInvalid},
	} {
		if _, err := d.OntologyPlacements(f.op, tc.req); !errors.Is(err, tc.want) {
			t.Errorf("%s/%d changes: err = %v, want %v", tc.req.Scheme, len(tc.req.Changes), err, tc.want)
		}
	}
}

// TestOntologyPlacements_RetiredConceptRefusesAddsButLetsPlacementsOff — no new placement
// may use a retired concept, but taking documents off one is cleanup: a remove expires
// the asserted placement, rejects a proposed one, and a move off it lands on the new
// concept.
func TestOntologyPlacements_RetiredConceptRefusesAddsButLetsPlacementsOff(t *testing.T) {
	onBothTiers(t, func(t *testing.T, f *memberFixture) {
		asserted := f.doc("/kb/asserted", "Report")
		f.place(asserted, "topics/reporting", "link_chunks")
		proposed := f.doc("/kb/proposed", "Report")
		f.place(proposed, "topics/reporting", "propose_statement")
		moved := f.doc("/kb/moved", "Report")
		f.place(moved, "topics/reporting", "link_chunks")
		fresh := f.doc("/kb/fresh", "Report")
		retireConcept(t, f.d, f.op, f.concepts["topics/reporting"])

		out := f.placements(f.op, false,
			PlacementChange{DocumentID: asserted, Remove: "topics/reporting"},
			PlacementChange{DocumentID: proposed, Remove: "topics/reporting"},
			PlacementChange{DocumentID: moved, Add: "topics/risk", Remove: "topics/reporting"},
			PlacementChange{DocumentID: fresh, Add: "topics/reporting"})
		want := []string{PlacementRemoved, PlacementRejected, PlacementMoved, "refused:" + PlacementReasonRetired}
		if got := outcomes(out); !reflect.DeepEqual(got, want) {
			t.Fatalf("outcomes = %v, want %v", got, want)
		}
		if r := f.rows(asserted, "topics/reporting"); len(r) != 1 || !r[0].expired || r[0].reason != placementRemovedReason {
			t.Errorf("asserted on the retired concept = %+v, want expired with reason removed", r)
		}
		if r := f.rows(proposed, "topics/reporting"); len(r) != 1 || r[0].status != edgeStatusRejected {
			t.Errorf("proposed on the retired concept = %+v, want rejected", r)
		}
		if r := f.rows(moved, "topics/risk"); len(r) != 1 || r[0].expired || r[0].status != edgeStatusAsserted {
			t.Errorf("moved document on its new concept = %+v, want one live asserted", r)
		}
		if r := f.rows(fresh, "topics/reporting"); len(r) != 0 {
			t.Errorf("an add to the retired concept wrote %+v", r)
		}
	})
}

// TestOntologyPlacements_SchemeWithoutProjectsTakesAnyDocument — a scheme that names no
// @projects refuses no document for its class, an untyped one included, as membership
// counts any document placed on it.
func TestOntologyPlacements_SchemeWithoutProjectsTakesAnyDocument(t *testing.T) {
	onBothTiers(t, func(t *testing.T, f *memberFixture) {
		drawing := f.doc("/kb/drawing", "Drawing")
		untyped := f.doc("/kb/untyped", "")
		out, err := f.d.OntologyPlacements(f.op, PlacementsRequest{Scheme: "systems", Changes: []PlacementChange{
			{DocumentID: drawing, Add: "systems/hydraulics"}, {DocumentID: untyped, Add: "systems/hydraulics/pumps"}}})
		if err != nil {
			t.Fatal(err)
		}
		if got := outcomes(out); !reflect.DeepEqual(got, []string{PlacementAdded, PlacementAdded}) {
			t.Errorf("systems outcomes = %v, want both added", got)
		}
	})
}

package builtin

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// schemeTree calls SchemeTree as ctx and fails the test on an error.
func schemeTree(t *testing.T, d *Document, ctx context.Context, req SchemeTreeRequest) SchemeTree {
	t.Helper()
	out, err := d.SchemeTree(ctx, req)
	if err != nil {
		t.Fatalf("SchemeTree(%+v): %v", req, err)
	}
	return out
}

func treeDocIDs(rows []SchemeTreeDocument) []string {
	ids := []string{}
	for _, r := range rows {
		ids = append(ids, r.DocumentID)
	}
	return ids
}

func sortedIDs(ids ...string) []string {
	out := append([]string{}, ids...)
	sort.Strings(out)
	return out
}

// TestSchemeTree_CountsAreDescribeOntologysAndDocumentsAreDirect — on both SQL Memory
// tiers, every node's members equals describe_ontology with_counts, the scheme's totals
// equal its members and unplaced, and a node lists only the documents placed on it: a
// document placed on a narrower concept is counted at the broader one but listed only
// where it is placed.
func TestSchemeTree_CountsAreDescribeOntologysAndDocumentsAreDirect(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		d, ctx, _ := documentFixture(t)
		assertSchemeTreeCounts(t, d, ctx)
	})
	t.Run("postgres", func(t *testing.T) {
		d, ctx := pgDocumentOrSkip(t)
		assertSchemeTreeCounts(t, d, ctx)
	})
}

func assertSchemeTreeCounts(t *testing.T, d *Document, base context.Context) {
	k := newCountsCorpus(t, d, base)
	desc := describeCounted(t, d, k.f.reader)
	members, _ := conceptMembers(t, desc)
	var wantUnplaced int
	for _, s := range desc.Schemes {
		if s.Name == "topics" && s.Unplaced != nil {
			wantUnplaced = *s.Unplaced
		}
	}

	top := schemeTree(t, d, k.f.reader, SchemeTreeRequest{Scheme: "topics"})
	if top.Node != nil || len(top.Documents) != 0 {
		t.Errorf("top: node %+v, documents %v; want none", top.Node, top.Documents)
	}
	if top.Scheme.Members != 3 || top.Scheme.Unplaced != wantUnplaced {
		t.Errorf("scheme totals = %+v, want members 3 (a, b, c) and describe_ontology's unplaced %d", top.Scheme, wantUnplaced)
	}
	var tags []string
	for _, c := range top.Children {
		tags = append(tags, c.Tag)
		if c.Members != members[c.Tag] {
			t.Errorf("child %s: members %d, describe_ontology says %d", c.Tag, c.Members, members[c.Tag])
		}
	}
	if !reflect.DeepEqual(tags, []string{"topics/risk-management", "topics/reporting"}) {
		t.Errorf("top children = %v, want risk-management, reporting in the scheme's order", tags)
	}
	if !top.Children[0].HasChildren || top.Children[1].HasChildren {
		t.Errorf("has_children = %v / %v, want true / false", top.Children[0].HasChildren, top.Children[1].HasChildren)
	}

	rm := schemeTree(t, d, k.f.reader, SchemeTreeRequest{Scheme: "topics", Node: "topics/risk-management"})
	if rm.Node == nil || rm.Node.Members != 3 || rm.Node.DirectMembers != 2 {
		t.Fatalf("risk-management node = %+v, want members 3, direct 2 (a, and c through the primary_topic sub-kind)", rm.Node)
	}
	if got, want := treeDocIDs(rm.Documents), sortedIDs(k.a, k.c); !reflect.DeepEqual(got, want) {
		t.Errorf("risk-management documents = %v, want a and c by id %v (b is only on outsourcing)", got, want)
	}
	for _, r := range rm.Documents {
		if r.Placement == nil || r.Placement.Status != edgeStatusAsserted {
			t.Errorf("document %s: placement %+v, want an asserted one", r.DocumentID, r.Placement)
		}
		if r.Path == "" || r.Title == "" {
			t.Errorf("document %s: path %q title %q, want both", r.DocumentID, r.Path, r.Title)
		}
		if r.DocumentID == k.a && !reflect.DeepEqual(r.Also, []string{"topics/risk-management/outsourcing"}) {
			t.Errorf("a: also = %v, want outsourcing", r.Also)
		}
	}
	if len(rm.Children) != 1 || rm.Children[0].Tag != "topics/risk-management/outsourcing" || rm.Children[0].DirectMembers != 2 {
		t.Errorf("risk-management children = %+v, want outsourcing with 2 direct members", rm.Children)
	}

	// By chunk id, the same level.
	byID := schemeTree(t, d, k.f.reader, SchemeTreeRequest{Scheme: "topics", Node: k.rm})
	if !reflect.DeepEqual(treeDocIDs(byID.Documents), treeDocIDs(rm.Documents)) {
		t.Errorf("node by chunk id lists %v, by tag %v", treeDocIDs(byID.Documents), treeDocIDs(rm.Documents))
	}

}

// TestSchemeTree_UnplacedListsTheProjectedDocumentsNoConceptHolds — the unplaced node
// lists, and counts as describe_ontology does, the documents of the classes a scheme
// arranges (its @projects and their subclasses, or every document class) that no
// concept of it holds: never one placed only by a proposal, an untyped or operational
// document, or the ontology document itself.
func TestSchemeTree_UnplacedListsTheProjectedDocumentsNoConceptHolds(t *testing.T) {
	d, base, _ := documentFixture(t)
	f := newMemberFixture(t, d, base)
	placed := f.doc("/kb/placed", "Report")
	f.place(placed, "topics/risk/outsourcing", "link_chunks")
	brief := f.doc("/kb/brief", "Brief")
	f.place(brief, "systems/hydraulics", "link_chunks")
	bare := f.doc("/kb/bare", "Report")
	proposed := f.doc("/kb/proposed", "Report")
	f.place(proposed, "topics/reporting", "propose_statement")
	drawing := f.doc("/kb/drawing", "Drawing")
	f.doc("/kb/untyped", "")
	f.doc("/kb/_annotation", "Annotation")
	want := map[string][]string{
		"topics":  sortedIDs(brief, bare, proposed),           // Report and its subclass Brief
		"systems": sortedIDs(placed, bare, proposed, drawing), // every document class
	}
	counts := f.unplaced(f.reader)
	for scheme, ids := range want {
		out := schemeTree(t, d, f.reader, SchemeTreeRequest{Scheme: scheme, Node: SchemeTreeUnplaced})
		if got := treeDocIDs(out.Documents); !reflect.DeepEqual(got, ids) {
			t.Errorf("%s unplaced documents = %v, want %v", scheme, got, ids)
		}
		if out.Scheme.Unplaced != counts[scheme] || out.Node.Members != counts[scheme] || counts[scheme] != len(ids) {
			t.Errorf("%s unplaced: scheme %d, node %d, describe_ontology %d; want all %d", scheme, out.Scheme.Unplaced, out.Node.Members, counts[scheme], len(ids))
		}
		for _, r := range out.Documents {
			if r.Placement != nil || len(r.Also) > 0 {
				t.Errorf("%s unplaced document %s carries placement %+v also %v", scheme, r.DocumentID, r.Placement, r.Also)
			}
		}
	}
}

// TestSchemeTree_HidesWhatTheCallerMayNotRead — a document the caller's rules deny is
// neither counted nor listed anywhere in the tree.
func TestSchemeTree_HidesWhatTheCallerMayNotRead(t *testing.T) {
	d, base, _ := documentFixture(t)
	k := newCountsCorpus(t, d, base)
	denyB := tools.UpdateRunPolicy(k.f.reader, func(rp *tools.RunPolicy) {
		rp.ACL = aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"document:tenant:/kb/b"}})
	})
	out := schemeTree(t, d, denyB, SchemeTreeRequest{Scheme: "topics", Node: "topics/risk-management/outsourcing"})
	if out.Node.Members != 1 || !reflect.DeepEqual(treeDocIDs(out.Documents), []string{k.a}) {
		t.Errorf("deny /kb/b: outsourcing = %+v listing %v, want members 1 listing only a", out.Node, treeDocIDs(out.Documents))
	}
	if out.Scheme.Members != 2 {
		t.Errorf("deny /kb/b: scheme members = %d, want 2", out.Scheme.Members)
	}

	if _, err := d.SchemeTree(k.f.unreader, SchemeTreeRequest{Scheme: "topics"}); !errors.Is(err, ErrSchemeTreeForbidden) {
		t.Errorf("a caller denied the ontology document: err = %v, want ErrSchemeTreeForbidden", err)
	}
}

// TestSchemeTree_PagesByDocumentID — a node's documents come in id order, a page at a
// time, and the pages together are the whole list once.
func TestSchemeTree_PagesByDocumentID(t *testing.T) {
	d, base, _ := documentFixture(t)
	k := newCountsCorpus(t, d, base)
	var got []string
	after := ""
	for i := 0; i < 5; i++ {
		page := schemeTree(t, d, k.f.reader, SchemeTreeRequest{Scheme: "topics", Node: "topics/risk-management", Limit: 1, After: after})
		got = append(got, treeDocIDs(page.Documents)...)
		if page.NextCursor == "" {
			break
		}
		after = page.NextCursor
	}
	if want := sortedIDs(k.a, k.c); !reflect.DeepEqual(got, want) {
		t.Errorf("paged documents = %v, want %v", got, want)
	}
}

// TestSchemeTree_UnplacedPages — the unplaced node pages by document id as a concept's
// documents do.
func TestSchemeTree_UnplacedPages(t *testing.T) {
	d, base, _ := documentFixture(t)
	f := newMemberFixture(t, d, base)
	want := sortedIDs(f.doc("/kb/r1", "Report"), f.doc("/kb/r2", "Report"), f.doc("/kb/r3", "Report"))
	var got []string
	after := ""
	for i := 0; i < 5; i++ {
		page := schemeTree(t, d, f.reader, SchemeTreeRequest{Scheme: "topics", Node: SchemeTreeUnplaced, Limit: 2, After: after})
		got = append(got, treeDocIDs(page.Documents)...)
		if page.NextCursor == "" {
			break
		}
		after = page.NextCursor
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("paged unplaced = %v, want %v", got, want)
	}
}

// TestSchemeTree_ProposedPlacementsListedOnlyWhenAsked — a proposed placement is listed,
// marked, only with include_proposed, and never counted.
func TestSchemeTree_ProposedPlacementsListedOnlyWhenAsked(t *testing.T) {
	d, base, _ := documentFixture(t)
	k := newCountsCorpus(t, d, base)
	proposed := k.typedDoc("/kb/proposed", "Provision")
	k.f.link("propose_statement", k.f.chunk("tenant", proposed), k.rm, "subject")

	plain := schemeTree(t, d, k.f.reader, SchemeTreeRequest{Scheme: "topics", Node: "topics/risk-management"})
	for _, id := range treeDocIDs(plain.Documents) {
		if id == proposed {
			t.Error("without include_proposed, the proposed document is listed")
		}
	}
	with := schemeTree(t, d, k.f.reader, SchemeTreeRequest{Scheme: "topics", Node: "topics/risk-management", IncludeProposed: true})
	found := false
	for _, r := range with.Documents {
		if r.DocumentID == proposed {
			found = true
			if r.Placement == nil || r.Placement.Status != edgeStatusProposed {
				t.Errorf("proposed document's placement = %+v, want status proposed", r.Placement)
			}
		}
	}
	if !found {
		t.Errorf("include_proposed: documents %v lack the proposed one", treeDocIDs(with.Documents))
	}
	if with.Node.Members != plain.Node.Members || with.Node.DirectMembers != plain.Node.DirectMembers {
		t.Errorf("include_proposed changed the counts: %+v vs %+v", with.Node, plain.Node)
	}
}

// TestSchemeTree_Refusals — an unknown scheme, an unknown node and a limit out of range
// are refused with their own errors.
func TestSchemeTree_Refusals(t *testing.T) {
	d, base, _ := documentFixture(t)
	k := newCountsCorpus(t, d, base)
	for _, tc := range []struct {
		req  SchemeTreeRequest
		want error
	}{
		{SchemeTreeRequest{Scheme: "nope"}, ErrSchemeNotInForce},
		{SchemeTreeRequest{Scheme: "topics", Node: "topics/nope"}, ErrSchemeTreeNodeNotFound},
		{SchemeTreeRequest{Scheme: "topics", Node: k.law}, ErrSchemeTreeNodeNotFound}, // a concept of another scheme
		{SchemeTreeRequest{Scheme: "topics", Limit: 501}, ErrSchemeTreeLimit},
		{SchemeTreeRequest{Scheme: "topics", Limit: -1}, ErrSchemeTreeLimit},
	} {
		if _, err := d.SchemeTree(k.f.reader, tc.req); !errors.Is(err, tc.want) {
			t.Errorf("%+v: err = %v, want %v", tc.req, err, tc.want)
		}
	}
}

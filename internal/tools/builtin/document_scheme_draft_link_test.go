package builtin

// RFC HU P6 PR3 — a whole-scheme proposal linked back to the op=cluster draft it was
// drawn from: checked when filed and again on accept, kept on the accepted entries.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// draftLinkOntologyMD is schemesOntologyMD with a Lenses section: plain and wide are
// in force, thin (one anchor) is not.
const draftLinkOntologyMD = schemesOntologyMD + "\n" +
	"## Lenses\n@section lenses\n\n" +
	"### plain\n@kind raw\n\n" +
	"### wide\n@kind raw\n\n" +
	"### thin\n@kind subspace\n@anchors only one\n"

// testDraft is a draft as op=cluster leaves one: a document under /taxonomies/.drafts
// and a taxonomy_draft_clusters row per cluster chunk.
type testDraft struct {
	path, docID string
	clusters    []string
}

// writeTestDraft writes a draft named name of n clusters in lens, as the operator.
// Clustering needs stored vectors, which this tier does not keep, so the document and
// its rows are written directly, in op=cluster's shape.
func writeTestDraft(t *testing.T, d *Document, opCtx context.Context, name, lens string, n int) testDraft {
	t.Helper()
	path := clusterDraftsPath + "/" + name
	out, r := docExec(t, d, opCtx, fmt.Sprintf(`{"op":"create_document","scope":"tenant","title":%q,"path":%q}`, name, path))
	if r.IsError {
		t.Fatalf("create the draft: %s", refusalText(r))
	}
	dr := testDraft{path: path, docID: out["document_id"].(string)}
	key := mustTenantKey(t, d, opCtx)
	for i := 0; i < n; i++ {
		c, r := docExec(t, d, opCtx, fmt.Sprintf(`{"op":"create_chunk","scope":"tenant","document_id":%q,"title":"cluster %d"}`, dr.docID, i))
		if r.IsError {
			t.Fatalf("create a cluster chunk: %s", refusalText(r))
		}
		id := c["id"].(string)
		if err := d.exec(opCtx, key, `INSERT INTO taxonomy_draft_clusters
			(chunk_id, document_id, lens, lens_version, embed_model, centroid, members, computed_at)
			VALUES (?, ?, ?, 1, 'test', ?, '[]', 1)`, id, dr.docID, lens, []byte{0, 0, 0, 0}); err != nil {
			t.Fatalf("insert a draft row: %v", err)
		}
		dr.clusters = append(dr.clusters, id)
	}
	return dr
}

// draftLinkedProposal is a propose_entity call for a generated scheme drawn from dr:
// header overrides are merged over {origin generated, lens, draft}.
func draftLinkedProposal(lens, draft string, header map[string]any, concepts []map[string]any) string {
	h := map[string]any{"origin": memrank.SchemeOriginGenerated, "lens": lens, "draft": draft}
	for k, v := range header {
		if v == nil {
			delete(h, k)
		} else {
			h[k] = v
		}
	}
	raw, _ := json.Marshal(map[string]any{"op": "propose_entity", "section": "schemes", "name": "Stances",
		"body": "Drawn from a draft.", "header": h, "concepts": concepts})
	return string(raw)
}

func twoClusterConcepts(dr testDraft) []map[string]any {
	return []map[string]any{
		{"name": "For", "cluster": dr.clusters[0], "children": []map[string]any{{"name": "Strongly for", "cluster": dr.clusters[1]}}},
		{"name": "Undrawn"},
	}
}

// TestProposeScheme_DraftLinkAcceptWritesLensAndKeepsLink: a generated scheme naming
// its draft, lens and clusters is filed; accepting it writes @lens and keeps the draft
// link on the scheme entry and each concept's cluster on the concept, as fields.
func TestProposeScheme_DraftLinkAcceptWritesLensAndKeepsLink(t *testing.T) {
	d, opCtx, agentCtx := schemeProposalFixture(t, draftLinkOntologyMD)
	// The accept starts the placements job (document_scheme_placements_job_test.go);
	// its worker is not run here, so it cannot outlive the test.
	d.runBackground = func(context.Context, string, func()) {}
	dr := writeTestDraft(t, d, opCtx, "plain-1", "plain", 2)
	out, r := docExec(t, d, agentCtx, draftLinkedProposal("plain", dr.path, nil, twoClusterConcepts(dr)))
	if r.IsError {
		t.Fatalf("propose: %s", refusalText(r))
	}
	schemeID := out["chunk_id"].(string)
	if p := schemeProposalNamed(readOntologyNow(t, d, opCtx), "Stances"); p == nil || p.Scheme.Header.Draft != dr.path ||
		p.Scheme.Header.Lens != "plain" {
		t.Fatalf("the reviewer's view lacks the link: %#v", p)
	}
	ids := proposalChunkIDs(t, d, opCtx, schemeID)
	handled, rep, err := d.AcceptSchemeProposal(opCtx, "tenant", schemeID, nil)
	if !handled || err != nil || rep.Concepts != 3 {
		t.Fatalf("accept = %v %#v %v", handled, rep, err)
	}
	read := readOntologyNow(t, d, opCtx)
	s := schemeNamed(read, "Stances")
	if s == nil || s.Lens != "plain" || s.Origin != memrank.SchemeOriginGenerated || len(s.Issues) != 0 {
		t.Fatalf("scheme in force = %#v", s)
	}
	key := mustTenantKey(t, d, opCtx)
	fieldsOf := func(id string) map[string]json.RawMessage {
		b, err := d.readBody(opCtx, "tenant", key, id)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]json.RawMessage{}
		_ = json.Unmarshal(b.Fields, &m)
		return m
	}
	var link schemeDraftLink
	f := fieldsOf(schemeID)
	if err := json.Unmarshal(f[schemeDraftLinkField], &link); err != nil || link.Path != dr.path || link.DocumentID != dr.docID {
		t.Errorf("draft_link = %s (%v), want %s / %s", f[schemeDraftLinkField], err, dr.path, dr.docID)
	}
	if _, ok := f[schemeProposalField]; ok {
		t.Error("the proposal mark stayed on the accepted scheme")
	}
	for name, want := range map[string]string{"For": dr.clusters[0], "Strongly for": dr.clusters[1], "Undrawn": ""} {
		var got string
		if raw, ok := fieldsOf(ids[name])[conceptDraftClusterField]; ok {
			_ = json.Unmarshal(raw, &got)
		}
		if got != want {
			t.Errorf("%s: draft_cluster = %q, want %q", name, got, want)
		}
	}
}

// TestProposeScheme_DraftLinkRefusals: each broken link is refused when filed, as a
// validation error with a fix, and nothing is filed.
func TestProposeScheme_DraftLinkRefusals(t *testing.T) {
	d, opCtx, agentCtx := schemeProposalFixture(t, draftLinkOntologyMD)
	dr := writeTestDraft(t, d, opCtx, "plain-1", "plain", 2)
	other := writeTestDraft(t, d, opCtx, "plain-2", "plain", 1)
	notDraft, r := docExec(t, d, opCtx, `{"op":"create_document","scope":"tenant","title":"memo","path":"/documents/memo"}`)
	if r.IsError {
		t.Fatal(refusalText(r))
	}
	_ = notDraft
	empty := clusterDraftsPath + "/empty"
	if _, r := docExec(t, d, opCtx, `{"op":"create_document","scope":"tenant","title":"empty","path":"`+empty+`"}`); r.IsError {
		t.Fatal(refusalText(r))
	}
	cases := []struct {
		name, want string
		call       string
	}{
		{"cluster without draft", "names no draft",
			draftLinkedProposal("plain", "", map[string]any{"draft": nil}, twoClusterConcepts(dr))},
		{"draft without cluster", "no concept names a cluster",
			draftLinkedProposal("plain", dr.path, nil, []map[string]any{{"name": "For"}})},
		{"not generated", "origin",
			draftLinkedProposal("plain", dr.path, map[string]any{"origin": "declared"}, twoClusterConcepts(dr))},
		{"a cluster named twice", "both name the cluster",
			draftLinkedProposal("plain", dr.path, nil, []map[string]any{{"name": "A", "cluster": dr.clusters[0]}, {"name": "B", "cluster": dr.clusters[0]}})},
		{"not under the drafts folder", "not a draft's path",
			draftLinkedProposal("plain", "/documents/memo", nil, twoClusterConcepts(dr))},
		{"no draft at the path", "no draft at",
			draftLinkedProposal("plain", clusterDraftsPath+"/missing", nil, twoClusterConcepts(dr))},
		{"a document with no clusters", "holds no clusters",
			draftLinkedProposal("plain", empty, nil, twoClusterConcepts(dr))},
		{"a cluster of another draft", "is not a cluster of the draft",
			draftLinkedProposal("plain", dr.path, nil, []map[string]any{{"name": "A", "cluster": other.clusters[0]}})},
		{"a lens not the draft's", "is not the lens",
			draftLinkedProposal("wide", dr.path, nil, twoClusterConcepts(dr))},
		{"no lens with a draft", "is not the lens",
			draftLinkedProposal("", dr.path, map[string]any{"lens": nil}, twoClusterConcepts(dr))},
		{"a lens not in force", "not in force",
			draftLinkedProposal("thin", "", map[string]any{"draft": nil}, []map[string]any{{"name": "A"}})},
		{"no such lens", "is not a lens",
			draftLinkedProposal("nowhere", "", map[string]any{"draft": nil}, []map[string]any{{"name": "A"}})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, r := docExec(t, d, agentCtx, c.call)
			if !r.IsError || r.Error == nil || r.Error.Category != tools.CategoryValidation || r.Error.Description == "" {
				t.Fatalf("result = %+v, want a validation error with a fix", r)
			}
			if !strings.Contains(r.Text, c.want) {
				t.Errorf("refusal %q does not say %q", r.Text, c.want)
			}
			if p := schemeProposalNamed(readOntologyNow(t, d, opCtx), "Stances"); p != nil {
				t.Errorf("a refused proposal was filed: %#v", p)
			}
		})
	}
}

// TestAcceptSchemeProposal_DraftDeletedSinceFilingRefusesWritingNothing: the link is
// checked again on accept, so a draft deleted after filing refuses the accept before
// anything is written; the proposal stays open.
func TestAcceptSchemeProposal_DraftDeletedSinceFilingRefusesWritingNothing(t *testing.T) {
	d, opCtx, agentCtx := schemeProposalFixture(t, draftLinkOntologyMD)
	dr := writeTestDraft(t, d, opCtx, "plain-1", "plain", 2)
	out, r := docExec(t, d, agentCtx, draftLinkedProposal("plain", dr.path, nil, twoClusterConcepts(dr)))
	if r.IsError {
		t.Fatalf("propose: %s", refusalText(r))
	}
	schemeID := out["chunk_id"].(string)
	before := readOntologyNow(t, d, opCtx)
	if _, r := docExec(t, d, opCtx, `{"op":"delete_document","scope":"tenant","id":"`+dr.docID+`"}`); r.IsError {
		t.Fatalf("delete the draft: %s", refusalText(r))
	}
	handled, _, err := d.AcceptSchemeProposal(opCtx, "tenant", schemeID, nil)
	if !handled || !errors.Is(err, ErrSchemeProposalInvalid) || !strings.Contains(err.Error(), "no draft at") {
		t.Fatalf("accept = %v, %v; want a refusal naming the missing draft", handled, err)
	}
	after := readOntologyNow(t, d, opCtx)
	if schemeNamed(after, "Stances") != nil {
		t.Error("the scheme is in force after a refused accept")
	}
	if p := schemeProposalNamed(after, "Stances"); p == nil || p.Status != memrank.OntologyStatusProposed {
		t.Errorf("the proposal is no longer open: %#v", p)
	}
	if after.SectionChunks[memrank.SectionSchemes] != before.SectionChunks[memrank.SectionSchemes] || len(after.Schemes) != len(before.Schemes) {
		t.Error("the refused accept changed the schemes in force")
	}
}

// TestAcceptSchemeProposal_LensRetiredSinceFilingRefuses: @lens is checked against the
// lenses in force again on accept.
func TestAcceptSchemeProposal_LensRetiredSinceFilingRefuses(t *testing.T) {
	d, opCtx, agentCtx := schemeProposalFixture(t, draftLinkOntologyMD)
	out, r := docExec(t, d, agentCtx, draftLinkedProposal("wide", "", map[string]any{"draft": nil}, []map[string]any{{"name": "A"}}))
	if r.IsError {
		t.Fatalf("propose: %s", refusalText(r))
	}
	read := readOntologyNow(t, d, opCtx)
	var wide string
	for _, l := range read.Lenses {
		if l.Name == "wide" {
			wide = l.ChunkID
		}
	}
	g, _ := docExec(t, d, opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+wide+`"}`)
	// An anchor on a raw lens is an issue: the lens goes out of force.
	if _, r := docExec(t, d, opCtx, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"revision":%d,"body":"@kind raw\n@anchors a\n"}`,
		wide, int(g["revision"].(float64)))); r.IsError {
		t.Fatalf("take the lens out of force: %s", refusalText(r))
	}
	handled, _, err := d.AcceptSchemeProposal(opCtx, "tenant", out["chunk_id"].(string), nil)
	if !handled || !errors.Is(err, ErrSchemeProposalInvalid) || !strings.Contains(err.Error(), "not in force") {
		t.Fatalf("accept = %v, %v; want a refusal", handled, err)
	}
}

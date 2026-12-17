package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// RFC HU P5 — Document op=cluster, on the P4 lens fixture (document_node_stats_lens_test.go):
// four memos and four letters under /form that differ by SUBJECT in raw space and by
// FORM in the shape lens, plus a raw lens, plain.

const clusterLensesMD = lensStatsOntologyMD + "\n### plain\n@kind raw\n"

// clusterForm is the form corpus clustered with three-member clusters allowed.
const clusterForm = `"op":"cluster","scope":"tenant","under_path":"/form","min_size":3`

// newClusterCorpus is the lens fixture with the plain lens; fitted fits the shape
// lens's basis (a full node_stats compute) first.
func newClusterCorpus(t *testing.T, fitted bool) (*Document, *lensStatsCorpus) {
	t.Helper()
	d, k := newLensStatsCorpus(t, clusterLensesMD, false)
	if fitted {
		if s := lensStatus(t, nodeStatsRun(t, d, k.f.operator, computeAll), "shape"); s.Status != "fitted" {
			t.Fatalf("shape = %+v, want fitted", s)
		}
	}
	return d, k
}

// clusterCall runs op=cluster as ctx with the extra arguments and decodes it.
func clusterCall(t *testing.T, d *Document, ctx context.Context, extra string) ClusterReport {
	t.Helper()
	_, res := docExec(t, d, ctx, "{"+clusterForm+","+extra+"}")
	if res.IsError {
		t.Fatalf("cluster %s: %s", extra, res.Text)
	}
	var out ClusterReport
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("decode: %v\n%s", err, res.Text)
	}
	return out
}

// drafts is the documents named under /taxonomies/.drafts.
func drafts(t *testing.T, d *Document, ctx context.Context) []string {
	t.Helper()
	key, _, err := d.ontologyTenantKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := d.documentsUnderPath(ctx, key, clusterDraftsPath)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// draftRows counts the side table's rows of document doc.
func draftRows(t *testing.T, d *Document, ctx context.Context, doc string) int {
	t.Helper()
	key, _, err := d.ontologyTenantKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.query(ctx, key, `SELECT count(*) FROM taxonomy_draft_clusters WHERE document_id = ?`, doc)
	if err != nil {
		t.Fatal(err)
	}
	return asInt(res.Rows[0][0])
}

// formAgreement is the agreement of the level-1 clusters with the form scheme.
func formAgreement(t *testing.T, rep ClusterReport) clusterAgreement {
	t.Helper()
	if rep.Overall == nil {
		t.Fatalf("no overall figures: %+v", rep)
	}
	for _, a := range rep.Overall.Agreement {
		if a.Scheme == "form" {
			return a
		}
	}
	t.Fatalf("no agreement with form in %+v", rep.Overall.Agreement)
	return clusterAgreement{}
}

// pure reports whether every level-1 cluster holds only memos or only letters.
func (k *lensStatsCorpus) pure(rep ClusterReport) bool {
	for _, c := range rep.Clusters {
		memo := slices.Contains(k.memos, c.Exemplars[0].DocumentID)
		for _, e := range c.Exemplars {
			if slices.Contains(k.memos, e.DocumentID) != memo {
				return false
			}
		}
	}
	return true
}

// TestCluster_FormLensSeparatesWhatRawSpaceGroupsBySubject: in raw space the form
// corpus clusters by subject, each cluster holding memos and letters alike; in the
// shape lens it clusters by form, the clusters agreeing with the form scheme exactly.
// A dry run writes nothing.
func TestCluster_FormLensSeparatesWhatRawSpaceGroupsBySubject(t *testing.T) {
	d, k := newClusterCorpus(t, true)

	raw := clusterCall(t, d, k.f.operator, `"lens":"plain","dry_run":true`)
	if !raw.Vectors || raw.Corpus != 8 || raw.Clustered != 8 || len(raw.Clusters) != 2 {
		t.Fatalf("raw = corpus %d clustered %d clusters %d (%s); want 8, 8 and 2", raw.Corpus, raw.Clustered, len(raw.Clusters), raw.Note)
	}
	if k.pure(raw) {
		t.Errorf("raw clusters %+v are each of one form; the fixture means them grouped by subject", raw.Clusters)
	}
	if a := formAgreement(t, raw); a.ARI == nil || *a.ARI > 0.5 {
		t.Errorf("raw agreement with form = %+v, want well below 1", a)
	}

	lensed := clusterCall(t, d, k.f.operator, `"lens":"shape","dry_run":true`)
	if lensed.LensVersion != 1 || len(lensed.Clusters) != 2 || !k.pure(lensed) {
		t.Fatalf("shape = v%d, clusters %+v; want two clusters, one per form", lensed.LensVersion, lensed.Clusters)
	}
	if a := formAgreement(t, lensed); a.ARI == nil || *a.ARI != 1 || a.Compared != 8 {
		t.Errorf("shape agreement with form = %+v, want ARI 1 over 8", a)
	}
	for _, c := range lensed.Clusters {
		if c.Size != 4 || c.Stability < 0.99 || len(c.Exemplars) != 4 || c.Name == "" || len(c.Overlap) == 0 {
			t.Errorf("cluster %+v; want size 4, stable, 4 exemplars, a name and its overlap", c)
		}
	}
	if lensed.Overall.Coverage != 1 || lensed.Draft != nil {
		t.Errorf("coverage %v, draft %+v; want 1 and none (dry run)", lensed.Overall.Coverage, lensed.Draft)
	}
	if got := drafts(t, d, k.f.operator); len(got) != 0 {
		t.Errorf("a dry run wrote drafts %v", got)
	}
}

// TestCluster_LensWithoutBasisIsRefusedAndWritesNothing: before any fit the shape
// lens has no basis; the call is refused lens_unavailable and writes no draft.
func TestCluster_LensWithoutBasisIsRefusedAndWritesNothing(t *testing.T) {
	d, k := newClusterCorpus(t, false)
	_, res := docExec(t, d, k.f.operator, "{"+clusterForm+`,"lens":"shape"}`)
	if !res.IsError || !strings.Contains(res.Text, "lens_unavailable: shape") {
		t.Fatalf("cluster in an unfitted lens = %s, want lens_unavailable", res.Text)
	}
	_, res = docExec(t, d, k.f.operator, "{"+clusterForm+`,"lens":"nosuch"}`)
	if !res.IsError || !strings.Contains(res.Text, "lens_unavailable: nosuch") {
		t.Errorf("cluster in an undeclared lens = %s, want lens_unavailable", res.Text)
	}
	if got := drafts(t, d, k.f.operator); len(got) != 0 {
		t.Errorf("a refused call wrote drafts %v", got)
	}
}

// TestCluster_WithoutVectorsAnswersVectorsFalseAndWritesNothing: a store that keeps
// no vectors (SQLite, no embedder) clusters nothing and says why.
func TestCluster_WithoutVectorsAnswersVectorsFalseAndWritesNothing(t *testing.T) {
	d, base, _ := documentFixture(t)
	op := installTenantOntology(t, d, base, clusterLensesMD, memrank.OntologyConfirmedStatus)
	_, res := docExec(t, d, op, `{"op":"cluster","scope":"tenant","lens":"plain"}`)
	if res.IsError {
		t.Fatalf("cluster without vectors: %s", res.Text)
	}
	var rep ClusterReport
	if err := json.Unmarshal([]byte(res.Text), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Vectors || rep.Note == "" || rep.Draft != nil {
		t.Errorf("answer = %+v, want vectors false with a note and no draft", rep)
	}
	if got := drafts(t, d, op); len(got) != 0 {
		t.Errorf("wrote drafts %v", got)
	}
}

// TestCluster_DraftIsWrittenUnderTaxonomiesDrafts: the draft is a document at
// /taxonomies/.drafts/<name>, one chunk per cluster with a side row each, listed by
// ls /taxonomies; the same name again is refused draft_exists.
func TestCluster_DraftIsWrittenUnderTaxonomiesDrafts(t *testing.T) {
	d, k := newClusterCorpus(t, true)
	rep := clusterCall(t, d, k.f.operator, `"lens":"shape","name":"form-shape"`)
	if rep.Draft == nil || rep.Draft.Path != clusterDraftsPath+"/form-shape" || rep.Draft.Chunks != 2 {
		t.Fatalf("draft = %+v, want two chunks at %s/form-shape", rep.Draft, clusterDraftsPath)
	}
	for _, c := range rep.Clusters {
		if c.ChunkID == "" {
			t.Errorf("cluster %s has no chunk id", c.Key)
		}
	}
	if n := draftRows(t, d, k.f.operator, rep.Draft.DocumentID); n != 2 {
		t.Errorf("side rows = %d, want 2", n)
	}
	out, res := docExec(t, d, k.f.operator, fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, rep.Clusters[0].ChunkID))
	if res.IsError || !strings.Contains(fmt.Sprint(out["body"]), "loom:doc/") {
		t.Errorf("cluster chunk = %s, want its exemplars in the body", res.Text)
	}

	p := &Path{Store: d.Store, Taxonomies: d, Documents: d}
	ls, res := pathExec(t, p, k.f.operator, `{"op":"ls","scope":"tenant","path":"/taxonomies"}`)
	if res.IsError || !strings.Contains(fmt.Sprint(ls["entries"]), ".drafts") {
		t.Errorf("ls /taxonomies = %s, want .drafts listed", res.Text)
	}

	_, res = docExec(t, d, k.f.operator, "{"+clusterForm+`,"lens":"shape","name":"form-shape"}`)
	if !res.IsError || !strings.Contains(res.Text, "draft_exists") {
		t.Errorf("the same name again = %s, want draft_exists", res.Text)
	}
	if got := drafts(t, d, k.f.operator); len(got) != 1 {
		t.Errorf("drafts = %v, want the one", got)
	}
}

// TestCluster_DraftRootRecordsTheRun: the draft's root carries the lens, its basis
// version, the embed model and the inputs in its fields.
func TestCluster_DraftRootRecordsTheRun(t *testing.T) {
	d, k := newClusterCorpus(t, true)
	rep := clusterCall(t, d, k.f.operator, `"lens":"shape","name":"root"`)
	out, _ := docExec(t, d, k.f.operator, fmt.Sprintf(`{"op":"get_document","scope":"tenant","id":%q}`, rep.Draft.DocumentID))
	root, res := docExec(t, d, k.f.operator, fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, out["root_chunk_id"]))
	f, _ := root["fields"].(map[string]any)
	if res.IsError || f["lens"] != "shape" || f["lens_version"] != float64(1) || f["embed_model"] == nil || f["inputs"] == nil {
		t.Errorf("root fields = %v (%s), want the lens, its version, the embed model and the inputs", f, res.Text)
	}
}

// TestCluster_DraftsAreNeverClustered: a draft, even one carrying an annotation
// vector, is no document of the corpus.
func TestCluster_DraftsAreNeverClustered(t *testing.T) {
	d, k := newClusterCorpus(t, true)
	all := `"op":"cluster","scope":"tenant","lens":"plain","min_size":3`
	_, res := docExec(t, d, k.f.operator, "{"+all+`,"dry_run":true}`)
	var before ClusterReport
	if err := json.Unmarshal([]byte(res.Text), &before); err != nil || res.IsError {
		t.Fatalf("before: %s", res.Text)
	}
	rep := clusterCall(t, d, k.f.operator, `"lens":"shape","name":"d1"`)
	out, _ := docExec(t, d, k.f.operator, fmt.Sprintf(`{"op":"get_document","scope":"tenant","id":%q}`, rep.Draft.DocumentID))
	k.docs[rep.Draft.DocumentID] = out["root_chunk_id"].(string)
	k.annotate(t, rep.Draft.DocumentID, "memo text", []float32{1, 0.1, 0, 0})
	_, res = docExec(t, d, k.f.operator, "{"+all+`,"dry_run":true}`)
	var after ClusterReport
	if err := json.Unmarshal([]byte(res.Text), &after); err != nil || res.IsError {
		t.Fatalf("after: %s", res.Text)
	}
	if after.Corpus != before.Corpus || after.Clustered != before.Clustered {
		t.Errorf("corpus %d/%d after the draft, %d/%d before; a draft must not count", after.Corpus, after.Clustered, before.Corpus, before.Clustered)
	}
}

// TestCluster_RestrictedDocumentIsInNoFigure: a document some member may not read is
// neither counted nor clustered nor an exemplar.
func TestCluster_RestrictedDocumentIsInNoFigure(t *testing.T) {
	d, k := newClusterCorpus(t, true)
	restrictForSome(t, d, "/form/memo0")
	rep := clusterCall(t, d, k.f.operator, `"lens":"shape","dry_run":true`)
	if rep.Corpus != 7 || rep.Clustered != 7 {
		t.Errorf("corpus %d clustered %d, want 7 and 7", rep.Corpus, rep.Clustered)
	}
	if strings.Contains(clusterJSON(t, rep), k.memos[0]) {
		t.Errorf("the restricted memo %s appears in the answer", k.memos[0])
	}
}

// TestCluster_MetadataOnlyAnnotationIsCountedSkipped: a metadata-only document is
// counted in skipped and never clustered.
func TestCluster_MetadataOnlyAnnotationIsCountedSkipped(t *testing.T) {
	d, k := newClusterCorpus(t, true)
	key, _, err := d.ontologyTenantKey(k.f.operator)
	if err != nil {
		t.Fatal(err)
	}
	if !d.tableHasColumn(k.f.operator, key, "chunk_annotations", "tier") {
		if err := d.exec(k.f.operator, key, `ALTER TABLE chunk_annotations ADD COLUMN tier TEXT`); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.exec(k.f.operator, key, `UPDATE chunk_annotations SET tier = 'metadata' WHERE chunk_id = ? AND level = ?`,
		k.docs[k.memos[0]], annotationLevelDocument); err != nil {
		t.Fatal(err)
	}
	rep := clusterCall(t, d, k.f.operator, `"lens":"plain","dry_run":true`)
	if rep.Corpus != 8 || rep.Clustered != 7 || rep.Skipped.MetadataOnly != 1 {
		t.Errorf("corpus %d clustered %d skipped %+v; want 8, 7 and one metadata_only", rep.Corpus, rep.Clustered, rep.Skipped)
	}
}

// TestCluster_CompareWithTheSameLensAndSeedGivesARIOne: a draft compared with the
// same clustering again agrees exactly.
func TestCluster_CompareWithTheSameLensAndSeedGivesARIOne(t *testing.T) {
	d, k := newClusterCorpus(t, true)
	clusterCall(t, d, k.f.operator, `"lens":"shape","name":"a","seed":7`)
	rep := clusterCall(t, d, k.f.operator, `"lens":"shape","seed":7,"dry_run":true,"compare_drafts":["/taxonomies/.drafts/a"]`)
	if len(rep.Overall.Compare) != 1 {
		t.Fatalf("compare = %+v, want one", rep.Overall.Compare)
	}
	if c := rep.Overall.Compare[0]; c.ARI == nil || *c.ARI != 1 || c.Compared != 8 || c.OnlyHere != 0 || c.OnlyThere != 0 {
		t.Errorf("compare = %+v, want ARI 1 over 8", c)
	}
	_, res := docExec(t, d, k.f.operator, "{"+clusterForm+`,"lens":"shape","dry_run":true,"compare_drafts":["/taxonomies/.drafts/none"]}`)
	if !res.IsError || !strings.Contains(res.Text, "no draft at") {
		t.Errorf("compare with a missing draft = %s, want refused", res.Text)
	}
}

// TestCluster_CallerNotPermittedIsRefused: a plain reader (no operator, no
// statement_methods) and a call outside the tenant scope are refused.
func TestCluster_CallerNotPermittedIsRefused(t *testing.T) {
	d, k := newClusterCorpus(t, true)
	_, res := docExec(t, d, k.f.reader, "{"+clusterForm+`,"lens":"plain"}`)
	if !res.IsError || !strings.Contains(res.Text, "permission") {
		t.Errorf("a reader's cluster = %s, want refused", res.Text)
	}
	_, res = docExec(t, d, k.f.operator, `{"op":"cluster","scope":"user","lens":"plain"}`)
	if !res.IsError || !strings.Contains(res.Text, "scope must be tenant") {
		t.Errorf("a user-scope cluster = %s, want refused", res.Text)
	}
	if got := drafts(t, d, k.f.operator); len(got) != 0 {
		t.Errorf("refused calls wrote drafts %v", got)
	}
}

// TestCluster_FailedChunkWriteLeavesNoDraft: a chunk write that fails part-way
// removes the draft and its side rows, and the name is free again.
func TestCluster_FailedChunkWriteLeavesNoDraft(t *testing.T) {
	d, k := newClusterCorpus(t, true)
	d.beforeClusterDraftChunk = func(written int) error {
		if written == 1 {
			return errors.New("injected chunk fault")
		}
		return nil
	}
	_, res := docExec(t, d, k.f.operator, "{"+clusterForm+`,"lens":"shape","name":"broken"}`)
	if !res.IsError || !strings.Contains(res.Text, "draft_incomplete") {
		t.Fatalf("cluster with a failing chunk write = %s, want draft_incomplete", res.Text)
	}
	if got := drafts(t, d, k.f.operator); len(got) != 0 {
		t.Errorf("a failed draft left documents %v", got)
	}
	key, _, err := d.ontologyTenantKey(k.f.operator)
	if err != nil {
		t.Fatal(err)
	}
	r, err := d.query(k.f.operator, key, `SELECT count(*) FROM taxonomy_draft_clusters`)
	if err != nil || asInt(r.Rows[0][0]) != 0 {
		t.Errorf("side rows left = %v (%v), want none", r.Rows, err)
	}
	d.beforeClusterDraftChunk = nil
	if rep := clusterCall(t, d, k.f.operator, `"lens":"shape","name":"broken"`); rep.Draft == nil {
		t.Errorf("the name was not free after the failure: %+v", rep)
	}
}

// TestCluster_SameNameRaceLeavesOneDraft: two calls with one draft name that both
// find it free (the second runs whole between the first's check and its create)
// do not both succeed. The second, which created first, keeps the name; the first
// fails draft_exists and leaves no document or side row behind.
func TestCluster_SameNameRaceLeavesOneDraft(t *testing.T) {
	d, k := newClusterCorpus(t, true)
	body := "{" + clusterForm + `,"lens":"shape","name":"raced"}`
	var inner ClusterReport
	ran := false
	d.beforeClusterDraftCreate = func() {
		if ran {
			return
		}
		ran = true
		_, res := docExec(t, d, k.f.operator, body)
		if res.IsError || json.Unmarshal([]byte(res.Text), &inner) != nil || inner.Draft == nil {
			t.Fatalf("the inner call = %s, want a draft", res.Text)
		}
	}
	_, res := docExec(t, d, k.f.operator, body)
	d.beforeClusterDraftCreate = nil
	if !res.IsError || !strings.Contains(res.Text, "draft_exists") {
		t.Fatalf("the outer call = %s, want draft_exists", res.Text)
	}
	got := drafts(t, d, k.f.operator)
	if len(got) != 1 || got[0] != inner.Draft.DocumentID {
		t.Errorf("drafts = %v, want only the inner call's %s", got, inner.Draft.DocumentID)
	}
	key, _, err := d.ontologyTenantKey(k.f.operator)
	if err != nil {
		t.Fatal(err)
	}
	// The losing call's document is gone, not left unnamed: one draft-tagged document.
	r, err := d.query(k.f.operator, key, `SELECT count(*) FROM documents d JOIN document_tags t ON t.document_id = d.id
		WHERE d.deleted_at IS NULL AND t.tag = ?`, clusterDraftTag)
	if err != nil || asInt(r.Rows[0][0]) != 1 {
		t.Errorf("draft-tagged documents = %v (%v), want only the inner call's", r.Rows, err)
	}
	r, err = d.query(k.f.operator, key, `SELECT count(DISTINCT document_id) FROM taxonomy_draft_clusters`)
	if err != nil || asInt(r.Rows[0][0]) != 1 {
		t.Errorf("side-row documents = %v (%v), want only the inner draft's", r.Rows, err)
	}
	if n := draftRows(t, d, k.f.operator, inner.Draft.DocumentID); n != len(inner.Clusters) {
		t.Errorf("inner draft's side rows = %d, want %d", n, len(inner.Clusters))
	}
}

// TestCluster_DraftRoundTripsOnBothTiers: on both SQL Memory tiers a draft's side
// rows are written (the centroid as BLOB or BYTEA) and read back by compare_drafts.
func TestCluster_DraftRoundTripsOnBothTiers(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		k := newLensStatsCorpusOn(t, d, ctx, clusterLensesMD, false)
		body := "{" + clusterForm + `,"lens":"plain"`
		_, res := docExec(t, d, k.f.operator, body+`,"name":"tiers"}`)
		var rep ClusterReport
		if res.IsError || json.Unmarshal([]byte(res.Text), &rep) != nil || rep.Draft == nil {
			t.Fatalf("cluster = %s, want a draft", res.Text)
		}
		if len(rep.Clusters) == 0 {
			t.Fatalf("no cluster kept on the form corpus: %s", res.Text)
		}
		if n := draftRows(t, d, k.f.operator, rep.Draft.DocumentID); n != len(rep.Clusters) {
			t.Errorf("side rows = %d, want %d", n, len(rep.Clusters))
		}
		_, res = docExec(t, d, k.f.operator, body+`,"dry_run":true,"compare_drafts":["/taxonomies/.drafts/tiers"]}`)
		var again ClusterReport
		if res.IsError || json.Unmarshal([]byte(res.Text), &again) != nil || len(again.Overall.Compare) != 1 {
			t.Fatalf("compare = %s", res.Text)
		}
		if c := again.Overall.Compare[0]; c.ARI == nil || *c.ARI != 1 || c.OnlyThere != 0 {
			t.Errorf("compare = %+v, want ARI 1 with nothing only there", c)
		}
	})
}

func clusterJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

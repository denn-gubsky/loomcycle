package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/memory/nodestats"
	"github.com/denn-gubsky/loomcycle/internal/projection"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HU P6 — Document op=cluster_edit, on op=cluster's form corpus. The plain lens
// is raw space, so a centroid can be checked against the fixture's own vectors: it
// clusters the eight documents by subject into two clusters of four.

const clusterEditDraft = clusterDraftsPath + "/plain"

// newPlainDraft clusters the form corpus in the plain lens into the draft "plain"
// and returns its level-1 clusters' chunk ids.
func newPlainDraft(t *testing.T) (*Document, *lensStatsCorpus, []string) {
	t.Helper()
	d, k := newClusterCorpus(t, false)
	rep := clusterCall(t, d, k.f.operator, `"lens":"plain","name":"plain"`)
	if rep.Draft == nil || len(rep.Clusters) != 2 {
		t.Fatalf("draft %+v with %d clusters; want two", rep.Draft, len(rep.Clusters))
	}
	return d, k, []string{rep.Clusters[0].ChunkID, rep.Clusters[1].ChunkID}
}

// clusterEditCall runs op=cluster_edit on the plain draft as ctx and decodes it.
func clusterEditCall(t *testing.T, d *Document, ctx context.Context, extra string) ClusterEditReport {
	t.Helper()
	res := clusterEditRaw(t, d, ctx, extra)
	if res.IsError {
		t.Fatalf("cluster_edit %s: %s", extra, res.Text)
	}
	var out ClusterEditReport
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("decode: %v\n%s", err, res.Text)
	}
	return out
}

func clusterEditRaw(t *testing.T, d *Document, ctx context.Context, extra string) tools.Result {
	t.Helper()
	_, res := docExec(t, d, ctx, fmt.Sprintf(`{"op":"cluster_edit","scope":"tenant","draft":%q,%s}`, clusterEditDraft, extra))
	return res
}

// draftRow is one side-table row as stored.
type draftRow struct {
	members  []draftMember
	centroid []float32
}

// draftRowsOf is the side table's rows of the plain draft, by chunk id.
func draftRowsOf(t *testing.T, d *Document, ctx context.Context) map[string]draftRow {
	t.Helper()
	key, _, err := d.ontologyTenantKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.query(ctx, key, `SELECT t.chunk_id, t.members, t.centroid FROM taxonomy_draft_clusters t
		JOIN documents doc ON doc.id = t.document_id WHERE doc.title = 'plain'`)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]draftRow{}
	for _, r := range res.Rows {
		ms, err := decodeDraftMembers(asStr(r[1]))
		if err != nil {
			t.Fatal(err)
		}
		b := asBytes(r[2])
		v, err := projection.DecodeFloat32s(b, len(b)/4)
		if err != nil {
			t.Fatal(err)
		}
		out[asStr(r[0])] = draftRow{members: ms, centroid: v}
	}
	return out
}

func ids(ms []draftMember) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}
	sort.Strings(out)
	return out
}

// chunkOf reads a chunk; ok is false when it is gone.
func chunkOf(t *testing.T, d *Document, ctx context.Context, id string) (map[string]any, bool) {
	t.Helper()
	out, res := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, id))
	if res.IsError {
		return nil, false
	}
	return out, true
}

func fieldsOf(t *testing.T, d *Document, ctx context.Context, id string) map[string]any {
	t.Helper()
	c, ok := chunkOf(t, d, ctx, id)
	if !ok {
		t.Fatalf("chunk %s is gone", id)
	}
	f, _ := c["fields"].(map[string]any)
	return f
}

// meanOf is the normalised mean of the unit vectors of docs (CentroidOf's rule,
// computed here from the fixture's own vectors).
func meanOf(k *lensStatsCorpus, docs []string) []float64 {
	var sum []float64
	for _, doc := range docs {
		v := k.vecs[doc]
		n := 0.0
		for _, x := range v {
			n += float64(x) * float64(x)
		}
		n = math.Sqrt(n)
		if sum == nil {
			sum = make([]float64, len(v))
		}
		for i, x := range v {
			sum[i] += float64(x) / n
		}
	}
	n := 0.0
	for _, x := range sum {
		n += x * x
	}
	n = math.Sqrt(n)
	for i := range sum {
		sum[i] /= n
	}
	return sum
}

// TestClusterEdit_MergeKeepsEveryMemberAndTheCentroidIsTheirMean: merging one
// cluster into the other leaves one cluster of all eight documents, whose centroid
// is the normalised mean of their vectors; the merged chunk and its row are gone.
func TestClusterEdit_MergeKeepsEveryMemberAndTheCentroidIsTheirMean(t *testing.T) {
	d, k, cl := newPlainDraft(t)
	before := draftRowsOf(t, d, k.f.operator)
	want := append(ids(before[cl[0]].members), ids(before[cl[1]].members)...)
	sort.Strings(want)

	rep := clusterEditCall(t, d, k.f.operator, fmt.Sprintf(`"action":"merge","from_ids":[%q],"into_id":%q`, cl[1], cl[0]))
	if !slices.Equal(rep.Removed, []string{cl[1]}) {
		t.Errorf("removed = %v, want [%s]", rep.Removed, cl[1])
	}
	after := draftRowsOf(t, d, k.f.operator)
	if _, ok := after[cl[1]]; ok || len(after) != 1 {
		t.Fatalf("rows after = %d (merged one kept: %v); want only %s", len(after), ok, cl[0])
	}
	if got := ids(after[cl[0]].members); !slices.Equal(got, want) || len(got) != 8 {
		t.Errorf("members = %v, want all eight %v", got, want)
	}
	mean := meanOf(k, want)
	for i, x := range after[cl[0]].centroid {
		if math.Abs(float64(x)-mean[i]) > 1e-5 {
			t.Fatalf("centroid = %v, want the members' mean %v", after[cl[0]].centroid, mean)
		}
	}
	if _, ok := chunkOf(t, d, k.f.operator, cl[1]); ok {
		t.Errorf("the merged chunk %s is still there", cl[1])
	}
	f := fieldsOf(t, d, k.f.operator, cl[0])
	if f["size"] != float64(8) || f["edited"] != "merge" || f["level"] != float64(1) || f["stability"] != nil {
		t.Errorf("fields = %v, want size 8, edited merge, level 1 and no stability", f)
	}
	for _, m := range after[cl[0]].members {
		if m.Margin != nil {
			t.Errorf("member %s keeps a margin after the merge", m.ID)
		}
	}
}

// TestClusterEdit_MoveRenumbersLevelsAndRefusesACycle: a level-1 cluster moved
// under the other becomes level 2 and its members join the new parent, which now
// has them loose-free and its own loose; moving the parent under its child is
// refused; moving it back restores the members.
func TestClusterEdit_MoveRenumbersLevelsAndRefusesACycle(t *testing.T) {
	d, k, cl := newPlainDraft(t)
	a, b := cl[0], cl[1]
	before := draftRowsOf(t, d, k.f.operator)

	clusterEditCall(t, d, k.f.operator, fmt.Sprintf(`"action":"move","id":%q,"new_parent_id":%q`, b, a))
	rows := draftRowsOf(t, d, k.f.operator)
	if got := ids(rows[a].members); len(got) != 8 {
		t.Errorf("parent members = %v, want eight", got)
	}
	if fb := fieldsOf(t, d, k.f.operator, b); fb["level"] != float64(2) {
		t.Errorf("moved cluster level = %v, want 2", fb["level"])
	}
	if fa := fieldsOf(t, d, k.f.operator, a); fa["loose"] != float64(4) || fa["size"] != float64(8) {
		t.Errorf("parent fields = %v, want size 8, loose 4", fa)
	}
	if c, _ := chunkOf(t, d, k.f.operator, b); c["parent_id"] != a {
		t.Errorf("moved chunk's parent = %v, want %s", c["parent_id"], a)
	}

	res := clusterEditRaw(t, d, k.f.operator, fmt.Sprintf(`"action":"move","id":%q,"new_parent_id":%q`, a, b))
	if !res.IsError || !strings.Contains(res.Text, "cycle") {
		t.Errorf("a move under its own child = %s, want refused (cycle)", res.Text)
	}

	clusterEditCall(t, d, k.f.operator, fmt.Sprintf(`"action":"move","id":%q,"new_parent_id":""`, b))
	rows = draftRowsOf(t, d, k.f.operator)
	if !slices.Equal(ids(rows[a].members), ids(before[a].members)) || !slices.Equal(ids(rows[b].members), ids(before[b].members)) {
		t.Errorf("members after moving back = %v / %v, want %v / %v", ids(rows[a].members), ids(rows[b].members),
			ids(before[a].members), ids(before[b].members))
	}
	if fb := fieldsOf(t, d, k.f.operator, b); fb["level"] != float64(1) {
		t.Errorf("level after moving back = %v, want 1", fb["level"])
	}
}

// TestClusterEdit_SplitByGroupsAndByK: groups carve a child cluster out of the
// loose members, the rest staying loose; k carves the members by k-means. Each new
// cluster has its own row.
func TestClusterEdit_SplitByGroupsAndByK(t *testing.T) {
	d, k, cl := newPlainDraft(t)
	rows := draftRowsOf(t, d, k.f.operator)
	am := ids(rows[cl[0]].members)

	rep := clusterEditCall(t, d, k.f.operator, fmt.Sprintf(`"action":"split","id":%q,"groups":[[%q,%q]]`, cl[0], am[0], am[1]))
	var child clusterEditView
	for _, c := range rep.Clusters {
		if c.Created {
			child = c
		}
	}
	if child.ChunkID == "" || child.Level != 2 || child.Size != 2 {
		t.Fatalf("split answer %+v, want one new level-2 cluster of two", rep.Clusters)
	}
	rows = draftRowsOf(t, d, k.f.operator)
	if got := ids(rows[child.ChunkID].members); !slices.Equal(got, am[:2]) {
		t.Errorf("child members = %v, want %v", got, am[:2])
	}
	if fa := fieldsOf(t, d, k.f.operator, cl[0]); fa["loose"] != float64(2) || fa["size"] != float64(4) {
		t.Errorf("parent fields = %v, want size 4 and two loose", fa)
	}
	res := clusterEditRaw(t, d, k.f.operator, fmt.Sprintf(`"action":"split","id":%q,"groups":[[%q]]`, cl[0], am[0]))
	if !res.IsError || !strings.Contains(res.Text, "no loose member") {
		t.Errorf("splitting a member already in a child = %s, want refused", res.Text)
	}

	rep = clusterEditCall(t, d, k.f.operator, fmt.Sprintf(`"action":"split","id":%q,"k":[2]`, cl[1]))
	var made []string
	total := 0
	for _, c := range rep.Clusters {
		if c.Created {
			made = append(made, c.ChunkID)
			total += c.Size
		}
	}
	if len(made) != 2 || total != 4 {
		t.Fatalf("split by k = %+v, want two new clusters holding the four members", rep.Clusters)
	}
	rows = draftRowsOf(t, d, k.f.operator)
	for _, id := range made {
		if len(rows[id].members) == 0 || len(rows[id].centroid) == 0 {
			t.Errorf("new cluster %s has row %+v, want members and a centroid", id, rows[id])
		}
	}
	if len(rows) != 5 {
		t.Errorf("rows = %d, want 5 (two clusters, three made)", len(rows))
	}
}

// TestClusterEdit_RenameSetsTitleAndMeaning.
func TestClusterEdit_RenameSetsTitleAndMeaning(t *testing.T) {
	d, k, cl := newPlainDraft(t)
	before := draftRowsOf(t, d, k.f.operator)
	clusterEditCall(t, d, k.f.operator, fmt.Sprintf(`"action":"rename","id":%q,"name":"Subject one","meaning":"Documents of the first subject."`, cl[0]))
	c, _ := chunkOf(t, d, k.f.operator, cl[0])
	f, _ := c["fields"].(map[string]any)
	if c["title"] != "Subject one" || f["meaning"] != "Documents of the first subject." || f["key"] == nil {
		t.Errorf("chunk = title %v, fields %v; want the new name, the meaning and the key kept", c["title"], f)
	}
	if after := draftRowsOf(t, d, k.f.operator); !slices.Equal(ids(after[cl[0]].members), ids(before[cl[0]].members)) {
		t.Errorf("a rename changed the members")
	}
}

// TestClusterEdit_PlainDeleteAndMoveOfAClusterAreRefused: delete_chunk, move_chunk
// and an update_chunk changing level are refused use_cluster_edit; a title edit and
// a fields edit keeping key and level go through.
func TestClusterEdit_PlainDeleteAndMoveOfAClusterAreRefused(t *testing.T) {
	d, k, cl := newPlainDraft(t)
	op := k.f.operator
	for _, call := range []string{
		fmt.Sprintf(`{"op":"delete_chunk","scope":"tenant","id":%q}`, cl[0]),
		fmt.Sprintf(`{"op":"move_chunk","scope":"tenant","id":%q,"new_parent_id":%q}`, cl[0], cl[1]),
	} {
		if _, res := docExec(t, d, op, call); !res.IsError || !strings.Contains(res.Text, "use_cluster_edit") {
			t.Errorf("%s = %s, want use_cluster_edit", call, res.Text)
		}
	}
	c, _ := chunkOf(t, d, op, cl[0])
	f, _ := c["fields"].(map[string]any)
	rev := c["revision"]
	moved := map[string]any{}
	for k, v := range f {
		moved[k] = v
	}
	moved["level"] = 2
	mb, _ := json.Marshal(moved)
	if _, res := docExec(t, d, op, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"revision":%v,"fields":%s}`, cl[0], rev, mb)); !res.IsError || !strings.Contains(res.Text, "use_cluster_edit") {
		t.Errorf("update_chunk changing level = %s, want use_cluster_edit", res.Text)
	}
	if _, res := docExec(t, d, op, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"revision":%v,"title":"Named by hand"}`, cl[0], rev)); res.IsError {
		t.Errorf("a title edit = %s, want it allowed", res.Text)
	}
	c, _ = chunkOf(t, d, op, cl[0])
	f["note"] = "kept"
	fb, _ := json.Marshal(f)
	if _, res := docExec(t, d, op, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"revision":%v,"fields":%s}`, cl[0], c["revision"], fb)); res.IsError {
		t.Errorf("a fields edit keeping key and level = %s, want it allowed", res.Text)
	}
	if n := len(draftRowsOf(t, d, op)); n != 2 {
		t.Errorf("rows = %d, want both kept", n)
	}
}

// draftSnapshot is everything of the plain draft an edit may change: each live
// chunk's parent, title, body and fields, and each row.
func draftSnapshot(t *testing.T, d *Document, ctx context.Context) string {
	t.Helper()
	key, _, err := d.ontologyTenantKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.query(ctx, key, `SELECT c.id, coalesce(c.parent_id, ''), c.title FROM chunks c
		JOIN documents doc ON doc.id = c.document_id WHERE doc.title = 'plain' AND c.deleted_at IS NULL ORDER BY c.id`)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range res.Rows {
		cb, err := d.readBody(ctx, store.MemoryScopeTenant, key, asStr(r[0]))
		if err != nil {
			t.Fatal(err)
		}
		var f map[string]any
		_ = json.Unmarshal(cb.Fields, &f)
		fj, _ := json.Marshal(f)
		fmt.Fprintf(&b, "%s %s %q %q %s\n", r[0], r[1], r[2], cb.Body, fj)
	}
	rows := draftRowsOf(t, d, ctx)
	keys := make([]string, 0, len(rows))
	for k := range rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		mj, _ := json.Marshal(rows[k].members)
		fmt.Fprintf(&b, "row %s %s %v\n", k, mj, rows[k].centroid)
	}
	return b.String()
}

// TestClusterEdit_FailureLeavesTheDraftUnchanged: a merge whose second chunk write
// fails, and one whose side-table transaction fails, both leave every chunk and row
// of the draft as it was.
func TestClusterEdit_FailureLeavesTheDraftUnchanged(t *testing.T) {
	d, k, cl := newPlainDraft(t)
	op := k.f.operator
	// A split under one cluster first, so the merge has a child cluster to move and a
	// (loose) chunk to change.
	rows := draftRowsOf(t, d, op)
	bm := ids(rows[cl[1]].members)
	clusterEditCall(t, d, op, fmt.Sprintf(`"action":"split","id":%q,"groups":[[%q,%q]]`, cl[1], bm[0], bm[1]))
	before := draftSnapshot(t, d, op)
	merge := fmt.Sprintf(`"action":"merge","from_ids":[%q],"into_id":%q`, cl[1], cl[0])

	for name, arm := range map[string]func(){
		"chunk write": func() {
			d.beforeClusterEditWrite = func(done int) error {
				if done == 2 {
					return errors.New("injected chunk fault")
				}
				return nil
			}
		},
		"rows": func() { d.beforeClusterEditRows = func() error { return errors.New("injected row fault") } },
	} {
		arm()
		res := clusterEditRaw(t, d, op, merge)
		d.beforeClusterEditWrite, d.beforeClusterEditRows = nil, nil
		if !res.IsError || !strings.Contains(res.Text, "cluster_edit_failed") || strings.Contains(res.Text, "undoing") {
			t.Fatalf("%s: merge = %s, want cluster_edit_failed with every write undone", name, res.Text)
		}
		if after := draftSnapshot(t, d, op); after != before {
			t.Errorf("%s: the draft changed:\nbefore\n%s\nafter\n%s", name, before, after)
		}
	}
	clusterEditCall(t, d, op, merge) // and the same merge goes through afterwards
}

// TestClusterEdit_CallerNotPermittedIsRefused: a plain reader is refused and
// nothing changes.
func TestClusterEdit_CallerNotPermittedIsRefused(t *testing.T) {
	d, k, cl := newPlainDraft(t)
	before := draftSnapshot(t, d, k.f.operator)
	res := clusterEditRaw(t, d, k.f.reader, fmt.Sprintf(`"action":"rename","id":%q,"name":"x"`, cl[0]))
	if !res.IsError || !strings.Contains(res.Text, "permission") {
		t.Errorf("a reader's cluster_edit = %s, want refused", res.Text)
	}
	if after := draftSnapshot(t, d, k.f.operator); after != before {
		t.Errorf("a refused call changed the draft")
	}
}

// TestClusterEdit_LensRefittedSinceTheDraftIsRefused: a draft whose rows name
// another basis version than the lens's now is refused lens_unavailable, and
// nothing changes.
func TestClusterEdit_LensRefittedSinceTheDraftIsRefused(t *testing.T) {
	d, k, cl := newPlainDraft(t)
	key, _, err := d.ontologyTenantKey(k.f.operator)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.exec(k.f.operator, key, `UPDATE taxonomy_draft_clusters SET lens_version = 7`); err != nil {
		t.Fatal(err)
	}
	before := draftSnapshot(t, d, k.f.operator)
	res := clusterEditRaw(t, d, k.f.operator, fmt.Sprintf(`"action":"merge","from_ids":[%q],"into_id":%q`, cl[1], cl[0]))
	if !res.IsError || !strings.Contains(res.Text, "lens_unavailable: plain") {
		t.Errorf("merge in a refitted lens = %s, want lens_unavailable", res.Text)
	}
	if after := draftSnapshot(t, d, k.f.operator); after != before {
		t.Errorf("a refused merge changed the draft")
	}
}

// TestClusterEdit_OldShapeMembersStillRead: rows written before margins (a plain
// array of ids) are read by compare_drafts and edited by cluster_edit.
func TestClusterEdit_OldShapeMembersStillRead(t *testing.T) {
	d, k, cl := newPlainDraft(t)
	key, _, err := d.ontologyTenantKey(k.f.operator)
	if err != nil {
		t.Fatal(err)
	}
	for id, r := range draftRowsOf(t, d, k.f.operator) {
		old, _ := json.Marshal(ids(r.members))
		if err := d.exec(k.f.operator, key, `UPDATE taxonomy_draft_clusters SET members = ? WHERE chunk_id = ?`, string(old), id); err != nil {
			t.Fatal(err)
		}
	}
	rep := clusterCall(t, d, k.f.operator, `"lens":"plain","dry_run":true,"compare_drafts":["`+clusterEditDraft+`"]`)
	if c := rep.Overall.Compare[0]; c.ARI == nil || *c.ARI != 1 || c.Compared != 8 {
		t.Errorf("compare with an old-shape draft = %+v, want ARI 1 over 8", c)
	}
	clusterEditCall(t, d, k.f.operator, fmt.Sprintf(`"action":"merge","from_ids":[%q],"into_id":%q`, cl[1], cl[0]))
	if got := ids(draftRowsOf(t, d, k.f.operator)[cl[0]].members); len(got) != 8 {
		t.Errorf("members after merging old-shape rows = %v, want eight", got)
	}
}

// TestCluster_DraftMembersCarryTheirMargin: each sampled member's margin is the
// nearest sibling cluster's cosine less the second's, as node_stats assign
// measures it (leave-one-out, nodestats.Ranker).
func TestCluster_DraftMembersCarryTheirMargin(t *testing.T) {
	d, k, cl := newPlainDraft(t)
	rows := draftRowsOf(t, d, k.f.operator)
	var nodes []nodestats.Node
	for _, id := range cl {
		var ms []nodestats.Member
		for _, m := range rows[id].members {
			ms = append(ms, nodestats.Member{ID: m.ID, Vec: k.vecs[m.ID]})
		}
		nodes = append(nodes, nodestats.Node{ID: id, Members: ms})
	}
	r, err := nodestats.NewRanker(nodes, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range cl {
		for _, m := range rows[id].members {
			s, err := r.Rank(m.ID, k.vecs[m.ID])
			if err != nil {
				t.Fatal(err)
			}
			if m.Margin == nil || math.Abs(*m.Margin-(s[0].Score-s[1].Score)) > 1e-9 {
				t.Errorf("member %s margin = %v, want %v", m.ID, m.Margin, s[0].Score-s[1].Score)
			}
		}
	}
}

// TestClusterEdit_DraftRowsGoWithThePurgedDocument: delete_document keeps a
// draft's rows while the draft can be restored, and drops them when it is purged.
func TestClusterEdit_DraftRowsGoWithThePurgedDocument(t *testing.T) {
	d, k, _ := newPlainDraft(t)
	op := k.f.operator
	_, res := docExec(t, d, op, `{"op":"delete_document","scope":"tenant","path":"`+clusterEditDraft+`","purge":true}`)
	if res.IsError {
		t.Fatalf("purge the draft: %s", res.Text)
	}
	key, _, err := d.ontologyTenantKey(op)
	if err != nil {
		t.Fatal(err)
	}
	r, err := d.query(op, key, `SELECT count(*) FROM taxonomy_draft_clusters`)
	if err != nil || asInt(r.Rows[0][0]) != 0 {
		t.Errorf("rows left after the purge = %v (%v), want none", r.Rows, err)
	}
}

// TestClusterEdit_MergeOnBothTiers: on both SQL Memory tiers a merge rewrites the
// side rows in one transaction (the centroid as BLOB or BYTEA).
func TestClusterEdit_MergeOnBothTiers(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		k := newLensStatsCorpusOn(t, d, ctx, clusterLensesMD, false)
		rep := clusterCall(t, d, k.f.operator, `"lens":"plain","name":"plain"`)
		if len(rep.Clusters) != 2 {
			t.Fatalf("clusters = %d, want two", len(rep.Clusters))
		}
		a, b := rep.Clusters[0].ChunkID, rep.Clusters[1].ChunkID
		clusterEditCall(t, d, k.f.operator, fmt.Sprintf(`"action":"merge","from_ids":[%q],"into_id":%q`, b, a))
		rows := draftRowsOf(t, d, k.f.operator)
		if len(rows) != 1 || len(rows[a].members) != 8 || len(rows[a].centroid) == 0 {
			t.Errorf("rows after the merge = %+v, want one of eight members with a centroid", rows)
		}
	})
}

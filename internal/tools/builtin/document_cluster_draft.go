package builtin

// document_cluster_draft.go — the draft op=cluster writes (RFC HU §6, D3; plan
// choices 8, 9).
//
// THE DRAFT. An untyped document at /taxonomies/.drafts/<name>, tagged
// taxonomy-draft and lens/<lens>. Its root's fields hold the lens, its basis version,
// the embed model, the inputs and the overall figures; under the root, one chunk per
// kept cluster nested by level (the figures in its fields, the exemplars in its body)
// and a (loose) chunk under each node with members in none of its kept clusters. A
// draft is part of no ontology and governs nothing: /taxonomies itself is not the
// taxonomy mount, and a dot-name directly under it is an ordinary name
// (pathtool_taxonomies.go).
//
// NEVER OVERWRITTEN. A taken name is refused draft_exists before anything is
// clustered; Path's DirentCreate would otherwise re-point the name silently. That
// check is only the early answer: two calls with one name can both pass it, so the
// draft's document claims its name (create_document's claimPath, an insert only
// when free). The call that loses the claim removes the document it made and fails
// draft_exists too, before any chunk or side row is written.
//
// WRITTEN THROUGH THE OPS. create_document, update_chunk and create_chunk run on the
// caller's context through executeInput, so every gate of those ops (read modes, the
// caller's rules on the new name, the reserved names) applies to the draft as to a
// document the caller wrote by hand. A write that fails part-way removes the
// document and its side rows, and the call fails draft_incomplete: half a tree is
// never left to be read as a clustering.
//
// THE SIDE TABLE. taxonomy_draft_clusters keeps each cluster chunk's centroid and
// members (sampled and routed), which a chunk's fields must not carry (a centroid is
// never returned) and compare_drafts reads. A row counts only while its chunk is
// live; rows whose chunk is gone are swept on each draft write.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/memory/nodestats"
	"github.com/denn-gubsky/loomcycle/internal/projection"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	// clusterDraftsPath is where drafts are named (RFC HU D3).
	clusterDraftsPath = taxonomiesPath + "/.drafts"
	clusterDraftTag   = "taxonomy-draft"
	clusterLooseTitle = "(loose)"
)

// taxonomyDraftClustersDDL is built per tier, like lens_basis: the centroid is the
// cluster's unit mean as float32 little-endian, BLOB on sqlite and BYTEA on
// postgres; members is a JSON array of {id, margin} (margin absent for a member
// that was routed, or whose cluster was edited since), or, as written before
// margins, of plain document ids: decodeDraftMembers reads both.
func taxonomyDraftClustersDDL(binType string) string {
	return `CREATE TABLE IF NOT EXISTS taxonomy_draft_clusters (
		chunk_id TEXT PRIMARY KEY, document_id TEXT NOT NULL,
		lens TEXT NOT NULL, lens_version INTEGER NOT NULL, embed_model TEXT NOT NULL,
		centroid ` + binType + ` NOT NULL, members TEXT NOT NULL, computed_at BIGINT NOT NULL)`
}

// clusterDraftNameIssue is why name cannot name a draft, "" when it can: one Path
// segment, not starting with a dot (a dot-name under .drafts would read as a
// hidden folder of the studio's).
func clusterDraftNameIssue(name string) string {
	if strings.HasPrefix(name, ".") {
		return "a draft's name does not start with a dot"
	}
	canonical, err := normalizePath(clusterDraftsPath + "/" + name)
	if err != nil {
		return err.Error()
	}
	if parent, seg, _ := splitPath(canonical); parent != dirPrefix(clusterDraftsPath) || seg != name {
		return fmt.Sprintf("%q is not one Path segment", name)
	}
	return ""
}

// clusterDraftFree refuses a draft name already taken.
func (d *Document) clusterDraftFree(ctx context.Context, key sqlmem.ScopeKey, name string) (*tools.Result, error) {
	_, err := d.Store.DirentGet(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), dirPrefix(clusterDraftsPath), name)
	if err == nil {
		r := errBusiness(fmt.Sprintf("%s: draft_exists: %s/%s is taken; a draft is never overwritten", clusterOp, clusterDraftsPath, name),
			"Pass another name, or omit name for <lens>-<UTC time>.")
		return &r, nil
	}
	var nf *store.ErrNotFound
	if asNotFound(err, &nf) {
		return nil, nil
	}
	return nil, err
}

// clusterEarlier is an earlier draft's level-1 clusters: each document of them with
// its cluster's chunk id.
type clusterEarlier struct {
	path   string
	labels map[string]string
}

// loadCompareDrafts reads each draft of paths: its level-1 clusters' members from
// the side table, the live chunks only.
func (d *Document) loadCompareDrafts(ctx context.Context, key sqlmem.ScopeKey, paths []string) ([]clusterEarlier, *tools.Result, error) {
	var out []clusterEarlier
	for _, p := range paths {
		docID := ""
		parent, name, _ := splitPath(p)
		row, err := d.Store.DirentGet(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), parent, name)
		var nf *store.ErrNotFound
		switch {
		case err == nil && row.Kind == "document":
			var ref struct {
				DocumentID string `json:"document_id"`
			}
			_ = json.Unmarshal(row.ResourceRef, &ref)
			docID = ref.DocumentID
		case err != nil && !asNotFound(err, &nf):
			return nil, nil, err
		}
		if docID == "" {
			r := errNotFound(fmt.Sprintf("%s: compare_drafts: no draft at %s", clusterOp, p), "Name a draft an earlier cluster call wrote (path ls "+clusterDraftsPath+").")
			return nil, &r, nil
		}
		res, err := d.query(ctx, key, `SELECT t.chunk_id, t.members FROM taxonomy_draft_clusters t
			JOIN chunks c ON c.id = t.chunk_id AND c.deleted_at IS NULL
			JOIN documents doc ON doc.id = t.document_id AND doc.deleted_at IS NULL
			WHERE t.document_id = ? AND c.parent_id = doc.root_chunk_id`, docID)
		if err != nil {
			return nil, nil, err
		}
		if res.Truncated {
			return nil, nil, fmt.Errorf("the clusters of %s were cut short", p)
		}
		e := clusterEarlier{path: p, labels: map[string]string{}}
		for _, r := range res.Rows {
			members, err := decodeDraftMembers(asStr(r[1]))
			if err != nil {
				return nil, nil, fmt.Errorf("the clusters of %s: %w", p, err)
			}
			for _, m := range members {
				e.labels[m.ID] = asStr(r[0])
			}
		}
		out = append(out, e)
	}
	return out, nil, nil
}

// draftWriter writes one draft; written counts its chunks.
type draftWriter struct {
	d       *Document
	ctx     context.Context
	docID   string
	written int
	rows    []draftClusterRow
}

// draftClusterRow is one side-table row.
type draftClusterRow struct {
	chunkID  string
	centroid []float32
	members  []draftMember
}

// draftMember is one member of a draft cluster. Margin is the cosine of its
// nearest sibling cluster's centroid less the second nearest's at the cluster's
// level, as node_stats assign measures it (leave-one-out centroids,
// nodestats.Ranker): kept for display, set at clustering time for a sampled member
// only.
type draftMember struct {
	ID     string   `json:"id"`
	Margin *float64 `json:"margin,omitempty"`
}

// decodeDraftMembers reads a members column: [{id, margin}] or, as written before
// margins, [id].
func decodeDraftMembers(s string) ([]draftMember, error) {
	var out []draftMember
	if err := json.Unmarshal([]byte(s), &out); err == nil {
		return out, nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(s), &ids); err != nil {
		return nil, fmt.Errorf("members: %w", err)
	}
	out = make([]draftMember, len(ids))
	for i, id := range ids {
		out[i] = draftMember{ID: id}
	}
	return out, nil
}

// clusterMargins is each sampled member of n's kept children with its margin (see
// draftMember); nil when n has fewer than two kept children, where no second
// nearest exists.
func clusterMargins(n *nodestats.TreeNode, vecs map[string]nodestats.Vector) map[string]float64 {
	if len(n.Children) < 2 {
		return nil
	}
	nodes := make([]nodestats.Node, 0, len(n.Children))
	for _, ch := range n.Children {
		ms := make([]nodestats.Member, 0, len(ch.Members))
		for _, id := range ch.Members {
			if v, ok := vecs[id]; ok {
				ms = append(ms, nodestats.Member{ID: id, Vec: v})
			}
		}
		nodes = append(nodes, nodestats.Node{ID: ch.Key, Members: ms})
	}
	r, err := nodestats.NewRanker(nodes, 2)
	if err != nil {
		return nil // a margin is for display: none rather than a failed draft
	}
	out := map[string]float64{}
	for _, ch := range n.Children {
		for _, id := range ch.Members {
			v, ok := vecs[id]
			if !ok {
				continue
			}
			if s, err := r.Rank(id, v); err == nil && len(s) >= 2 {
				out[id] = s[0].Score - s[1].Score
			}
		}
	}
	return out
}

// writeClusterDraft writes ans's tree as the draft name, filling each view's
// ChunkID. A refusal of the first write (the document itself) is returned as the
// op's; any later failure removes what was written and fails draft_incomplete.
func (d *Document) writeClusterDraft(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, name string, ans *ClusterReport, run *clusterRun) (*clusterDraftRef, *tools.Result, error) {
	path := clusterDraftsPath + "/" + name
	if d.beforeClusterDraftCreate != nil {
		d.beforeClusterDraftCreate()
	}
	res, err := d.executeInput(ctx, docInput{Op: "create_document", Scope: "tenant", Title: name, Path: path,
		Tags: []string{clusterDraftTag, "lens/" + ans.Lens}, claimPath: true}, nil)
	if err != nil {
		return nil, nil, err
	}
	if res.IsError {
		res.Text = clusterOp + ": the draft could not be created: " + res.Text
		return nil, &res, nil
	}
	var made struct {
		DocumentID  string `json:"document_id"`
		RootChunkID string `json:"root_chunk_id"`
		Path        string `json:"path"`
		PathWarning string `json:"path_warning"`
		PathTaken   bool   `json:"path_taken"`
	}
	if err := json.Unmarshal([]byte(res.Text), &made); err != nil || made.DocumentID == "" {
		return nil, nil, fmt.Errorf("create_document answered %q", res.Text)
	}
	w := &draftWriter{d: d, ctx: ctx, docID: made.DocumentID}
	fail := func(why string) (*clusterDraftRef, *tools.Result, error) {
		// The removal is the operator-side undo of this call's own write: the caller
		// created the document a moment ago, and a partial draft must not stay.
		if _, rerr := d.removeDocument(ctx, key, mscope, made.DocumentID); rerr != nil {
			why += "; removing the partial draft failed too: " + rerr.Error()
		}
		_ = d.exec(ctx, key, `DELETE FROM taxonomy_draft_clusters WHERE document_id = ?`, made.DocumentID)
		r := errBusiness(fmt.Sprintf("%s: draft_incomplete: %s; nothing of the draft was kept", clusterOp, why), "Retry the call.")
		return nil, &r, nil
	}
	if made.PathTaken {
		// Another call claimed the name between this call's check and its create.
		// The document made here has no name; it goes, and the name stays the
		// other call's.
		if _, rerr := d.removeDocument(ctx, key, mscope, made.DocumentID); rerr != nil {
			return nil, nil, fmt.Errorf("%s: %s was taken meanwhile, and removing this call's document %s failed: %w",
				clusterOp, path, made.DocumentID, rerr)
		}
		r := errBusiness(fmt.Sprintf("%s: draft_exists: %s was taken by another call meanwhile; a draft is never overwritten", clusterOp, path),
			"Pass another name, or omit name for <lens>-<UTC time>.")
		return nil, &r, nil
	}
	if made.PathWarning != "" {
		return fail(made.PathWarning)
	}
	if why := w.rootFields(key, made.RootChunkID, ans); why != "" {
		return fail(why)
	}
	if why := w.nodes(made.RootChunkID, &run.tree.Root, ans.Clusters, run, len(run.tree.Root.Loose)+len(run.routed.loose[""])); why != "" {
		return fail(why)
	}
	if err := w.saveRows(key, ans, run); err != nil {
		return fail("the clusters' centroids could not be stored: " + err.Error())
	}
	return &clusterDraftRef{Path: made.Path, DocumentID: made.DocumentID, Chunks: w.written}, nil, nil
}

// rootFields records the run on the draft's root.
func (w *draftWriter) rootFields(key sqlmem.ScopeKey, rootID string, ans *ClusterReport) string {
	res, err := w.d.query(w.ctx, key, `SELECT revision FROM chunks WHERE chunks.deleted_at IS NULL AND id = ?`, rootID)
	if err != nil || len(res.Rows) == 0 {
		return fmt.Sprintf("the root's revision could not be read: %v", err)
	}
	rev := asInt(res.Rows[0][0])
	fields, _ := json.Marshal(map[string]any{"lens": ans.Lens, "lens_version": ans.LensVersion, "embed_model": ans.EmbedModel,
		"inputs": ans.Inputs, "corpus": ans.Corpus, "clustered": ans.Clustered, "routed": ans.Routed, "skipped": ans.Skipped,
		"loose": ans.Loose, "overall": ans.Overall, "computed_at": time.Now().UTC().Format(time.RFC3339)})
	return w.call(docInput{Op: "update_chunk", Scope: "tenant", ID: rootID, Revision: &rev, Fields: fields}, nil)
}

// nodes writes views (the kept children of n) under parentID, each with its own
// children, then n's (loose) chunk when loose > 0.
func (w *draftWriter) nodes(parentID string, n *nodestats.TreeNode, views []clusterView, run *clusterRun, loose int) string {
	margins := clusterMargins(n, run.corpus.vecs)
	for i := range views {
		v, ch := &views[i], &n.Children[i]
		fields, _ := json.Marshal(map[string]any{"key": v.Key, "level": v.Level, "size": v.Size, "clustered": v.Clustered,
			"spread": v.Spread, "stability": v.Stability, "terms": v.Terms, "overlap": v.Overlap, "loose": v.Loose})
		var id string
		if why := w.call(docInput{Op: "create_chunk", Scope: "tenant", DocumentID: w.docID, ParentID: parentID,
			Title: v.Name, Body: exemplarBody(v.Exemplars), Fields: fields}, &id); why != "" {
			return why
		}
		v.ChunkID = id
		members := make([]draftMember, 0, len(ch.Members)+len(run.routed.into[ch.Key]))
		for _, id := range ch.Members {
			m := draftMember{ID: id}
			if g, ok := margins[id]; ok {
				m.Margin = &g
			}
			members = append(members, m)
		}
		for _, id := range run.routed.into[ch.Key] {
			members = append(members, draftMember{ID: id})
		}
		sort.Slice(members, func(a, b int) bool { return members[a].ID < members[b].ID })
		w.rows = append(w.rows, draftClusterRow{chunkID: id, centroid: float32s(ch.Centroid.Unit), members: members})
		if why := w.nodes(id, ch, v.Children, run, v.Loose); why != "" {
			return why
		}
	}
	if loose == 0 {
		return ""
	}
	fields, _ := json.Marshal(map[string]any{"size": loose})
	return w.call(docInput{Op: "create_chunk", Scope: "tenant", DocumentID: w.docID, ParentID: parentID, Title: clusterLooseTitle,
		Body: fmt.Sprintf("%d documents here are in no stable cluster.", loose), Fields: fields}, nil)
}

// call runs one write through executeInput; id, when given, receives the chunk id.
// It returns why the write failed, "" when it did not.
func (w *draftWriter) call(in docInput, id *string) string {
	if in.Op == "create_chunk" && w.d.beforeClusterDraftChunk != nil {
		if err := w.d.beforeClusterDraftChunk(w.written); err != nil {
			return err.Error()
		}
	}
	var raw json.RawMessage
	if in.Op == "update_chunk" {
		// update_chunk writes only the keys its raw input names (presence tells an
		// absent field from an empty one); without them the root's fields were
		// dropped and the call still succeeded.
		raw, _ = json.Marshal(map[string]any{"fields": in.Fields})
	}
	res, err := w.d.executeInput(w.ctx, in, raw)
	if err != nil {
		return err.Error()
	}
	if res.IsError {
		return res.Text
	}
	if in.Op == "create_chunk" {
		w.written++
	}
	if id != nil {
		var out struct {
			ID string `json:"id"`
		}
		if json.Unmarshal([]byte(res.Text), &out) != nil || out.ID == "" {
			return "create_chunk answered no id"
		}
		*id = out.ID
	}
	return ""
}

// saveRows writes the side-table rows of the draft in one transaction, and sweeps
// the rows whose chunk is gone.
func (w *draftWriter) saveRows(key sqlmem.ScopeKey, ans *ClusterReport, run *clusterRun) error {
	now := time.Now().UnixNano()
	return w.d.withSqlTxn(w.ctx, key, func(txnID string) error {
		for _, r := range w.rows {
			members, _ := json.Marshal(r.members)
			if err := w.d.execTxn(w.ctx, txnID, `INSERT INTO taxonomy_draft_clusters
				(chunk_id, document_id, lens, lens_version, embed_model, centroid, members, computed_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, r.chunkID, w.docID, ans.Lens, run.lens.versionOrZero(), ans.EmbedModel,
				projection.EncodeFloat32s(r.centroid), string(members), now); err != nil {
				return err
			}
		}
		return w.d.execTxn(w.ctx, txnID, `DELETE FROM taxonomy_draft_clusters
			WHERE NOT EXISTS (SELECT 1 FROM chunks c WHERE c.id = taxonomy_draft_clusters.chunk_id)`)
	})
}

// exemplarBody lists a cluster's exemplars as Markdown, nearest the centre first.
func exemplarBody(ex []splitDoc) string {
	var b strings.Builder
	b.WriteString("Exemplars, nearest the centre first:\n\n")
	for _, e := range ex {
		fmt.Fprintf(&b, "- [%s](loom:doc/%s?scope=tenant) (%.3f)", oneLineName(e.Title), e.DocumentID, e.Similarity)
		if brief := strings.TrimSpace(e.Brief); brief != "" {
			b.WriteString(": " + strings.Join(strings.Fields(brief), " "))
		}
		b.WriteString("\n")
	}
	return b.String()
}

func float32s(v []float64) []float32 {
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = float32(x)
	}
	return out
}

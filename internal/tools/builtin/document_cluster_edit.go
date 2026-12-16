package builtin

// document_cluster_edit.go — Document op=cluster_edit (RFC HU P6, owner ruling R3):
// edit a taxonomy draft op=cluster wrote while its side table stays consistent.
//
// WHY AN OP. A draft cluster's members and centroid live in taxonomy_draft_clusters
// beside its chunk (document_cluster_draft.go). A plain delete_chunk would lose the
// members and a plain move_chunk would leave the parent clusters' member sets and
// centroids wrong, both silently. So those ops, and an update_chunk that changes a
// cluster's key or level field, are refused use_cluster_edit on a chunk with a row
// (clusterDraftChunkRefusal); a title or body edit stays an ordinary update_chunk.
//
// THE ACTIONS.
//   - merge {from_ids, into_id}: the members of from_ids join into_id's, its centroid
//     is recomputed, from_ids' child clusters move under into_id and from_ids' chunks
//     and rows go. All of one level; under different parents the members leave the
//     old ancestors and join the new ones.
//   - move {id, new_parent_id}: the cluster goes under another cluster of the draft
//     (or the draft's root when new_parent_id is empty); the levels of its subtree are
//     renumbered, never past nodestats.TreeMaxLevels, and its members leave the old
//     ancestors and join the new ones. A move into its own subtree is refused.
//   - split {id, groups} or {id, k: [n]}: new child clusters carved out of the
//     cluster's loose members (those in none of its child clusters): the groups as
//     given, or n groups by spherical k-means in the draft's lens (nodestats.Split
//     with k fixed). What no group takes stays loose on the cluster.
//   - rename {id, name, meaning?}: the title, and a meaning field.
//
// THE LENS. A centroid is the normalised mean of the members' current vectors in the
// draft's lens (its rows' lens, version and embed model). A lens that cannot be used,
// refitted since the draft, or an embed model changed since, refuses every action
// that recomputes a centroid lens_unavailable, and nothing changes. rename needs no
// vector.
//
// FIGURES. An edited cluster keeps key and level right and gets size, loose and
// spread recomputed; the figures only a clustering measures (clustered, stability,
// terms, overlap) are dropped from it, and edited names the action. Its members carry
// no margin: the margin is the clustering's.
//
// ATOMICITY. A chunk's body and fields live in Memory, apart from the SQL plane, so
// no transaction covers a chunk write and its row. The order is: every check and
// every read first (nothing is written by a refused call); then the chunk writes,
// each through executeInput on the caller's context (every gate of create_chunk,
// move_chunk, delete_chunk and update_chunk applies), each with its undo recorded;
// then the side-table rows in ONE SQL transaction. A failure anywhere undoes the
// chunk writes made so far, newest first (a created chunk removed, a move moved back,
// a delete restored, an update written back), and the transaction never committed,
// so the draft is as it was; the call fails cluster_edit_failed.
//
// WHO. As op=cluster (clusterGate): the tenant scope, an operator or a code agent
// granted statement_methods, and a caller whose rules hide no document of the scope.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/memory/nodestats"
	"github.com/denn-gubsky/loomcycle/internal/projection"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	clusterEditOp = "cluster_edit"

	clusterEditMerge  = "merge"
	clusterEditMove   = "move"
	clusterEditSplit  = "split"
	clusterEditRename = "rename"

	// clusterEditSeed seeds a split by k when the call gives no seed.
	clusterEditSeed = 1
)

type clusterEditKey struct{}

// withClusterEdit marks the chunk writes cluster_edit makes itself, which the
// use_cluster_edit refusal lets through. Never set from a caller's input.
func withClusterEdit(ctx context.Context) context.Context {
	return context.WithValue(ctx, clusterEditKey{}, true)
}

func clusterEditing(ctx context.Context) bool {
	v, _ := ctx.Value(clusterEditKey{}).(bool)
	return v
}

// clusterDraftChunkRefusal refuses delete_chunk, move_chunk, and an update_chunk
// changing the key or level field, of a chunk with a taxonomy_draft_clusters row.
// It fails closed: a row it cannot read refuses the write.
func (d *Document) clusterDraftChunkRefusal(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput, raw json.RawMessage) *tools.Result {
	switch in.Op {
	case "delete_chunk", "move_chunk", "update_chunk":
	default:
		return nil
	}
	if in.ID == "" || clusterEditing(ctx) {
		return nil
	}
	if in.Op == "update_chunk" {
		var present map[string]json.RawMessage
		_ = json.Unmarshal(raw, &present)
		if _, has := present["fields"]; !has {
			return nil
		}
	}
	res, err := d.query(ctx, key, `SELECT 1 FROM taxonomy_draft_clusters WHERE chunk_id = ? LIMIT 1`, in.ID)
	if err != nil {
		r := errFrom(in.Op+": could not read whether the chunk is a taxonomy draft's cluster, so nothing was changed: "+err.Error(), err)
		return &r
	}
	if len(res.Rows) == 0 {
		return nil
	}
	what := "would leave its members and centroid behind"
	if in.Op == "update_chunk" {
		cb, err := d.readBody(ctx, mscope, key, in.ID)
		if err != nil {
			r := errFrom("update_chunk: "+err.Error(), err)
			return &r
		}
		if sameClusterIdentity(cb.Fields, in.Fields) {
			return nil
		}
		what = "may not change its key or level field"
	}
	r := errBusiness(fmt.Sprintf("%s: use_cluster_edit: chunk %s is a cluster of a taxonomy draft; %s %s", in.Op, in.ID, in.Op, what),
		"Use Document op=cluster_edit (merge, move, split or rename), which keeps the draft's clusters consistent; a title or body edit stays an ordinary update_chunk.")
	return &r
}

// sameClusterIdentity reports whether newFields keeps old's key and level fields.
func sameClusterIdentity(old, newFields json.RawMessage) bool {
	var a, b map[string]any
	_ = json.Unmarshal(old, &a)
	_ = json.Unmarshal(newFields, &b)
	for _, f := range []string{"key", "level"} {
		x, _ := json.Marshal(a[f])
		y, _ := json.Marshal(b[f])
		if string(x) != string(y) {
			return false
		}
	}
	return true
}

// editCluster is one cluster of a draft as cluster_edit holds it.
type editCluster struct {
	id     string
	parent string // a cluster's chunk id, or the draft root's
	key    string
	title  string
	level  int
	// members is every member of the cluster's subtree (as the clustering wrote it);
	// centroid the stored blob, replaced when the members change.
	members  []draftMember
	centroid []byte
}

// clusterDraftState is a draft: its clusters and (loose) chunks.
type clusterDraftState struct {
	path, docID, root string
	lens              string
	lensVersion       int
	embedModel        string
	clusters          map[string]*editCluster
	// loose is the (loose) chunk under a cluster or the root, by its parent's id.
	loose map[string]string
}

func (s *clusterDraftState) clone() *clusterDraftState {
	out := *s
	out.clusters = make(map[string]*editCluster, len(s.clusters))
	for id, c := range s.clusters {
		cc := *c
		cc.members = append([]draftMember(nil), c.members...)
		out.clusters[id] = &cc
	}
	return &out
}

// children is the clusters directly under parent, by chunk id.
func (s *clusterDraftState) children(parent string) []*editCluster {
	var out []*editCluster
	for _, c := range s.clusters {
		if c.parent == parent {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

// ancestors is the clusters above id, nearest first (the root is no cluster).
func (s *clusterDraftState) ancestors(id string) []string {
	var out []string
	for cur := s.clusters[id].parent; ; {
		c, ok := s.clusters[cur]
		if !ok || len(out) > len(s.clusters) {
			return out
		}
		out = append(out, cur)
		cur = c.parent
	}
}

// subtree is id and every cluster under it.
func (s *clusterDraftState) subtree(id string) []string {
	out := []string{id}
	for i := 0; i < len(out); i++ {
		for _, c := range s.children(out[i]) {
			out = append(out, c.id)
		}
	}
	return out
}

// looseCount is the size of id's (loose) bucket: its members in none of its child
// clusters, and none for a cluster with no child cluster (a leaf), as op=cluster
// counts it.
func (s *clusterDraftState) looseCount(id string) int {
	if len(s.children(id)) == 0 {
		return 0
	}
	return len(s.looseOf(id))
}

// looseOf is the members of cluster id in none of its child clusters: all of
// them for a leaf.
func (s *clusterDraftState) looseOf(id string) []draftMember {
	in := map[string]bool{}
	for _, c := range s.children(id) {
		for _, m := range c.members {
			in[m.ID] = true
		}
	}
	var out []draftMember
	for _, m := range s.clusters[id].members {
		if !in[m.ID] {
			out = append(out, m)
		}
	}
	return out
}

// ClusterEditReport is op=cluster_edit's answer.
type ClusterEditReport struct {
	Draft      string `json:"draft"`
	DocumentID string `json:"document_id"`
	Action     string `json:"action"`
	// Clusters are the clusters this call wrote (created or changed), Removed the
	// cluster chunks it deleted (merge).
	Clusters []clusterEditView `json:"clusters"`
	Removed  []string          `json:"removed,omitempty"`
}

// clusterEditView is one cluster written.
type clusterEditView struct {
	ChunkID string `json:"chunk_id"`
	Key     string `json:"key"`
	Title   string `json:"title"`
	Level   int    `json:"level"`
	Size    int    `json:"size"`
	Loose   int    `json:"loose"`
	Created bool   `json:"created,omitempty"`
}

// clusterEdit is Document op=cluster_edit.
func (d *Document) clusterEdit(ctx context.Context, in docInput) (tools.Result, error) {
	if in.Scope != "tenant" {
		return errValidation(clusterEditOp+": scope must be tenant: drafts are the tenant's", `Pass scope: "tenant".`), nil
	}
	if strings.TrimSpace(in.Draft) == "" {
		return errValidation(clusterEditOp+": draft is required", "Pass the draft's path ("+clusterDraftsPath+"/<name>) or its document id."), nil
	}
	key, mscope, refusal := d.clusterGateFor(ctx, clusterEditOp)
	if refusal != nil {
		return *refusal, nil
	}
	st, refusal, err := d.loadClusterDraft(ctx, key, strings.TrimSpace(in.Draft))
	if err != nil {
		return errFrom(clusterEditOp+": "+err.Error(), err), nil
	}
	if refusal != nil {
		return *refusal, nil
	}
	next := st.clone()
	edit := clusterEditPlan{act: in.Action}
	switch in.Action {
	case clusterEditMerge:
		refusal = next.merge(in, &edit)
	case clusterEditMove:
		refusal = next.move(in, &edit)
	case clusterEditSplit:
		refusal = d.planSplit(ctx, key, next, in, &edit)
	case clusterEditRename:
		refusal = next.rename(in, &edit)
	default:
		r := errValidation(fmt.Sprintf("%s: action %q is not merge, move, split or rename", clusterEditOp, in.Action),
			"Pass action merge {from_ids, into_id}, move {id, new_parent_id}, split {id, groups or k} or rename {id, name}.")
		refusal = &r
	}
	if refusal != nil {
		return *refusal, nil
	}
	if len(edit.recompute) > 0 {
		if refusal, err := d.recomputeCentroids(ctx, key, next, &edit); err != nil || refusal != nil {
			if err != nil {
				return errFrom(clusterEditOp+": "+err.Error(), err), nil
			}
			return *refusal, nil
		}
	}
	return d.applyClusterEdit(ctx, key, mscope, st, next, in, &edit)
}

// clusterEditPlan is what an action decided beyond the new state.
type clusterEditPlan struct {
	// act is the call's action, recorded on each cluster whose members it changed.
	act string
	// recompute: clusters whose members changed (their centroid is recomputed);
	// created: new clusters (split); figures: clusters whose figures change;
	// renamed: the cluster renamed, with its meaning when given.
	recompute map[string]bool
	created   map[string]bool
	figures   map[string]bool
	renamed   string
	meaning   *string
	// spread is each recomputed centroid's spread; vecs the lens vectors split
	// clustered with (nil when it took groups).
	spread map[string]float64
	// docs: the titles and briefs of the members read, for a new cluster's
	// exemplars.
	docs map[string]*statDoc
	vecs map[string]nodestats.Vector
}

func (p *clusterEditPlan) mark(set *map[string]bool, ids ...string) {
	if *set == nil {
		*set = map[string]bool{}
	}
	for _, id := range ids {
		(*set)[id] = true
	}
}

// loadClusterDraft reads the draft named by ref (a path under /taxonomies/.drafts, or
// a document id named there): its clusters (chunks with a live row) and (loose)
// chunks.
func (d *Document) loadClusterDraft(ctx context.Context, key sqlmem.ScopeKey, ref string) (*clusterDraftState, *tools.Result, error) {
	notDraft := func() (*clusterDraftState, *tools.Result, error) {
		r := errNotFound(fmt.Sprintf("%s: no draft %s", clusterEditOp, ref), "Name a draft op=cluster wrote: its path under "+clusterDraftsPath+" (path ls "+clusterDraftsPath+") or its document id.")
		return nil, &r, nil
	}
	st := &clusterDraftState{clusters: map[string]*editCluster{}, loose: map[string]string{}}
	if strings.HasPrefix(ref, "/") {
		canonical, err := normalizePath(ref)
		if err != nil {
			return notDraft()
		}
		parent, name, _ := splitPath(canonical)
		if parent != dirPrefix(clusterDraftsPath) || name == "" {
			return notDraft()
		}
		row, err := d.Store.DirentGet(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), parent, name)
		var nf *store.ErrNotFound
		switch {
		case err != nil && asNotFound(err, &nf):
			return notDraft()
		case err != nil:
			return nil, nil, err
		case row.Kind != "document":
			return notDraft()
		}
		var dr struct {
			DocumentID string `json:"document_id"`
		}
		_ = json.Unmarshal(row.ResourceRef, &dr)
		st.docID, st.path = dr.DocumentID, canonical
	} else {
		rows, err := d.Store.DirentListUnder(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), dirPrefix(clusterDraftsPath))
		if err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			var dr struct {
				DocumentID string `json:"document_id"`
			}
			_ = json.Unmarshal(r.ResourceRef, &dr)
			if r.Kind == "document" && dr.DocumentID == ref && r.ParentPath == dirPrefix(clusterDraftsPath) {
				st.docID, st.path = ref, clusterDraftsPath+"/"+r.Name
				break
			}
		}
		if st.docID == "" {
			return notDraft()
		}
	}
	res, err := d.query(ctx, key, `SELECT root_chunk_id FROM documents WHERE documents.deleted_at IS NULL AND id = ?`, st.docID)
	if err != nil {
		return nil, nil, err
	}
	if len(res.Rows) == 0 {
		return notDraft()
	}
	st.root = asStr(res.Rows[0][0])
	rows, err := d.query(ctx, key, `SELECT t.chunk_id, t.lens, t.lens_version, t.embed_model, t.centroid, t.members
		FROM taxonomy_draft_clusters t JOIN chunks c ON c.id = t.chunk_id AND c.deleted_at IS NULL
		WHERE t.document_id = ?`, st.docID)
	if err != nil {
		return nil, nil, err
	}
	chunks, err := d.query(ctx, key, `SELECT id, coalesce(parent_id, ''), title FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ?`, st.docID)
	if err != nil {
		return nil, nil, err
	}
	if rows.Truncated || chunks.Truncated {
		return nil, nil, errors.New("the draft's clusters were cut short")
	}
	if len(rows.Rows) == 0 {
		r := errBusiness(fmt.Sprintf("%s: %s has no clusters to edit", clusterEditOp, st.path), "Cluster again with op=cluster.")
		return nil, &r, nil
	}
	for _, r := range rows.Rows {
		members, err := decodeDraftMembers(asStr(r[5]))
		if err != nil {
			return nil, nil, fmt.Errorf("cluster %s: %w", asStr(r[0]), err)
		}
		st.clusters[asStr(r[0])] = &editCluster{id: asStr(r[0]), members: members, centroid: asBytes(r[4])}
		st.lens, st.lensVersion, st.embedModel = asStr(r[1]), asInt(r[2]), asStr(r[3])
	}
	for _, r := range chunks.Rows {
		id, parent, title := asStr(r[0]), asStr(r[1]), asStr(r[2])
		if c, ok := st.clusters[id]; ok {
			c.parent, c.title = parent, title
		} else if title == clusterLooseTitle && parent != "" {
			st.loose[parent] = id
		}
	}
	for id, c := range st.clusters {
		if c.parent != st.root && st.clusters[c.parent] == nil {
			return nil, nil, fmt.Errorf("cluster %s is under %q, neither the draft's root nor a cluster", id, c.parent)
		}
		c.level = len(st.ancestors(id)) + 1
		if c.level > len(st.clusters) {
			return nil, nil, fmt.Errorf("the clusters of %s form a cycle", st.path)
		}
		f, err := d.chunkFields(ctx, key, id)
		if err != nil {
			return nil, nil, err
		}
		c.key, _ = f["key"].(string)
	}
	return st, nil, nil
}

// editRefusal is a validation refusal of cluster_edit.
func editRefusal(msg, fix string) *tools.Result {
	r := errValidation(clusterEditOp+": "+msg, fix)
	return &r
}

// clusterOf refuses an id that is no cluster of the draft.
func (s *clusterDraftState) clusterOf(field, id string) (*editCluster, *tools.Result) {
	if id == "" {
		return nil, editRefusal(field+" is required", "Pass a cluster's chunk id from the draft (get_document, or op=cluster's chunk_id).")
	}
	c, ok := s.clusters[id]
	if !ok {
		return nil, editRefusal(fmt.Sprintf("%s: %s is no cluster of %s", field, id, s.path), "Pass a cluster's chunk id from this draft; a (loose) chunk is no cluster.")
	}
	return c, nil
}

// moveMembers takes ms out of the clusters above from that are not above to (or
// to itself), and adds them to the clusters above to (and to itself) that were not
// above from; to may be the root. It returns the clusters whose members changed.
func (s *clusterDraftState) moveMembers(ms []draftMember, from []string, to string) []string {
	toChain := []string{}
	if _, ok := s.clusters[to]; ok {
		toChain = append([]string{to}, s.ancestors(to)...)
	}
	inTo, inFrom := toSet(toChain), toSet(from)
	gone := map[string]bool{}
	for _, m := range ms {
		gone[m.ID] = true
	}
	var changed []string
	for _, a := range from {
		if inTo[a] {
			continue
		}
		c := s.clusters[a]
		kept := c.members[:0:0]
		for _, m := range c.members {
			if !gone[m.ID] {
				kept = append(kept, m)
			}
		}
		c.members = kept
		changed = append(changed, a)
	}
	for _, a := range toChain {
		if inFrom[a] {
			continue
		}
		c := s.clusters[a]
		c.members = unionMembers(c.members, ms)
		changed = append(changed, a)
	}
	return changed
}

// unionMembers is a ∪ b by id, sorted, without margins: a cluster whose members
// changed is no longer the clustering's, so no margin of it holds.
func unionMembers(a, b []draftMember) []draftMember {
	seen := map[string]bool{}
	var out []draftMember
	for _, set := range [][]draftMember{a, b} {
		for _, m := range set {
			if !seen[m.ID] {
				seen[m.ID] = true
				out = append(out, draftMember{ID: m.ID})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *clusterDraftState) merge(in docInput, p *clusterEditPlan) *tools.Result {
	into, r := s.clusterOf("into_id", in.IntoID)
	if r != nil {
		return r
	}
	if len(in.FromIDs) == 0 {
		return editRefusal("from_ids is required", "Pass the clusters to merge into into_id.")
	}
	seen := map[string]bool{into.id: true}
	for _, id := range in.FromIDs {
		c, r := s.clusterOf("from_ids", id)
		if r != nil {
			return r
		}
		if seen[id] {
			return editRefusal(fmt.Sprintf("from_ids: %s is named twice, or is into_id", id), "Name each cluster once, and not into_id.")
		}
		seen[id] = true
		if c.level != into.level {
			return editRefusal(fmt.Sprintf("from_ids: %s is at level %d, into_id at level %d", id, c.level, into.level),
				"Merge clusters of one level; move one first to change its level.")
		}
	}
	for _, id := range in.FromIDs {
		from := s.clusters[id]
		// Its child clusters stay clusters, now under into: the same level.
		for _, ch := range s.children(id) {
			ch.parent = into.id
		}
		oldChain := s.ancestors(id)
		p.mark(&p.recompute, s.moveMembers(from.members, oldChain, into.parent)...)
		into.members = unionMembers(into.members, from.members)
		delete(s.clusters, id)
		delete(s.loose, id) // its (loose) chunk goes with the cluster's chunk
	}
	p.mark(&p.recompute, into.id)
	p.mark(&p.figures, into.id)
	for id := range p.recompute {
		p.mark(&p.figures, id)
	}
	return nil
}

func (s *clusterDraftState) move(in docInput, p *clusterEditPlan) *tools.Result {
	c, r := s.clusterOf("id", in.ID)
	if r != nil {
		return r
	}
	to := in.NewParentID
	if to == "" || to == s.root {
		to = s.root
	} else if _, r := s.clusterOf("new_parent_id", to); r != nil {
		return r
	}
	if to == c.parent {
		return editRefusal(fmt.Sprintf("%s is already under %s", c.id, to), "Name another new_parent_id.")
	}
	sub := s.subtree(c.id)
	if toSet(sub)[to] {
		return editRefusal(fmt.Sprintf("%s is in %s's own subtree: the move would make a cycle", to, c.id), "Pass a new_parent_id outside the cluster's subtree, or omit it for the draft's root.")
	}
	newLevel := 1
	if pc, ok := s.clusters[to]; ok {
		newLevel = pc.level + 1
	}
	delta := newLevel - c.level
	for _, id := range sub {
		if s.clusters[id].level+delta > nodestats.TreeMaxLevels {
			return editRefusal(fmt.Sprintf("the move puts %s at level %d, deeper than %d", id, s.clusters[id].level+delta, nodestats.TreeMaxLevels),
				"Move a smaller subtree, or under a shallower cluster.")
		}
	}
	oldChain := s.ancestors(c.id)
	c.parent = to
	p.mark(&p.recompute, s.moveMembers(c.members, oldChain, to)...)
	for _, id := range sub {
		s.clusters[id].level += delta
	}
	p.mark(&p.figures, sub...)
	for id := range p.recompute {
		p.mark(&p.figures, id)
	}
	return nil
}

func (s *clusterDraftState) rename(in docInput, p *clusterEditPlan) *tools.Result {
	c, r := s.clusterOf("id", in.ID)
	if r != nil {
		return r
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || strings.ContainsAny(name, "\n\r") || name == clusterLooseTitle {
		return editRefusal("name is required: one line, and not "+clusterLooseTitle, "Pass the cluster's new name.")
	}
	c.title, p.renamed, p.meaning = name, c.id, in.Meaning
	return nil
}

// planSplit carves new child clusters out of id's loose members.
func (d *Document) planSplit(ctx context.Context, key sqlmem.ScopeKey, s *clusterDraftState, in docInput, p *clusterEditPlan) *tools.Result {
	c, r := s.clusterOf("id", in.ID)
	if r != nil {
		return r
	}
	if c.level+1 > nodestats.TreeMaxLevels {
		return editRefusal(fmt.Sprintf("%s is at level %d: a split would make level %d, deeper than %d", c.id, c.level, c.level+1, nodestats.TreeMaxLevels),
			"Split a shallower cluster.")
	}
	loose := s.looseOf(c.id)
	looseSet := map[string]bool{}
	for _, m := range loose {
		looseSet[m.ID] = true
	}
	var groups [][]string
	switch {
	case len(in.Groups) > 0 && len(in.K) > 0:
		return editRefusal("pass groups or k, not both", "Pass groups (document ids per new cluster) or k: [n].")
	case len(in.Groups) > 0:
		if len(in.Groups) > nodestats.TreeTopKMax {
			return editRefusal(fmt.Sprintf("groups has %d groups, at most %d", len(in.Groups), nodestats.TreeTopKMax), "Split into fewer groups.")
		}
		taken := map[string]bool{}
		for i, g := range in.Groups {
			if len(g) == 0 {
				return editRefusal(fmt.Sprintf("groups[%d] is empty", i), "Give each group at least one document id.")
			}
			for _, id := range g {
				switch {
				case taken[id]:
					return editRefusal(fmt.Sprintf("groups: %s is in two groups", id), "The groups must not overlap.")
				case !looseSet[id]:
					return editRefusal(fmt.Sprintf("groups: %s is no loose member of %s", id, c.id),
						"Group the cluster's members in none of its child clusters; move a child cluster's members by merging or moving it.")
				}
				taken[id] = true
			}
			groups = append(groups, append([]string(nil), g...))
		}
	case len(in.K) > 0:
		if len(in.K) != 1 || in.K[0] < 2 || in.K[0] > nodestats.TreeTopKMax {
			return editRefusal(fmt.Sprintf("k must be one number from 2 to %d, as [n]", nodestats.TreeTopKMax), "Pass k: [2] to split in two.")
		}
		var refusal *tools.Result
		groups, refusal = d.splitByK(ctx, key, s, c, loose, in, p)
		if refusal != nil {
			return refusal
		}
	default:
		return editRefusal("split needs groups or k", "Pass groups (document ids per new cluster) or k: [n].")
	}
	if len(s.clusters)+len(groups) > clusterMaxChunks {
		return editRefusal(fmt.Sprintf("the draft would hold %d clusters, at most %d", len(s.clusters)+len(groups), clusterMaxChunks), "Split into fewer groups.")
	}
	keys := map[string]bool{}
	for _, x := range s.clusters {
		keys[x.key] = true
	}
	n := 0
	for i, g := range groups {
		ck := ""
		for ck == "" || keys[ck] {
			n++
			ck = c.key + "." + strconv.Itoa(n)
		}
		keys[ck] = true
		ms := make([]draftMember, 0, len(g))
		for _, id := range g {
			ms = append(ms, draftMember{ID: id})
		}
		sort.Slice(ms, func(a, b int) bool { return ms[a].ID < ms[b].ID })
		id := "new:" + strconv.Itoa(i)
		s.clusters[id] = &editCluster{id: id, parent: c.id, key: ck, level: c.level + 1, members: ms,
			title: fmt.Sprintf("%s — part %d", c.title, i+1)}
		p.mark(&p.created, id)
		p.mark(&p.recompute, id)
		p.mark(&p.figures, id)
	}
	p.mark(&p.figures, c.id)
	return nil
}

// splitByK groups the loose members that have a vector in the lens into in.K[0]
// clusters by spherical k-means (nodestats.Split, k fixed, every group kept).
func (d *Document) splitByK(ctx context.Context, key sqlmem.ScopeKey, s *clusterDraftState, c *editCluster, loose []draftMember, in docInput, p *clusterEditPlan) ([][]string, *tools.Result) {
	k := in.K[0]
	ids := make([]string, len(loose))
	for i, m := range loose {
		ids[i] = m.ID
	}
	lens, refusal, err := d.editLens(ctx, key, s)
	if err == nil && refusal == nil {
		p.vecs, p.docs, err = d.editVectors(ctx, key, lens, s.embedModel, ids)
	}
	if err != nil {
		r := errFrom(clusterEditOp+": "+err.Error(), err)
		return nil, &r
	}
	if refusal != nil {
		return nil, refusal
	}
	var members []nodestats.Member
	for _, id := range ids {
		if v, ok := p.vecs[id]; ok {
			members = append(members, nodestats.Member{ID: id, Vec: v})
		}
	}
	if len(members) < k {
		return nil, editRefusal(fmt.Sprintf("%s has %d loose members with a vector in the lens, fewer than k = %d", c.id, len(members), k), "Pass a smaller k, or groups.")
	}
	seed := uint64(clusterEditSeed)
	if in.Seed != nil && *in.Seed >= 0 {
		seed = uint64(*in.Seed)
	}
	opts := nodestats.DefaultSplitOptions(seed)
	opts.KMin, opts.KMax, opts.MinGroup, opts.MinNodeMembers, opts.StabilityRuns = k, k, 1, k, 0
	res, err := nodestats.Split(members, opts)
	if err != nil {
		r := errFrom(clusterEditOp+": "+err.Error(), err)
		return nil, &r
	}
	if res.K == 0 || len(res.Groups) < 2 {
		return nil, editRefusal(fmt.Sprintf("the loose members of %s do not split into %d groups in the lens", c.id, k), "Pass a smaller k, or groups.")
	}
	out := make([][]string, len(res.Groups))
	for i, g := range res.Groups {
		out[i] = g.Members
	}
	return out, nil
}

// editLens is the draft's lens as it stands, refused lens_unavailable when it
// cannot be used, was refitted since the draft, or the embed model changed since.
func (d *Document) editLens(ctx context.Context, key sqlmem.ScopeKey, s *clusterDraftState) (*planLens, *tools.Result, error) {
	refuse := func(why string) (*planLens, *tools.Result, error) {
		r := errBusiness(fmt.Sprintf("%s: %s%s (%s); nothing was changed", clusterEditOp, lensUnavailablePrefix, s.lens, why),
			"Cluster again in the lens as it stands (op=cluster), and edit that draft; rename needs no lens.")
		return nil, &r, nil
	}
	if note := d.nodeStatsVectorsNote(); note != "" {
		return refuse(note)
	}
	if model := d.projectionModel(); model != s.embedModel {
		return refuse(fmt.Sprintf("the draft was clustered with embed model %q, the scope's is now %q", s.embedModel, model))
	}
	read, ok := d.tenantOntologyRead(ctx)
	if !ok || read.partial {
		return nil, nil, errors.New("the tenant ontology could not be read completely")
	}
	if !read.Confirmed {
		return refuse("the tenant ontology is not confirmed")
	}
	l, err := d.resolveLens(ctx, key, read, s.lens, s.embedModel)
	if err != nil {
		return nil, nil, err
	}
	if !l.usable() {
		return refuse(l.unavailable)
	}
	if v := l.versionOrZero(); v != s.lensVersion {
		return refuse(fmt.Sprintf("its basis was refitted since the draft: v%d then, v%d now", s.lensVersion, v))
	}
	return l, nil, nil
}

// editVectors is each of ids with its vector in lens (those with none left out),
// and their titles and briefs.
func (d *Document) editVectors(ctx context.Context, key sqlmem.ScopeKey, lens *planLens, model string, ids []string) (map[string]nodestats.Vector, map[string]*statDoc, error) {
	tierCol := d.tableHasColumn(ctx, key, "chunk_annotations", "tier")
	docs := map[string]*statDoc{}
	if err := d.loadStatDocs(ctx, key, ids, docs, tierCol); err != nil {
		return nil, nil, err
	}
	raw, err := d.loadNodeStatsVectors(ctx, key, direntTenant(ctx), &nodeStatsPlan{docs: docs, model: model, tierCol: tierCol})
	if err != nil {
		return nil, nil, err
	}
	dim := commonDim(raw)
	out := map[string]nodestats.Vector{}
	for _, id := range ids {
		if v, ok := raw[id]; !ok || !usableMisfitVector(v, dim) {
			continue
		}
		if lv, ok := lens.vector(id, raw); ok {
			out[id] = lv
		}
	}
	return out, docs, nil
}

// recomputeCentroids sets each recomputed cluster's centroid to the normalised mean
// of its members' vectors in the draft's lens.
func (d *Document) recomputeCentroids(ctx context.Context, key sqlmem.ScopeKey, s *clusterDraftState, p *clusterEditPlan) (*tools.Result, error) {
	var ids []string
	need := map[string]bool{}
	for id := range p.recompute {
		for _, m := range s.clusters[id].members {
			if !need[m.ID] {
				need[m.ID] = true
				ids = append(ids, m.ID)
			}
		}
	}
	sort.Strings(ids)
	if p.vecs == nil || !hasAll(p.vecs, p.docs, ids) {
		lens, refusal, err := d.editLens(ctx, key, s)
		if err != nil || refusal != nil {
			return refusal, err
		}
		if p.vecs, p.docs, err = d.editVectors(ctx, key, lens, s.embedModel, ids); err != nil {
			return nil, err
		}
	}
	p.spread = map[string]float64{}
	for id := range p.recompute {
		c := s.clusters[id]
		var vecs []nodestats.Vector
		for _, m := range c.members {
			if v, ok := p.vecs[m.ID]; ok {
				vecs = append(vecs, v)
			}
		}
		cen, err := nodestats.CentroidOf(vecs)
		if err != nil {
			r := errBusiness(fmt.Sprintf("%s: cluster %s would have no centroid in the lens (%d of its %d members have a vector): %v; nothing was changed",
				clusterEditOp, c.key, len(vecs), len(c.members), err), "Leave those members loose, or group them with others.")
			return &r, nil
		}
		c.centroid = projection.EncodeFloat32s(float32s(cen.Unit))
		for i := range c.members {
			c.members[i].Margin = nil // the margin is the clustering's
		}
		p.spread[id] = cen.Spread()
	}
	return nil, nil
}

// hasAll reports whether every id was looked up already (a split's vectors cover
// its new clusters, never their ancestors).
func hasAll(vecs map[string]nodestats.Vector, docs map[string]*statDoc, ids []string) bool {
	for _, id := range ids {
		if _, ok := vecs[id]; ok {
			continue
		}
		if _, ok := docs[id]; !ok {
			return false
		}
	}
	return true
}

// editUndo is one chunk write's undo.
type editUndo struct {
	what string
	run  func() error
}

// clusterEditWriter applies the writes of one call on the caller's context.
type clusterEditWriter struct {
	d      *Document
	ctx    context.Context
	key    sqlmem.ScopeKey
	mscope store.MemoryScope
	docID  string
	undo   []editUndo
	done   int
}

// call runs one write through executeInput; out, when given, receives its answer.
func (w *clusterEditWriter) call(in docInput, raw json.RawMessage, out any) error {
	if w.d.beforeClusterEditWrite != nil {
		if err := w.d.beforeClusterEditWrite(w.done); err != nil {
			return err
		}
	}
	res, err := w.d.executeInput(w.ctx, in, raw)
	if err != nil {
		return err
	}
	if res.IsError {
		return errors.New(res.Text)
	}
	w.done++
	if out != nil {
		return json.Unmarshal([]byte(res.Text), out)
	}
	return nil
}

// create makes a chunk under parent and records its removal as the undo.
func (w *clusterEditWriter) create(parent, title, body string, fields map[string]any) (string, error) {
	f, _ := json.Marshal(fields)
	var out struct {
		ID string `json:"id"`
	}
	if err := w.call(docInput{Op: "create_chunk", Scope: "tenant", DocumentID: w.docID, ParentID: parent, Title: title, Body: body, Fields: f}, nil, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("create_chunk answered no id")
	}
	id := out.ID
	w.undo = append(w.undo, editUndo{"remove the new chunk " + id, func() error {
		res, err := w.d.executeInput(withHardRemoval(w.ctx), docInput{Op: "delete_chunk", Scope: "tenant", ID: id}, nil)
		return resultErr(res, err)
	}})
	return id, nil
}

// move puts id under parent, recording the move back.
func (w *clusterEditWriter) move(id, parent string) error {
	row, ok, err := w.d.getChunkRow(w.ctx, w.key, id)
	if err != nil || !ok {
		return fmt.Errorf("chunk %s could not be read: %v", id, err)
	}
	if err := w.call(docInput{Op: "move_chunk", Scope: "tenant", ID: id, NewParentID: parent}, nil, nil); err != nil {
		return err
	}
	oldParent, oldPos := row.ParentID, row.Position
	w.undo = append(w.undo, editUndo{"move " + id + " back", func() error {
		res, err := w.d.executeInput(w.ctx, docInput{Op: "move_chunk", Scope: "tenant", ID: id, NewParentID: oldParent, Position: &oldPos}, nil)
		return resultErr(res, err)
	}})
	return nil
}

// remove deletes id's subtree (restorable), recording its restore.
func (w *clusterEditWriter) remove(id string) error {
	if err := w.call(docInput{Op: "delete_chunk", Scope: "tenant", ID: id}, nil, nil); err != nil {
		return err
	}
	w.undo = append(w.undo, editUndo{"restore " + id, func() error {
		res, err := w.d.restoreChunk(w.ctx, w.key, w.mscope, id)
		return resultErr(res, err)
	}})
	return nil
}

// update writes id's title, body and fields (each when given), recording the old
// ones.
func (w *clusterEditWriter) update(id string, title, body *string, fields map[string]any) error {
	row, ok, err := w.d.getChunkRow(w.ctx, w.key, id)
	if err != nil || !ok {
		return fmt.Errorf("chunk %s could not be read: %v", id, err)
	}
	cb, err := w.d.readBody(w.ctx, w.mscope, w.key, id)
	if err != nil {
		return err
	}
	in := docInput{Op: "update_chunk", Scope: "tenant", ID: id}
	raw := map[string]any{"op": "update_chunk", "scope": "tenant", "id": id}
	if title != nil {
		in.Title, raw["title"] = *title, *title
	}
	if body != nil {
		in.Body, raw["body"] = *body, *body
	}
	if fields != nil {
		f, _ := json.Marshal(fields)
		in.Fields, raw["fields"] = f, json.RawMessage(f)
	}
	rev := row.Revision
	in.Revision, raw["revision"] = &rev, rev
	b, _ := json.Marshal(raw)
	if err := w.call(in, b, nil); err != nil {
		return err
	}
	old := cb
	oldTitle := row.Title
	w.undo = append(w.undo, editUndo{"write " + id + " back", func() error {
		cur, ok, err := w.d.getChunkRow(w.ctx, w.key, id)
		if err != nil || !ok {
			return fmt.Errorf("chunk %s could not be read: %v", id, err)
		}
		r := cur.Revision
		fields := old.Fields
		if len(fields) == 0 {
			fields = json.RawMessage("null")
		}
		back := map[string]any{"op": "update_chunk", "scope": "tenant", "id": id, "revision": r,
			"title": oldTitle, "body": old.Body, "fields": fields}
		in := docInput{Op: "update_chunk", Scope: "tenant", ID: id, Title: oldTitle, Body: old.Body, Fields: old.Fields, Revision: &r}
		b, _ := json.Marshal(back)
		res, err := w.d.executeInput(w.ctx, in, b)
		return resultErr(res, err)
	}})
	return nil
}

func resultErr(res tools.Result, err error) error {
	if err != nil {
		return err
	}
	if res.IsError {
		return errors.New(res.Text)
	}
	return nil
}

// rollback runs the undos newest first, and says what could not be undone.
func (w *clusterEditWriter) rollback() string {
	var failed []string
	for i := len(w.undo) - 1; i >= 0; i-- {
		if err := w.undo[i].run(); err != nil {
			failed = append(failed, w.undo[i].what+": "+err.Error())
		}
	}
	return strings.Join(failed, "; ")
}

// applyClusterEdit writes the difference between st and next (see the file comment
// for the order and the undo).
func (d *Document) applyClusterEdit(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, st, next *clusterDraftState, in docInput, p *clusterEditPlan) (tools.Result, error) {
	w := &clusterEditWriter{d: d, ctx: withClusterEdit(ctx), key: key, mscope: mscope, docID: st.docID}
	ans := ClusterEditReport{Draft: st.path, DocumentID: st.docID, Action: in.Action, Clusters: []clusterEditView{}}
	written, err := w.chunks(st, next, p, &ans)
	if err == nil {
		err = d.saveEditRows(ctx, key, st, next, p, written)
	}
	if err != nil {
		why := err.Error()
		if left := w.rollback(); left != "" {
			why += "; undoing the chunk writes failed too: " + left
		}
		return errBusiness(fmt.Sprintf("%s: cluster_edit_failed: %s; the draft was left as it was", clusterEditOp, why), "Retry the call."), nil
	}
	sort.Slice(ans.Clusters, func(i, j int) bool { return ans.Clusters[i].Key < ans.Clusters[j].Key })
	sort.Strings(ans.Removed)
	return jsonResult(ans)
}

// chunks makes the chunk writes: new clusters, moves, deletes, then the fields of
// every cluster whose figures changed, then the (loose) chunks. written maps a new
// cluster's placeholder id to its chunk id.
func (w *clusterEditWriter) chunks(st, next *clusterDraftState, p *clusterEditPlan, ans *ClusterEditReport) (map[string]string, error) {
	written := map[string]string{}
	created := sortedEditIDs(p.created)
	for _, id := range created {
		c := next.clusters[id]
		fields := w.figures(next, c, p, nil)
		cid, err := w.create(c.parent, c.title, w.d.exemplarsOf(c, p), fields)
		if err != nil {
			return nil, err
		}
		written[id] = cid
		ans.Clusters = append(ans.Clusters, w.view(next, c, cid, true))
	}
	for _, id := range sortedClusterIDs(next) {
		if p.created[id] {
			continue
		}
		if c, was := next.clusters[id], st.clusters[id]; c.parent != was.parent {
			if err := w.move(id, c.parent); err != nil {
				return nil, err
			}
		}
	}
	for _, id := range sortedClusterIDs(st) {
		if _, kept := next.clusters[id]; !kept {
			if err := w.remove(id); err != nil {
				return nil, err
			}
			ans.Removed = append(ans.Removed, id)
		}
	}
	for _, id := range sortedClusterIDs(next) {
		c := next.clusters[id]
		if p.created[id] || (!p.figures[id] && p.renamed != id) {
			continue
		}
		var title *string
		var fields map[string]any
		if p.renamed == id {
			title = &c.title
		}
		if p.figures[id] || (p.renamed == id && p.meaning != nil) {
			old, err := w.d.chunkFields(w.ctx, w.key, id)
			if err != nil {
				return nil, err
			}
			fields = old
			if p.figures[id] {
				fields = w.figures(next, c, p, old)
			}
			if p.renamed == id && p.meaning != nil {
				fields["meaning"] = *p.meaning
			}
		}
		if err := w.update(id, title, nil, fields); err != nil {
			return nil, err
		}
		ans.Clusters = append(ans.Clusters, w.view(next, c, id, false))
	}
	return written, w.looseChunks(st, next, p, written)
}

// figures is c's fields after the edit: old's with key, level, size and loose set,
// and, when its members changed, its spread recomputed and the clustering's own
// figures dropped.
func (w *clusterEditWriter) figures(s *clusterDraftState, c *editCluster, p *clusterEditPlan, old map[string]any) map[string]any {
	f := map[string]any{}
	for k, v := range old {
		f[k] = v
	}
	f["key"], f["level"], f["size"], f["loose"] = c.key, c.level, len(c.members), s.looseCount(c.id)
	if p.recompute[c.id] {
		f["spread"] = p.spread[c.id]
		for _, k := range []string{"clustered", "stability", "terms", "overlap"} {
			delete(f, k)
		}
		f["edited"] = p.act
	}
	return f
}

func (w *clusterEditWriter) view(s *clusterDraftState, c *editCluster, chunkID string, created bool) clusterEditView {
	return clusterEditView{ChunkID: chunkID, Key: c.key, Title: c.title, Level: c.level, Size: len(c.members), Loose: s.looseCount(c.id), Created: created}
}

// exemplarsOf is a new cluster's body: its members nearest its centre, as op=cluster
// writes them.
func (d *Document) exemplarsOf(c *editCluster, p *clusterEditPlan) string {
	var members []nodestats.Member
	for _, m := range c.members {
		if v, ok := p.vecs[m.ID]; ok {
			members = append(members, nodestats.Member{ID: m.ID, Vec: v})
		}
	}
	cen, err := nodestats.CentroidOf(memberVecs(members))
	if err != nil {
		return ""
	}
	top, err := nodestats.Exemplars(cen, members, clusterExemplars)
	if err != nil {
		return ""
	}
	ex := make([]splitDoc, 0, len(top))
	for _, t := range top {
		sd := splitDoc{DocumentID: t.ID, Similarity: t.Score}
		if doc := p.docs[t.ID]; doc != nil {
			sd.Title, sd.Brief = doc.title, doc.brief
		}
		ex = append(ex, sd)
	}
	return exemplarBody(ex)
}

func memberVecs(ms []nodestats.Member) []nodestats.Vector {
	out := make([]nodestats.Vector, len(ms))
	for i, m := range ms {
		out[i] = m.Vec
	}
	return out
}

// looseChunks brings each cluster's (loose) chunk in line with its loose count:
// written, created or removed. The root's never changes: an edit moves members
// between clusters, never out of every level-1 cluster.
func (w *clusterEditWriter) looseChunks(st, next *clusterDraftState, p *clusterEditPlan, written map[string]string) error {
	for _, id := range sortedClusterIDs(next) {
		if p.created[id] {
			continue
		}
		n := next.looseCount(id)
		if _, existed := st.clusters[id]; existed && n == st.looseCount(id) {
			continue
		}
		lc, has := next.loose[id]
		fields := map[string]any{"size": n}
		body := fmt.Sprintf("%d documents here are in no stable cluster.", n)
		switch {
		case n == 0 && has:
			if err := w.remove(lc); err != nil {
				return err
			}
		case n > 0 && has:
			if err := w.update(lc, nil, &body, fields); err != nil {
				return err
			}
		case n > 0:
			if _, err := w.create(id, clusterLooseTitle, body, fields); err != nil {
				return err
			}
		}
	}
	return nil
}

// saveEditRows writes the side table in one transaction: the rows of the removed
// clusters go, the rows of the clusters whose members changed (and the new ones)
// are written anew.
func (d *Document) saveEditRows(ctx context.Context, key sqlmem.ScopeKey, st, next *clusterDraftState, p *clusterEditPlan, written map[string]string) error {
	now := time.Now().UnixNano()
	return d.withSqlTxn(ctx, key, func(txnID string) error {
		if d.beforeClusterEditRows != nil {
			if err := d.beforeClusterEditRows(); err != nil {
				return err
			}
		}
		for _, id := range sortedClusterIDs(st) {
			if _, kept := next.clusters[id]; !kept {
				if err := d.execTxn(ctx, txnID, `DELETE FROM taxonomy_draft_clusters WHERE chunk_id = ?`, id); err != nil {
					return err
				}
			}
		}
		for _, id := range sortedEditIDs(p.recompute) {
			c := next.clusters[id]
			chunkID := id
			if w, ok := written[id]; ok {
				chunkID = w
			}
			members, _ := json.Marshal(c.members)
			if err := d.execTxn(ctx, txnID, `DELETE FROM taxonomy_draft_clusters WHERE chunk_id = ?`, chunkID); err != nil {
				return err
			}
			if err := d.execTxn(ctx, txnID, `INSERT INTO taxonomy_draft_clusters
				(chunk_id, document_id, lens, lens_version, embed_model, centroid, members, computed_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, chunkID, st.docID, st.lens, st.lensVersion, st.embedModel,
				c.centroid, string(members), now); err != nil {
				return err
			}
		}
		return nil
	})
}

func sortedEditIDs(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// sortedClusterIDs is s's clusters, shallowest first (a new cluster's parent is
// written before it), then by id.
func sortedClusterIDs(s *clusterDraftState) []string {
	out := make([]string, 0, len(s.clusters))
	for id := range s.clusters {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := s.clusters[out[i]], s.clusters[out[j]]
		if a.level != b.level {
			return a.level < b.level
		}
		return a.id < b.id
	})
	return out
}

package builtin

// document_cluster_figures.go — op=cluster's figures (RFC HU §6, plan choices 5–7).
//
// PER CLUSTER: its size (sampled and routed members), spread, stability, five
// exemplars (the sampled members nearest its centre, with their briefs), up to ten
// distinctive terms (the members' briefs and abstracts against the sibling
// clusters', node_stats' text), its overlap with each scheme compared (the three
// top-level concepts holding the largest share of its members, and the share under
// none) and a suggested name (node_stats split's rule). The centroid is never
// returned.
//
// OVERALL: level 1's silhouette (about 0.5 even on structureless data, so it is read
// beside stability and coverage, never alone), coverage (the share of the clustered
// and routed documents in a kept level-1 cluster), the clusters found and kept per
// level, and AGREEMENT — the adjusted Rand index of the level-1 clusters against each
// scheme compared (level-1 cluster against top-level concept). A loose document, one
// the scheme places under no top-level concept and one it places under several are
// left out of the index and counted.
//
// SCHEMES COMPARED. The schemes in force whose projected classes meet the call's
// projects (every scheme when projects is not given): an alternative taxonomy is
// checked for being alternative against the ones that arrange the same things.
//
// Figures are over the sampled members only: a routed document has no part in
// exemplars, terms, overlap or the indexes (plan choice 2).

import (
	"context"
	"sort"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/memory/nodestats"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

const (
	// clusterExemplars and clusterOverlapTop: five exemplars, three concepts per
	// scheme in a cluster's overlap (RFC HU §6, plan choice 5).
	clusterExemplars  = 5
	clusterOverlapTop = 3
	// clusterMaxChunks bounds the cluster chunks of a draft (plan choice 8).
	clusterMaxChunks = 500
)

// clusterView is one kept cluster in the answer.
type clusterView struct {
	Key   string `json:"key"`
	Level int    `json:"level"`
	Name  string `json:"name"`
	// Size counts the cluster's sampled and routed members; Clustered the sampled.
	Size      int              `json:"size"`
	Clustered int              `json:"clustered"`
	Spread    float64          `json:"spread"`
	Stability float64          `json:"stability"`
	Exemplars []splitDoc       `json:"exemplars"`
	Terms     []string         `json:"terms"`
	Overlap   []clusterOverlap `json:"overlap,omitempty"`
	// K and Silhouette say how the cluster was clustered again (absent on a leaf);
	// Loose counts its members in none of its kept children.
	K          int           `json:"k,omitempty"`
	Silhouette *float64      `json:"silhouette,omitempty"`
	Loose      int           `json:"loose,omitempty"`
	Truncated  bool          `json:"truncated,omitempty"`
	Children   []clusterView `json:"children,omitempty"`
	// ChunkID is the cluster's chunk in the draft, once written.
	ChunkID string `json:"chunk_id,omitempty"`
}

// clusterOverlap is a cluster's overlap with one scheme.
type clusterOverlap struct {
	Scheme   string         `json:"scheme"`
	Concepts []clusterShare `json:"concepts"`
	Unplaced float64        `json:"unplaced"`
}

// clusterShare is the share of a cluster's members under one top-level concept.
type clusterShare struct {
	NodeID string  `json:"node_id"`
	Name   string  `json:"name"`
	Tag    string  `json:"tag"`
	Share  float64 `json:"share"`
}

// clusterOverall is the figures of the whole tree.
type clusterOverall struct {
	K          int      `json:"k"`
	Silhouette *float64 `json:"silhouette,omitempty"`
	Coverage   float64  `json:"coverage"`
	Found      []int    `json:"found"`
	Kept       []int    `json:"kept"`
	// Truncated: the budget cut a level below the first; LevelsCut: levels left out
	// of the tree to keep the draft within clusterMaxChunks cluster chunks.
	Truncated bool                `json:"truncated,omitempty"`
	LevelsCut int                 `json:"levels_cut,omitempty"`
	Agreement []clusterAgreement  `json:"agreement"`
	Compare   []clusterComparison `json:"compare,omitempty"`
}

// clusterAgreement is the level-1 clusters against one scheme's top-level concepts.
// ARI is absent when fewer than two documents could be compared.
type clusterAgreement struct {
	Scheme      string   `json:"scheme"`
	ARI         *float64 `json:"ari,omitempty"`
	Compared    int      `json:"compared"`
	Loose       int      `json:"loose"`
	Unplaced    int      `json:"unplaced"`
	MultiPlaced int      `json:"multi_placed"`
}

// clusterFig is the figures of one run.
type clusterFig struct {
	overall   *clusterOverall
	views     []clusterView
	rootLoose int
}

// clusterScheme is one scheme compared: its top-level concepts and, per document of
// the corpus it places, the indexes of the top-level concepts it is under.
type clusterScheme struct {
	name string
	tops []memrank.OntologyConcept
	of   map[string][]int
}

// clusterFigures computes the figures of run (see the file comment).
func (d *Document) clusterFigures(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, ci clusterInputs, run *clusterRun) (*clusterFig, error) {
	schemes, err := d.clusterSchemes(ctx, key, read, ci, run.corpus.unrestricted)
	if err != nil {
		return nil, err
	}
	t := &run.tree
	cut := cutClusterLevels(t)
	f := &clusterFig{overall: &clusterOverall{K: t.Root.K, Found: t.Found, Kept: t.Kept, Truncated: t.Truncated, LevelsCut: cut,
		Agreement: []clusterAgreement{}}}
	if t.Root.K > 0 {
		s := t.Root.Silhouette
		f.overall.Silhouette = &s
	}
	fb := clusterFigBuilder{c: run.corpus, routed: &run.routed, schemes: schemes}
	f.views = fb.views(&t.Root)
	f.rootLoose = len(t.Root.Loose) + len(run.routed.loose[""])
	covered := 0
	for _, v := range f.views {
		covered += v.Size
	}
	if n := len(run.corpus.members) + run.routed.n; n > 0 {
		f.overall.Coverage = float64(covered) / float64(n)
	}
	labels := levelOneLabels(t)
	for _, s := range schemes {
		f.overall.Agreement = append(f.overall.Agreement, s.agreement(labels, len(t.Root.Loose)))
	}
	return f, nil
}

// cutClusterLevels drops the deepest levels of t until its kept clusters fit in
// clusterMaxChunks, and returns how many it dropped. A node whose children are
// dropped becomes a leaf: its loose bucket goes with them.
func cutClusterLevels(t *nodestats.Tree) int {
	perLevel := make([]int, nodestats.TreeMaxLevels+1)
	var count func(n *nodestats.TreeNode)
	count = func(n *nodestats.TreeNode) {
		for i := range n.Children {
			perLevel[n.Children[i].Level]++
			count(&n.Children[i])
		}
	}
	count(&t.Root)
	total, deepest := 0, 0
	for l, n := range perLevel {
		total += n
		if n > 0 {
			deepest = l
		}
	}
	cut := 0
	for total > clusterMaxChunks && deepest > 1 {
		var drop func(n *nodestats.TreeNode)
		drop = func(n *nodestats.TreeNode) {
			if n.Level == deepest-1 {
				n.Children, n.Loose = nil, nil
				return
			}
			for i := range n.Children {
				drop(&n.Children[i])
			}
		}
		drop(&t.Root)
		total -= perLevel[deepest]
		deepest--
		cut++
	}
	return cut
}

// clusterSchemes is the schemes compared (see the file comment), each with the
// top-level concepts every corpus document is under.
func (d *Document) clusterSchemes(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, ci clusterInputs, unrestricted *docReadList) ([]clusterScheme, error) {
	if !read.Confirmed {
		return nil, nil
	}
	live := forNewWrites(read)
	classes := describeOntologyRead(read).Classes
	var want map[string]bool
	if len(ci.Projects) > 0 {
		want = projectedClasses(ci.Projects, classes)
	}
	var picked []memrank.OntologyScheme
	for _, s := range live.Schemes {
		if want != nil && !meets(projectedClasses(s.Projects, classes), want) {
			continue
		}
		picked = append(picked, s)
	}
	if len(picked) == 0 {
		return nil, nil
	}
	membership, err := d.conceptMembership(ctx, key, picked, unrestricted)
	if err != nil {
		return nil, err
	}
	out := make([]clusterScheme, 0, len(picked))
	for _, s := range picked {
		cs := clusterScheme{name: s.Name, of: map[string][]int{}}
		for _, c := range s.Concepts {
			if len(c.Path) == 1 && c.ChunkID != "" {
				cs.tops = append(cs.tops, c)
			}
		}
		sort.Slice(cs.tops, func(i, j int) bool { return cs.tops[i].Tag < cs.tops[j].Tag })
		for i, c := range cs.tops {
			for doc := range membership.members[c.ChunkID] {
				cs.of[doc] = append(cs.of[doc], i)
			}
		}
		out = append(out, cs)
	}
	return out, nil
}

// meets reports whether two class sets share a class.
func meets(a, b map[string]bool) bool {
	for c := range a {
		if b[c] {
			return true
		}
	}
	return false
}

// levelOneLabels is each sampled member of a kept level-1 cluster with the cluster's
// key.
func levelOneLabels(t *nodestats.Tree) map[string]string {
	out := map[string]string{}
	for _, c := range t.Root.Children {
		for _, id := range c.Members {
			out[id] = c.Key
		}
	}
	return out
}

// agreement is the adjusted Rand index of labels (a document → its level-1 cluster)
// against s's top-level concepts.
func (s clusterScheme) agreement(labels map[string]string, loose int) clusterAgreement {
	out := clusterAgreement{Scheme: s.name, Loose: loose}
	ids := make([]string, 0, len(labels))
	for id := range labels {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var a, b []string
	for _, id := range ids {
		switch tops := s.of[id]; len(tops) {
		case 0:
			out.Unplaced++
		case 1:
			a, b = append(a, labels[id]), append(b, s.tops[tops[0]].ChunkID)
		default:
			out.MultiPlaced++
		}
	}
	out.Compared = len(a)
	if ari, ok := nodestats.AdjustedRand(a, b); ok {
		out.ARI = &ari
	}
	return out
}

// clusterFigBuilder builds the views of one run.
type clusterFigBuilder struct {
	c       *clusterCorpus
	routed  *clusterRouted
	schemes []clusterScheme
}

// views is n's kept children as the answer shows them.
func (b clusterFigBuilder) views(n *nodestats.TreeNode) []clusterView {
	out := make([]clusterView, 0, len(n.Children))
	for i := range n.Children {
		ch := &n.Children[i]
		var against [][]string
		for j := range n.Children {
			if j != i {
				against = append(against, b.texts(n.Children[j].Members))
			}
		}
		if len(against) == 0 && len(n.Loose) > 0 {
			against = append(against, b.texts(n.Loose))
		}
		out = append(out, b.view(ch, against))
	}
	return out
}

func (b clusterFigBuilder) view(n *nodestats.TreeNode, against [][]string) clusterView {
	v := clusterView{Key: n.Key, Level: n.Level, Size: len(n.Members) + len(b.routed.into[n.Key]), Clustered: len(n.Members),
		Spread: n.Spread(), Stability: n.Stability, Exemplars: []splitDoc{}, Terms: []string{}, Truncated: n.Truncated}
	if terms, err := nodestats.DistinctiveTerms(b.texts(n.Members), against, nodestats.TopTerms); err == nil {
		for _, t := range terms {
			v.Terms = append(v.Terms, t.Term)
		}
	}
	members := make([]nodestats.Member, 0, len(n.Members))
	for _, id := range n.Members {
		members = append(members, nodestats.Member{ID: id, Vec: b.c.vecs[id]})
	}
	if ex, err := nodestats.Exemplars(n.Centroid, members, clusterExemplars); err == nil {
		for _, e := range ex {
			sd := splitDoc{DocumentID: e.ID, Similarity: e.Score}
			if doc := b.c.docs[e.ID]; doc != nil {
				sd.Title, sd.Brief = doc.title, doc.brief
			}
			v.Exemplars = append(v.Exemplars, sd)
		}
	}
	v.Name = suggestedName(v.Terms, v.Exemplars)
	for _, s := range b.schemes {
		v.Overlap = append(v.Overlap, s.overlap(n.Members))
	}
	if len(n.Children) > 0 {
		v.K = n.K
		s := n.Silhouette
		v.Silhouette = &s
		v.Loose = len(n.Loose) + len(b.routed.loose[n.Key])
		v.Children = b.views(n)
	}
	return v
}

// texts is each document's brief and abstract, as node_stats reads them for terms.
func (b clusterFigBuilder) texts(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if d := b.c.docs[id]; d != nil {
			out = append(out, d.brief+"\n"+d.abstract)
		}
	}
	return out
}

// overlap is the share of members under each of s's top-level concepts, the
// clusterOverlapTop largest (ties by tag), and the share under none.
func (s clusterScheme) overlap(members []string) clusterOverlap {
	out := clusterOverlap{Scheme: s.name, Concepts: []clusterShare{}}
	if len(members) == 0 {
		return out
	}
	counts := make([]int, len(s.tops))
	unplaced := 0
	for _, id := range members {
		tops := s.of[id]
		if len(tops) == 0 {
			unplaced++
		}
		for _, i := range tops {
			counts[i]++
		}
	}
	order := make([]int, 0, len(s.tops))
	for i, n := range counts {
		if n > 0 {
			order = append(order, i)
		}
	}
	sort.SliceStable(order, func(x, y int) bool { return counts[order[x]] > counts[order[y]] })
	n := float64(len(members))
	for _, i := range order[:min(len(order), clusterOverlapTop)] {
		c := s.tops[i]
		out.Concepts = append(out.Concepts, clusterShare{NodeID: c.ChunkID, Name: c.Name, Tag: c.Tag, Share: float64(counts[i]) / n})
	}
	out.Unplaced = float64(unplaced) / n
	return out
}

// clusterComparison is the level-1 clusters against an earlier draft's. ARI is
// absent when fewer than two documents are in both; OnlyHere and OnlyThere count the
// documents clustered in one of the two alone.
type clusterComparison struct {
	Draft     string   `json:"draft"`
	ARI       *float64 `json:"ari,omitempty"`
	Compared  int      `json:"compared"`
	OnlyHere  int      `json:"only_here"`
	OnlyThere int      `json:"only_there"`
}

// compareWithDrafts compares run's level-1 clusters (sampled members) with each
// earlier draft's.
func compareWithDrafts(run *clusterRun, earlier []clusterEarlier) []clusterComparison {
	labels := levelOneLabels(&run.tree)
	ids := make([]string, 0, len(labels))
	for id := range labels {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []clusterComparison
	for _, e := range earlier {
		c := clusterComparison{Draft: e.path}
		var a, b []string
		for _, id := range ids {
			if there, ok := e.labels[id]; ok {
				a, b = append(a, labels[id]), append(b, there)
			} else {
				c.OnlyHere++
			}
		}
		c.Compared, c.OnlyThere = len(a), len(e.labels)-len(a)
		if ari, ok := nodestats.AdjustedRand(a, b); ok {
			c.ARI = &ari
		}
		out = append(out, c)
	}
	return out
}

package builtin

// document_cluster_corpus.go — which documents op=cluster clusters, their vectors in
// the lens, the sample and the routing of the rest (RFC HU P5, plan choices 1, 2).
//
// THE CORPUS. Every live document of the tenant scope every member may read
// (unrestrictedDocList, as node_stats), of the projects classes and their subclasses
// when projects is given, named at or under under_path when it is given; never the
// ontology document, an operational document, or a document named under
// /taxonomies/.drafts (an earlier draft is no thing the tenant's taxonomy arranges).
// Without projects every document counts, untyped ones included: the RFC clusters
// "the documents in a lens", and a corpus imported without classes is the common one.
//
// SKIPPED. A document with no document-level annotation (no_annotation), a
// metadata-only one (metadata_only, C9: counted, never averaged), one with no vector
// of the embed model (no_vector), one whose vector cannot be compared (unusable:
// another dimension, non-finite, zero) and one with nothing in the lens's span
// (lens_zero) are counted, never clustered.
//
// THE SAMPLE. At most clusterCorpusCap documents are clustered: above that, a sample
// drawn with the call's seed, the rest STREAMED afterwards in pages of the vector
// store's page size and routed down the finished tree (Tree.Route), so no more than
// the sample's vectors are held at once. A routed document counts in sizes and
// coverage, never in exemplars, terms, overlap or the Rand indexes.

import (
	"context"
	"errors"
	"math/rand/v2"
	"sort"
	"strings"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/memory/nodestats"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

const (
	// clusterCorpusCap is the most documents one call clusters (RFC HU §6).
	clusterCorpusCap = 20000
	// clusterSampleStream is the PCG stream of the corpus sample; ClusterTree's own
	// streams are offset by 1<<40 and up, so they never meet it.
	clusterSampleStream = 7
)

// clusterSkipped counts the documents of the corpus that were not clustered, by why.
type clusterSkipped struct {
	NoAnnotation int `json:"no_annotation"`
	MetadataOnly int `json:"metadata_only"`
	NoVector     int `json:"no_vector"`
	Unusable     int `json:"unusable"`
	LensZero     int `json:"lens_zero"`
}

// clusterCorpus is what the clustering reads.
type clusterCorpus struct {
	// ids is the corpus, sorted.
	ids []string
	// docs holds the sampled documents' titles and annotations; members are those of
	// them clustered, each with its vector in the lens; vecs the same by id.
	docs    map[string]*statDoc
	members []nodestats.Member
	vecs    map[string]nodestats.Vector
	// rest is each eligible document past the sample, by its root chunk; dim the raw
	// dimension the sample's vectors have.
	rest    map[string]string
	dim     int
	skipped clusterSkipped
	// unrestricted is every member's reading of the scope (nil: all of it).
	unrestricted *docReadList
}

// clusterRouted is what the routing of the documents past the sample added: per
// node key, the documents routed into the node (its subtree) and those left loose in
// it.
type clusterRouted struct {
	n     int
	into  map[string][]string
	loose map[string][]string
}

// clusterRun is one clustering.
type clusterRun struct {
	corpus *clusterCorpus
	lens   *planLens
	tree   nodestats.Tree
	routed clusterRouted
	// truncated: the budget ended level 1; nothing else of the run is set.
	truncated bool
}

// runCluster reads the corpus, clusters the sample within the budget and routes the
// rest. A store without vectors is store.ErrVectorUnsupported.
func (d *Document) runCluster(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, ci clusterInputs, lens *planLens, model string) (*clusterRun, error) {
	c, err := d.clusterCorpusOf(ctx, key, read, ci, lens, model)
	if err != nil {
		return nil, err
	}
	run := &clusterRun{corpus: c, lens: lens, routed: clusterRouted{into: map[string][]string{}, loose: map[string][]string{}}}
	bctx, cancel := context.WithTimeout(ctx, clusterTimeBudget)
	defer cancel()
	opts := nodestats.DefaultTreeOptions(uint64(ci.Seed))
	opts.Levels, opts.K, opts.MinSize, opts.Runs = ci.Levels, ci.K, ci.MinSize, ci.Runs
	run.tree, err = nodestats.ClusterTree(bctx, c.members, opts)
	if err != nil {
		if ctx.Err() == nil && bctx.Err() != nil {
			run.truncated = true
			return run, nil
		}
		return nil, err
	}
	if err := d.routeClusterRest(bctx, key, model, run); err != nil {
		if ctx.Err() == nil && bctx.Err() != nil {
			// Sizes and coverage count the routed documents: a routing the budget cut
			// would publish them short, so it is level 1 left unfinished.
			return &clusterRun{corpus: c, lens: lens, truncated: true}, nil
		}
		return nil, err
	}
	return run, nil
}

// clusterCorpusOf reads the corpus, its annotations, the sample's vectors in the
// lens, and the roots of the documents past the sample.
func (d *Document) clusterCorpusOf(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, ci clusterInputs, lens *planLens, model string) (*clusterCorpus, error) {
	unrestricted, err := d.unrestrictedDocList(ctx, key)
	if err != nil {
		return nil, err
	}
	ids, roots, err := d.clusterCorpusIDs(ctx, key, read, ci, unrestricted)
	if err != nil {
		return nil, err
	}
	c := &clusterCorpus{ids: ids, docs: map[string]*statDoc{}, vecs: map[string]nodestats.Vector{}, rest: map[string]string{},
		unrestricted: unrestricted}
	tierCol := d.tableHasColumn(ctx, key, "chunk_annotations", "tier")
	tiers, err := d.documentAnnotationTiers(ctx, key, ids, roots, tierCol)
	if err != nil {
		return nil, err
	}
	var eligible []string
	for _, id := range ids {
		switch tier, ok := tiers[id]; {
		case !ok:
			c.skipped.NoAnnotation++
		case tier == "metadata":
			c.skipped.MetadataOnly++
		default:
			eligible = append(eligible, id)
		}
	}
	sample := eligible
	if len(eligible) > clusterCorpusCap {
		rng := rand.New(rand.NewPCG(uint64(ci.Seed), clusterSampleStream))
		pick := rng.Perm(len(eligible))[:clusterCorpusCap]
		sort.Ints(pick)
		sample = make([]string, len(pick))
		in := make(map[string]bool, len(pick))
		for i, q := range pick {
			sample[i] = eligible[q]
			in[sample[i]] = true
		}
		for _, id := range eligible {
			if !in[id] {
				c.rest[roots[id]] = id
			}
		}
	}
	if err := d.loadStatDocs(ctx, key, sample, c.docs, tierCol); err != nil {
		return nil, err
	}
	raw, err := d.loadNodeStatsVectors(ctx, key, direntTenant(ctx), &nodeStatsPlan{docs: c.docs, model: model, tierCol: tierCol})
	if err != nil {
		return nil, err
	}
	c.dim = commonDim(raw)
	for _, id := range sample {
		v, ok := raw[id]
		switch {
		case !ok:
			c.skipped.NoVector++
			continue
		case !usableMisfitVector(v, c.dim):
			c.skipped.Unusable++
			continue
		}
		lv, ok := lens.vector(id, raw)
		if !ok {
			c.skipped.LensZero++
			continue
		}
		c.members = append(c.members, nodestats.Member{ID: id, Vec: lv})
		c.vecs[id] = lv
	}
	return c, nil
}

// clusterCorpusIDs is the corpus (see the file comment), sorted, with each
// document's root chunk.
func (d *Document) clusterCorpusIDs(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, ci clusterInputs, unrestricted *docReadList) ([]string, map[string]string, error) {
	all, err := d.loadSeriesDocs(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	drafts, err := d.documentsUnderPath(ctx, key, clusterDraftsPath)
	if err != nil {
		return nil, nil, err
	}
	excluded := toSet(drafts)
	var under map[string]bool
	if ci.UnderPath != "" {
		ids, err := d.documentsAtOrUnder(ctx, key, ci.UnderPath)
		if err != nil {
			return nil, nil, err
		}
		under = toSet(ids)
	}
	var proj map[string]bool
	if len(ci.Projects) > 0 {
		proj = projectedClasses(ci.Projects, describeOntologyRead(read).Classes)
	}
	aliases := memrank.TenantClassAliases(read.Terms, read.Confirmed)
	var ids []string
	roots := map[string]string{}
	for id, sd := range all {
		switch {
		case id == read.DocumentID, excluded[id], memrank.IsOperationalDocumentType(sd.typ), !unrestricted.readable(id):
			continue
		case under != nil && !under[id]:
			continue
		case proj != nil && !proj[sd.typ] && !proj[aliases.Resolve(sd.typ)]:
			continue
		}
		ids = append(ids, id)
		roots[id] = sd.root
	}
	sort.Strings(ids)
	return ids, roots, nil
}

// documentAnnotationTiers is each document of ids that has a document-level
// annotation, with its tier ("metadata" for a metadata-only one, else ""). Only the
// tier is read: the texts are read for the sample alone (loadStatDocs).
func (d *Document) documentAnnotationTiers(ctx context.Context, key sqlmem.ScopeKey, ids []string, roots map[string]string, tierCol bool) (map[string]string, error) {
	docOf := make(map[string]string, len(ids))
	rs := make([]string, 0, len(ids))
	for _, id := range ids {
		docOf[roots[id]] = id
		rs = append(rs, roots[id])
	}
	sort.Strings(rs)
	tier := `''`
	if tierCol {
		tier = `coalesce(tier, '')`
	}
	out := map[string]string{}
	for start := 0; start < len(rs); start += nodeStatsDocBatch {
		ph, args := inPlaceholders(rs[start:min(start+nodeStatsDocBatch, len(rs))])
		res, err := d.query(ctx, key, `SELECT chunk_id, `+tier+` FROM chunk_annotations
			WHERE level = '`+annotationLevelDocument+`' AND chunk_id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		if res.Truncated {
			return nil, errors.New("an annotation batch was cut short")
		}
		for _, r := range res.Rows {
			if id, ok := docOf[asStr(r[0])]; ok {
				out[id] = asStr(r[1])
			}
		}
	}
	return out, nil
}

// routeClusterRest streams the vectors of the documents past the sample, one store
// page at a time, and routes each down the tree. A document whose vector is missing,
// unusable or zero in the lens is counted skipped, as in the sample.
func (d *Document) routeClusterRest(ctx context.Context, key sqlmem.ScopeKey, model string, run *clusterRun) error {
	c := run.corpus
	if len(c.rest) == 0 {
		return nil
	}
	seen := map[string]bool{}
	err := d.eachDocumentVector(ctx, key, model, func(root string, v nodestats.Vector) error {
		id, ok := c.rest[root]
		if !ok || seen[id] {
			return nil
		}
		seen[id] = true
		if !usableMisfitVector(v, c.dim) {
			c.skipped.Unusable++
			return nil
		}
		lv, ok := run.lens.project(v)
		if !ok {
			c.skipped.LensZero++
			return nil
		}
		path, loose, err := run.tree.Route(lv)
		if err != nil {
			c.skipped.Unusable++
			return nil
		}
		run.routed.add(&run.tree, id, path, loose)
		return nil
	})
	if err != nil {
		return err
	}
	c.skipped.NoVector += len(c.rest) - len(seen)
	return nil
}

// add records id routed along path (child indices from the root).
func (r *clusterRouted) add(t *nodestats.Tree, id string, path []int, loose bool) {
	r.n++
	node := &t.Root
	for _, ci := range path {
		node = &node.Children[ci]
		r.into[node.Key] = append(r.into[node.Key], id)
	}
	if loose {
		r.loose[node.Key] = append(r.loose[node.Key], id)
	}
}

// eachDocumentVector hands fn every document-level annotation vector of model in the
// tenant scope, by its root chunk, a store page at a time (loadNodeStatsVectors'
// walk, without holding the vectors). ctx is checked between pages.
func (d *Document) eachDocumentVector(ctx context.Context, key sqlmem.ScopeKey, model string, fn func(root string, v nodestats.Vector) error) error {
	return d.eachDocumentVectorRow(ctx, key, model, func(root string, r store.MemoryEmbedRow) error {
		return fn(root, nodestats.Vector(r.Vector))
	})
}

// eachDocumentVectorRow is eachDocumentVector with the whole store row, for a caller
// that needs when a vector was written (the lens map's placement rule).
func (d *Document) eachDocumentVectorRow(ctx context.Context, key sqlmem.ScopeKey, model string, fn func(root string, r store.MemoryEmbedRow) error) error {
	mscope := store.MemoryScopeTenant
	scopeID := annotationMemScopeID(mscope, key)
	suffix := ":" + annotationLevelDocument
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := d.Store.MemoryEmbedListVectors(ctx, direntTenant(ctx), mscope, scopeID, annotationKeyPrefix, after, nodeStatsVectorPage)
		if err != nil {
			return err
		}
		for _, r := range rows {
			root, ok := strings.CutSuffix(strings.TrimPrefix(r.Key, annotationKeyPrefix), suffix)
			if !ok || rowModel(r) != model {
				continue
			}
			if err := fn(root, r); err != nil {
				return err
			}
		}
		if len(rows) < nodeStatsVectorPage {
			return nil
		}
		after = rows[len(rows)-1].Key
	}
}

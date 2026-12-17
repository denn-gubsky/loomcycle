package builtin

// document_lens_map.go — the 3D map of the tenant's DOCUMENTS in a lens (RFC HU P6,
// "What changes downstream").
//
// The chunk map (document_projection.go) places every chunk by its own body vector.
// A lens map places every DOCUMENT by its document-level annotation vector as the
// lens compares it: L(v) for a subspace lens (planLens.project, the lens basis of
// document_lens_basis.go), v itself for a raw lens. graph_snapshot serves it with
// lens: each document's triple at its root chunk's position on the page, every other
// chunk missing, so a viewer that already draws the chunk map draws it unchanged.
//
// THE CORPUS is op=cluster's (clusterCorpusIDs with no narrowing): every live
// document of the tenant scope that every member may read (RFC GM C8), never the
// ontology, an operational document or a draft taxonomy, with a document-level
// annotation that is not metadata-only (C9). Only documents of it are placed; a row
// of a document that left it (deleted, restricted, metadata-only) is removed by the
// next pass, and graph_snapshot serves no row of a document outside it meanwhile.
//
// THE FIT is the chunk map's: memory.projection.method (PCA over a reservoir of at
// most sample_max lens vectors, or UMAP over at most umap_sample_max of them, the
// rest placed among those), each sample capped at projectionSampleBytesMax. It is
// kept per (lens, embed model, version) in lens_projection_basis — the current
// version and the one before it — and each document's place in lens_projection.
//
// WHEN A MAP IS REFITTED: no map for the embed model; the method changed; the lens
// basis it was fitted in is not the lens's current version (a lens refit moves every
// L(v)); or, as the chunk map, refit_after has passed since the fit and refit_min_new
// documents were placed since. Between fits a new or re-embedded document is placed
// on the current map: by the PCA formula, or among the already placed documents on a
// UMAP map.
//
// It runs in the projection sweeper (memory.projection, cmd/loomcycle
// boot_projection.go), for the tenant scope of a tenant with a confirmed ontology:
// each lens of its Lenses section in force, raw or subspace, plus the built-in raw
// lens "raw" when the section declares no lens of that name. A subspace lens with no
// basis yet is skipped: a full node_stats compute fits it. No model call is made.
// The maps and bases of a lens the ontology no longer declares are deleted.
//
// Only coordinates leave the runtime: never a vector, the map's basis or the lens's.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/memory/nodestats"
	"github.com/denn-gubsky/loomcycle/internal/projection"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// lensMapRaw is the built-in raw lens: the document vectors as they are. A lens the
// Lenses section declares under this name is that lens instead.
const lensMapRaw = "raw"

// lensProjectionDDL is in docSchemaDDL: one row per (lens, document), the
// document's place on the lens's map of model at basis_version. DOUBLE PRECISION, as
// chunk_projection, so both tiers keep one coordinate.
const lensProjectionDDL = `CREATE TABLE IF NOT EXISTS lens_projection (
		lens TEXT NOT NULL, document_id TEXT NOT NULL, model TEXT NOT NULL, basis_version INTEGER NOT NULL,
		x DOUBLE PRECISION NOT NULL, y DOUBLE PRECISION NOT NULL, z DOUBLE PRECISION NOT NULL,
		updated_at BIGINT NOT NULL, PRIMARY KEY (lens, document_id))`

// lensProjectionBasisDDL is built per tier, like chunk_projection_basis: a PCA map's
// mean and components are float32 little-endian (BLOB or BYTEA); a UMAP map has
// none (its placed documents are its anchors). lens_version is the lens basis the
// map was fitted in, 0 for a raw lens.
func lensProjectionBasisDDL(binType string) string {
	return `CREATE TABLE IF NOT EXISTS lens_projection_basis (
		lens TEXT NOT NULL, model TEXT NOT NULL, version INTEGER NOT NULL, lens_version INTEGER NOT NULL,
		method TEXT NOT NULL, dimension INTEGER NOT NULL,
		mean ` + binType + ` NOT NULL, components ` + binType + ` NOT NULL,
		explained_variance TEXT NOT NULL, sample_n INTEGER NOT NULL, corpus_n INTEGER NOT NULL, fitted_at BIGINT NOT NULL,
		PRIMARY KEY (lens, model, version))`
}

// LensMapStatus is one lens in a pass's report.
type LensMapStatus struct {
	Lens string `json:"lens"`
	// Status: fitted (a new map version was saved), placed (the current map was
	// kept), raced (another pass saved this version first; nothing was placed) or
	// skipped (Reason says why).
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
	Version     int    `json:"version,omitempty"`
	LensVersion int    `json:"lens_version,omitempty"`
	Placed      int    `json:"placed"`
	Removed     int    `json:"removed"`
	// More: the place limit stopped the pass with documents still to place.
	More bool `json:"more,omitempty"`
}

// LensMapReport is one pass over a tenant scope's lens maps.
type LensMapReport struct {
	Model  string          `json:"model"`
	Corpus int             `json:"corpus"`
	Lenses []LensMapStatus `json:"lenses"`
	// Pruned names the lenses whose maps and bases the pass deleted: lenses the
	// confirmed ontology no longer declares (pruneUndeclaredLenses).
	Pruned []string `json:"pruned,omitempty"`
}

// storedLensMap is a lens_projection_basis row; pca is set for a PCA map.
type storedLensMap struct {
	version, lensVersion int
	method               string
	dimension            int
	fittedAt             int64
	pca                  *projection.Basis
}

type heldLensRow struct {
	model     string
	version   int
	updatedAt int64
	xyz       [3]float64
}

// lensMapCorpus is the documents a map places: by root chunk, and the set.
type lensMapCorpus struct {
	docOfRoot map[string]string
	docs      map[string]bool
}

// LensMapsScopeKey runs one pass over the lens maps of a tenant scope the sweeper
// found. ran is false when there is nothing to do: the projection is off, no
// embedder or vector store, not the tenant's own scope, no document tables, no
// ontology or an unconfirmed one.
func (d *Document) LensMapsScopeKey(ctx context.Context, key sqlmem.ScopeKey) (rep LensMapReport, ran bool, err error) {
	if d.Store == nil || d.SqlMem == nil || d.Embedder == nil || !d.projectionSettings().Enabled || !d.Store.SupportsVectors() ||
		key.Scope != "tenant" || key.ScopeID != key.Tenant {
		return rep, false, nil
	}
	// A probe that never provisions, as NodeStatsScopeKey's.
	if !d.tableHasColumn(ctx, key, "documents", "id") {
		return rep, false, nil
	}
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: d.annotationVectorTenant(ctx, key)})
	read, ok := d.tenantOntologyRead(ctx)
	if !ok || read.partial {
		return rep, false, fmt.Errorf("lens maps: the tenant ontology could not be read completely")
	}
	if read.DocumentID == "" || !read.Confirmed {
		return rep, false, nil
	}
	rep, err = d.lensMapPass(ctx, key, read, projectionDefaultPlaceLimit)
	return rep, err == nil, err
}

// RefitLensMap refits the map of lens in ctx's tenant scope now and places the
// corpus on it: the sweeper's pass for that one lens, with the fit forced (the
// operator's route, POST /v1/_ontology/lenses/refit, and its twins; the caller has
// checked who may ask). A lens that cannot be used is ErrLensUnavailable, never the
// raw map in its place. With the 3D map off, no embedder or no vector store, the
// answer is skipped with a note, and nothing is written.
func (d *Document) RefitLensMap(ctx context.Context, lens string) (connector.RefitLensMapResult, error) {
	out := connector.RefitLensMapResult{Lens: lens}
	if lens == "" {
		return out, connector.WithMessage(connector.ErrLensMapLensRequired,
			"a refit needs lens: a lens of the ontology's Lenses section in force, or raw")
	}
	if d.Store == nil || d.SqlMem == nil {
		return out, connector.WithMessage(connector.ErrLensMapUnavailable, "lens maps need SQL Memory; none is configured")
	}
	key, _, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return out, connector.WithMessage(connector.ErrLensMapUnavailable, err.Error())
	}
	read, ok := d.tenantOntologyRead(ctx)
	if !ok || read.partial {
		return out, connector.WithMessage(connector.ErrLensMapUnavailable,
			"the tenant ontology could not be read completely, so the lens is unknown; retry")
	}
	model := d.projectionModel()
	l, err := d.resolveMapLens(ctx, key, read, lens, model)
	if err != nil {
		return out, err
	}
	if !l.usable() {
		return out, connector.WithMessage(connector.ErrLensUnavailable, "lens "+lens+": "+l.unavailableReason())
	}
	out.Model = model
	switch {
	case !d.projectionSettings().Enabled:
		out.Status, out.Note = "skipped", "the 3D map is off (memory.projection.enabled): no lens map is kept"
		return out, nil
	case model == "" || !d.Store.SupportsVectors():
		out.Status, out.Note = "skipped", "no embedder or no vector store (that needs Postgres with pgvector): no lens map is kept"
		return out, nil
	case !d.tableHasColumn(ctx, key, "documents", "id"):
		out.Status, out.Note = "skipped", "the tenant scope has no documents yet"
		return out, nil
	}
	// The annotation vectors are read under the tenant spelling that holds them, as
	// the sweeper reads them (LensMapsScopeKey).
	id := tools.RunIdentity(ctx)
	id.TenantID = d.annotationVectorTenant(ctx, key)
	ctx = tools.WithRunIdentity(ctx, id)
	c, err := d.lensMapCorpusOf(ctx, key, read)
	if err != nil {
		return out, err
	}
	st, err := d.refreshLensMap(ctx, key, lens, l, model, c, projectionDefaultPlaceLimit, true)
	if err != nil {
		return out, err
	}
	out.Status, out.Version, out.LensVersion = st.Status, st.Version, st.LensVersion
	out.Documents, out.Placed, out.Removed, out.More = len(c.docs), st.Placed, st.Removed, st.More
	switch {
	case st.Status == "skipped":
		out.Note = st.Reason
	case st.Status == "raced":
		out.Note = "another pass saved this map version first; the next pass places the documents on it"
	case st.More:
		out.Note = "the place limit stopped this call; the projection sweeper places the rest"
	}
	return out, nil
}

// annotationVectorTenant is the spelling of key's tenant that holds its annotation
// vectors (bodyTenantsFor), the last spelling when none does.
func (d *Document) annotationVectorTenant(ctx context.Context, key sqlmem.ScopeKey) string {
	tenants := bodyTenantsFor(key.Tenant)
	scopeID := annotationMemScopeID(store.MemoryScopeTenant, key)
	for _, t := range tenants[:len(tenants)-1] {
		page, err := d.Store.MemoryEmbedListVectors(ctx, t, store.MemoryScopeTenant, scopeID, annotationKeyPrefix, "", 1)
		if err == nil && len(page) > 0 {
			return t
		}
	}
	return tenants[len(tenants)-1]
}

// lensMapNames is every lens a pass keeps a map of: the Lenses section's lenses in
// force, raw or subspace, each name once, then the built-in raw lens when no lens of
// its name is declared.
func lensMapNames(read OntologyRead) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range read.Lenses {
		if seen[l.Name] {
			continue
		}
		seen[l.Name] = true
		if l.InForce && l.EntryStatus == "" && (l.Kind == memrank.LensKindRaw || l.Kind == memrank.LensKindSubspace) {
			out = append(out, l.Name)
		}
	}
	if !seen[lensMapRaw] {
		out = append(out, lensMapRaw)
	}
	return out
}

// resolveMapLens is the lens a map is of: nil (raw space) for a raw lens or the
// built-in raw lens, else resolveLens's answer. Unusable when the ontology is not
// confirmed.
func (d *Document) resolveMapLens(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, name, model string) (*planLens, error) {
	if !read.Confirmed {
		return &planLens{name: name, unavailable: "the tenant ontology is not confirmed"}, nil
	}
	if name == lensMapRaw && !lensDeclared(read, name) {
		return nil, nil
	}
	return d.resolveLens(ctx, key, read, name, model)
}

// lensMapPass refreshes every lens's map. Only a store fault is an error.
func (d *Document) lensMapPass(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, limit int) (LensMapReport, error) {
	model := d.projectionModel()
	rep := LensMapReport{Model: model, Lenses: []LensMapStatus{}}
	var corpus *lensMapCorpus
	for _, name := range lensMapNames(read) {
		l, err := d.resolveMapLens(ctx, key, read, name, model)
		if err != nil {
			return rep, err
		}
		if !l.usable() {
			rep.Lenses = append(rep.Lenses, LensMapStatus{Lens: name, Status: "skipped", Reason: l.unavailableReason()})
			continue
		}
		if corpus == nil {
			if corpus, err = d.lensMapCorpusOf(ctx, key, read); err != nil {
				return rep, err
			}
			rep.Corpus = len(corpus.docs)
		}
		st, err := d.refreshLensMap(ctx, key, name, l, model, corpus, limit, false)
		if err != nil {
			return rep, err
		}
		rep.Lenses = append(rep.Lenses, st)
	}
	pruned, err := d.pruneUndeclaredLenses(ctx, key, read, "lens_projection", "lens_projection_basis", "lens_basis")
	if err != nil {
		return rep, err
	}
	rep.Pruned = pruned
	return rep, nil
}

// lensMapCorpusOf reads the corpus (see the file comment).
func (d *Document) lensMapCorpusOf(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead) (*lensMapCorpus, error) {
	unrestricted, err := d.unrestrictedDocList(ctx, key)
	if err != nil {
		return nil, err
	}
	ids, roots, err := d.clusterCorpusIDs(ctx, key, read, clusterInputs{}, unrestricted)
	if err != nil {
		return nil, err
	}
	tiers, err := d.documentAnnotationTiers(ctx, key, ids, roots, d.tableHasColumn(ctx, key, "chunk_annotations", "tier"))
	if err != nil {
		return nil, err
	}
	c := &lensMapCorpus{docOfRoot: map[string]string{}, docs: map[string]bool{}}
	for _, id := range ids {
		if tier, ok := tiers[id]; ok && tier != "metadata" {
			c.docOfRoot[roots[id]] = id
			c.docs[id] = true
		}
	}
	return c, nil
}

// lensMapVector is v as the map compares it, ok false when it cannot be placed:
// another dimension than dim (when dim is known), a non-finite or zero vector, or
// nothing of it in the lens's span.
func lensMapVector(l *planLens, v []float32, dim int) ([]float32, bool) {
	if !usableMisfitVector(nodestats.Vector(v), len(v)) || (dim > 0 && len(v) != dim) {
		return nil, false
	}
	lv, ok := l.project(nodestats.Vector(v))
	return []float32(lv), ok
}

// refreshLensMap refits lens's map when due (see the file comment), or with force
// whenever there is one, places the documents that need a place on it, and removes
// the rows of documents that left the corpus.
func (d *Document) refreshLensMap(ctx context.Context, key sqlmem.ScopeKey, name string, l *planLens, model string,
	c *lensMapCorpus, limit int, force bool) (LensMapStatus, error) {
	st := LensMapStatus{Lens: name, Status: "placed", LensVersion: l.versionOrZero()}
	settings := d.projectionSettings()
	cur, err := d.loadLensMap(ctx, key, name, model)
	if err != nil {
		return st, err
	}
	held, err := d.lensMapRows(ctx, key, name)
	if err != nil {
		return st, err
	}
	now := time.Now().UnixNano()
	switch {
	case cur == nil:
		st.Reason = "no map for the embed model"
	case cur.method != settings.Method:
		st.Reason = "the projection method changed to " + settings.Method
	case cur.lensVersion != l.versionOrZero():
		st.Reason = fmt.Sprintf("the lens basis moved from v%d to v%d", cur.lensVersion, l.versionOrZero())
	case time.Duration(now-cur.fittedAt) >= settings.RefitAfter:
		fresh, err := d.lensMapPlacedSince(ctx, key, name, model, cur.version, cur.fittedAt)
		if err != nil {
			return st, err
		}
		if fresh >= settings.RefitMinNew {
			st.Reason = fmt.Sprintf("%d documents were placed since the fit", fresh)
		}
	}
	if st.Reason == "" && force {
		st.Reason = "a refit was asked for"
	}
	basis := cur
	var fixed map[string][3]float64
	var anchors *projection.Anchors
	if st.Reason != "" {
		fit, err := d.fitLensMap(ctx, key, name, l, model, settings, c, cur, held, now)
		if err != nil {
			return st, err
		}
		if fit.skip != "" {
			// Nothing is placed: on a map fitted in another lens basis or method, a
			// vector of this one would land where the map does not mean it.
			st.Status, st.Reason = "skipped", fit.skip
			return st, nil
		}
		saved, err := d.saveLensMap(ctx, key, name, model, fit.basis, fit.explained, fit.sampleN, len(c.docs))
		if err != nil {
			return st, err
		}
		if !saved {
			// Another pass saved this version first; the next pass places on the
			// latest map.
			st.Status, st.Version = "raced", fit.basis.version
			return st, nil
		}
		st.Status, basis, fixed, anchors = "fitted", fit.basis, fit.fixed, fit.anchors
	}
	st.Version = basis.version
	if st.Placed, st.More, err = d.placeLensMap(ctx, key, name, l, model, basis, fixed, anchors, c, held, now, limit); err != nil {
		return st, err
	}
	var gone []string
	for id := range held {
		if !c.docs[id] {
			gone = append(gone, id)
		}
	}
	if err := d.deleteLensMapRows(ctx, key, name, gone); err != nil {
		return st, err
	}
	st.Removed = len(gone)
	return st, nil
}

// lensMapFit is a fit ready to save; skip says why none was made.
type lensMapFit struct {
	basis     *storedLensMap
	explained [projection.Components]float64
	sampleN   int
	// fixed is a UMAP map's sample: each sampled document's place; anchors the same
	// documents as the k-NN set the rest are placed among.
	fixed   map[string][3]float64
	anchors *projection.Anchors
	skip    string
}

// fitLensMap fits the next version of lens's map over a reservoir of the corpus's
// lens vectors.
func (d *Document) fitLensMap(ctx context.Context, key sqlmem.ScopeKey, name string, l *planLens, model string,
	settings config.ProjectionSettings, c *lensMapCorpus, cur *storedLensMap, held map[string]heldLensRow, now int64) (lensMapFit, error) {
	sampleMax := settings.SampleMax
	if settings.Method == config.ProjectionMethodUMAP {
		sampleMax = settings.UMAPSampleMax
	}
	var res *projection.Reservoir
	dim := 0
	seen := map[string]bool{}
	err := d.eachDocumentVectorRow(ctx, key, model, func(root string, r store.MemoryEmbedRow) error {
		doc, ok := c.docOfRoot[root]
		if !ok || seen[doc] {
			return nil
		}
		seen[doc] = true
		lv, ok := lensMapVector(l, r.Vector, dim)
		if !ok {
			return nil
		}
		if res == nil {
			dim = len(lv)
			res = projection.NewReservoir(max(1, min(sampleMax, projectionSampleBytesMax/(4*dim))))
		}
		res.OfferKeyed(doc, lv)
		return nil
	})
	if err != nil {
		return lensMapFit{}, err
	}
	if res == nil || len(res.Sample()) < 2 {
		n := 0
		if res != nil {
			n = len(res.Sample())
		}
		return lensMapFit{skip: fmt.Sprintf("%d documents have a usable vector of the embed model in the lens; a map needs 2", n)}, nil
	}
	sample, ids := res.Sample(), res.Keys()
	next := 1
	if cur != nil {
		next = cur.version + 1
	}
	b := &storedLensMap{version: next, lensVersion: l.versionOrZero(), method: settings.Method, dimension: dim, fittedAt: now}
	fit := lensMapFit{basis: b, sampleN: len(sample)}
	if settings.Method != config.ProjectionMethodUMAP {
		var prev *projection.Basis
		if cur != nil && cur.pca != nil {
			prev = cur.pca // keeps the axes' signs across a refit
		}
		// A fit's error is about its sample, never the store: the lens is skipped,
		// and the other lenses of the pass go on.
		p, err := projection.Fit(sample, prev)
		if err != nil {
			return lensMapFit{skip: "the fit failed: " + err.Error()}, nil
		}
		b.pca, fit.explained = &p, p.ExplainedVariance
		return fit, nil
	}
	var prev [][3]float64
	var has []bool
	if cur != nil && cur.method == config.ProjectionMethodUMAP {
		prev, has = make([][3]float64, len(ids)), make([]bool, len(ids))
		for i, id := range ids {
			if h, ok := held[id]; ok && h.model == model && h.version == cur.version {
				prev[i], has[i] = h.xyz, true
			}
		}
	}
	pos, err := projection.LayoutUMAP(sample, prev, has, projection.UMAPOptions{Seed: umapSeed(key, model+"\x00lens "+name)})
	if err != nil {
		return lensMapFit{skip: "the fit failed: " + err.Error()}, nil
	}
	if fit.anchors, err = projection.NewAnchors(sample, pos); err != nil {
		return lensMapFit{skip: "the fit failed: " + err.Error()}, nil
	}
	fit.fixed = make(map[string][3]float64, len(ids))
	for i, id := range ids {
		fit.fixed[id] = pos[i]
	}
	return fit, nil
}

// lensMapTodo is a document to place and its lens vector.
type lensMapTodo struct {
	doc   string
	lv    []float32
	stamp int64
}

// placeLensMap gives every corpus document that needs one a place on basis: no row,
// a row of another model or version, or a row older than the document's vector. The
// stamp rule is placeChunks': a row whose vector is newer than the fit is stamped
// now and counts toward the next refit, any other with the fit time. At most limit
// documents a pass (fewer for wide vectors: the batch is held in memory, capped as
// a fit sample is).
func (d *Document) placeLensMap(ctx context.Context, key sqlmem.ScopeKey, name string, l *planLens, model string,
	basis *storedLensMap, fixed map[string][3]float64, anchors *projection.Anchors, c *lensMapCorpus,
	held map[string]heldLensRow, now int64, limit int) (int, bool, error) {
	umap := basis.method == config.ProjectionMethodUMAP
	// A UMAP map between fits is placed among the documents already on it.
	var known *projection.Reservoir
	var knownXYZ map[string][3]float64
	if umap && anchors == nil {
		known, knownXYZ = projection.NewReservoir(max(1, min(d.projectionSettings().UMAPSampleMax,
			projectionSampleBytesMax/(4*max(1, basis.dimension))))), map[string][3]float64{}
	}
	limit = max(1, min(limit, projectionSampleBytesMax/(4*max(1, basis.dimension))))
	var todo []lensMapTodo
	more := false
	seen := map[string]bool{}
	err := d.eachDocumentVectorRow(ctx, key, model, func(root string, r store.MemoryEmbedRow) error {
		doc, ok := c.docOfRoot[root]
		if !ok || seen[doc] {
			return nil
		}
		seen[doc] = true
		var embeddedAt int64
		if !r.CreatedAt.IsZero() {
			embeddedAt = r.CreatedAt.UnixNano()
		}
		h, has := held[doc]
		current := has && h.model == model && h.version == basis.version && h.updatedAt >= embeddedAt
		if current && known == nil {
			return nil
		}
		lv, ok := lensMapVector(l, r.Vector, basis.dimension)
		if !ok {
			return nil
		}
		if current {
			known.OfferKeyed(doc, lv)
			knownXYZ[doc] = h.xyz
			return nil
		}
		if len(todo) >= limit {
			more = true
			return nil
		}
		stamp := basis.fittedAt
		if embeddedAt > basis.fittedAt {
			stamp = now
		}
		todo = append(todo, lensMapTodo{doc: doc, lv: lv, stamp: stamp})
		return nil
	})
	if err != nil || len(todo) == 0 {
		return 0, more, err
	}
	if known != nil {
		if len(known.Sample()) == 0 {
			return 0, more, nil // nothing placed to place among: the next fit places them
		}
		pos := make([][3]float64, len(known.Keys()))
		for i, id := range known.Keys() {
			pos[i] = knownXYZ[id]
		}
		if anchors, err = projection.NewAnchors(known.Sample(), pos); err != nil {
			return 0, more, nil // not the store's fault: the next fit places them
		}
	}
	rows := make([]placedRow, 0, len(todo))
	if umap {
		var q [][]float32
		var at []int
		for i, t := range todo {
			if p, ok := fixed[t.doc]; ok {
				rows = append(rows, placedRow{chunkID: t.doc, xyz: p, updatedAt: t.stamp})
				continue
			}
			q, at = append(q, t.lv), append(at, i)
		}
		if len(q) > 0 {
			xyz, ok := anchors.Place(q, projection.DefaultNeighbors, 0)
			for j, i := range at {
				if ok[j] {
					rows = append(rows, placedRow{chunkID: todo[i].doc, xyz: xyz[j], updatedAt: todo[i].stamp})
				}
			}
		}
	} else {
		for _, t := range todo {
			if xyz, ok := basis.pca.Project(t.lv); ok {
				rows = append(rows, placedRow{chunkID: t.doc, xyz: xyz, updatedAt: t.stamp})
			}
		}
	}
	return len(rows), more, d.writeLensMapRows(ctx, key, name, model, basis.version, rows)
}

// loadLensMap reads lens's latest map of model, nil when it has none.
func (d *Document) loadLensMap(ctx context.Context, key sqlmem.ScopeKey, lens, model string) (*storedLensMap, error) {
	res, err := d.query(ctx, key, `SELECT version, lens_version, method, dimension, mean, components, sample_n, fitted_at
		FROM lens_projection_basis WHERE lens = ? AND model = ? ORDER BY version DESC LIMIT 1`, lens, model)
	if err != nil || len(res.Rows) == 0 {
		return nil, err
	}
	r := res.Rows[0]
	b := &storedLensMap{version: asInt(r[0]), lensVersion: asInt(r[1]), method: asStr(r[2]), dimension: asInt(r[3]), fittedAt: int64OrZero(r[7])}
	if b.method == config.ProjectionMethodUMAP {
		return b, nil
	}
	p := projection.Basis{Dimension: b.dimension, SampleN: asInt(r[6])}
	if p.Mean, err = projection.DecodeFloat32s(asBytes(r[4]), b.dimension); err != nil {
		return nil, fmt.Errorf("lens_projection_basis %s %s v%d mean: %w", lens, model, b.version, err)
	}
	comps, err := projection.DecodeFloat32s(asBytes(r[5]), projection.Components*b.dimension)
	if err != nil {
		return nil, fmt.Errorf("lens_projection_basis %s %s v%d components: %w", lens, model, b.version, err)
	}
	for k := range projection.Components {
		p.Components[k] = comps[k*b.dimension : (k+1)*b.dimension]
	}
	b.pca = &p
	return b, nil
}

// saveLensMap writes b as lens's newest map of model and prunes all but the version
// before it. It reports false, having written nothing, when the version is taken or
// a later one is stored — saveBasis's arbitration, for the same reasons.
func (d *Document) saveLensMap(ctx context.Context, key sqlmem.ScopeKey, lens, model string, b *storedLensMap,
	explained [projection.Components]float64, sampleN, corpusN int) (bool, error) {
	mean, comps := []byte{}, []byte{}
	if b.pca != nil {
		all := make([]float32, 0, projection.Components*b.dimension)
		for k := range projection.Components {
			all = append(all, b.pca.Components[k]...)
		}
		mean, comps = projection.EncodeFloat32s(b.pca.Mean), projection.EncodeFloat32s(all)
	}
	ev := fmt.Sprintf("[%s,%s,%s]", fmtFloat(explained[0]), fmtFloat(explained[1]), fmtFloat(explained[2]))
	saved := false
	err := d.withSqlTxn(ctx, key, func(txnID string) error {
		res, err := d.queryTxn(ctx, txnID, `SELECT 1 FROM lens_projection_basis WHERE lens = ? AND model = ? AND version > ? LIMIT 1`,
			lens, model, b.version)
		if err != nil || len(res.Rows) > 0 {
			return err
		}
		ins, err := d.docSQL().ExecTxn(ctx, txnID, d.docSQL().Rebind(`INSERT INTO lens_projection_basis
			(lens, model, version, lens_version, method, dimension, mean, components, explained_variance, sample_n, corpus_n, fitted_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (lens, model, version) DO NOTHING`),
			[]any{lens, model, b.version, b.lensVersion, b.method, b.dimension, mean, comps, ev, sampleN, corpusN, b.fittedAt}, 0)
		if err != nil || ins.RowsAffected == 0 {
			return err
		}
		saved = true
		return d.execTxn(ctx, txnID, `DELETE FROM lens_projection_basis WHERE lens = ? AND model = ? AND version < ?`, lens, model, b.version-1)
	})
	return saved && err == nil, err
}

// lensMapRows reads every stored place of lens, keyset-paged so the row cap never
// cuts it.
func (d *Document) lensMapRows(ctx context.Context, key sqlmem.ScopeKey, lens string) (map[string]heldLensRow, error) {
	out := map[string]heldLensRow{}
	after := ""
	for {
		res, err := d.query(ctx, key, `SELECT document_id, model, basis_version, updated_at, x, y, z FROM lens_projection
			WHERE lens = ? AND document_id > ? ORDER BY document_id LIMIT ?`, lens, after, projectionReadBatch)
		if err != nil {
			return nil, err
		}
		for _, r := range res.Rows {
			out[asStr(r[0])] = heldLensRow{model: asStr(r[1]), version: asInt(r[2]), updatedAt: int64OrZero(r[3]),
				xyz: [3]float64{asF64(r[4]), asF64(r[5]), asF64(r[6])}}
		}
		if len(res.Rows) == 0 || (!res.Truncated && len(res.Rows) < projectionReadBatch) {
			return out, nil
		}
		after = asStr(res.Rows[len(res.Rows)-1][0])
	}
}

// writeLensMapRows upserts rows (chunkID carries the document id), never moving a
// row of the same model back to an older map: writeProjection's rule and reasons.
func (d *Document) writeLensMapRows(ctx context.Context, key sqlmem.ScopeKey, lens, model string, version int, rows []placedRow) error {
	if len(rows) == 0 {
		return nil
	}
	return d.withSqlTxn(ctx, key, func(txnID string) error {
		for start := 0; start < len(rows); start += projectionInsertBatch {
			part := rows[start:min(start+projectionInsertBatch, len(rows))]
			values := make([]string, len(part))
			args := make([]any, 0, 8*len(part))
			for i, r := range part {
				values[i] = "(?, ?, ?, ?, ?, ?, ?, ?)"
				args = append(args, lens, r.chunkID, model, version, r.xyz[0], r.xyz[1], r.xyz[2], r.updatedAt)
			}
			if err := d.execTxn(ctx, txnID, `INSERT INTO lens_projection (lens, document_id, model, basis_version, x, y, z, updated_at) VALUES `+
				strings.Join(values, ", ")+` ON CONFLICT (lens, document_id) DO UPDATE SET model = excluded.model,
				basis_version = excluded.basis_version, x = excluded.x, y = excluded.y, z = excluded.z, updated_at = excluded.updated_at
				WHERE lens_projection.model <> excluded.model OR lens_projection.basis_version <= excluded.basis_version`,
				args...); err != nil {
				return err
			}
		}
		return nil
	})
}

// deleteLensMapRows removes lens's rows of ids.
func (d *Document) deleteLensMapRows(ctx context.Context, key sqlmem.ScopeKey, lens string, ids []string) error {
	for start := 0; start < len(ids); start += projectionReadBatch {
		ph, args := inPlaceholders(ids[start:min(start+projectionReadBatch, len(ids))])
		if err := d.exec(ctx, key, `DELETE FROM lens_projection WHERE lens = ? AND document_id IN (`+ph+`)`,
			append([]any{lens}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

// lensMapPlacedSince counts the rows of (lens, model, version) newer than the fit.
func (d *Document) lensMapPlacedSince(ctx context.Context, key sqlmem.ScopeKey, lens, model string, version int, fittedAt int64) (int, error) {
	res, err := d.query(ctx, key, `SELECT count(*) FROM lens_projection WHERE lens = ? AND model = ? AND basis_version = ? AND updated_at > ?`,
		lens, model, version, fittedAt)
	if err != nil || len(res.Rows) == 0 {
		return 0, err
	}
	return asInt(res.Rows[0][0]), nil
}

// snapshotLensProjection is graph_snapshot's projection block with lens: each page
// document's place on the lens's map at its root chunk's position in ids, every
// other chunk missing, and every root of a document with no place on the current map
// or outside the corpus every member may read. A lens that cannot be used is the
// lens_unavailable refusal, never the raw map in its place. Off, without an embedder
// or a vector store, or before the first fit, it is the empty block with a note.
func (d *Document) snapshotLensProjection(ctx context.Context, key sqlmem.ScopeKey, op, name string, docs []snapshotDoc, ids []string) (map[string]any, *tools.Result, error) {
	read, ok := d.tenantOntologyRead(ctx)
	if !ok || read.partial {
		r := errBusiness(op+": the tenant ontology could not be read completely, so the lens is unknown", "Retry the call; a store fault is usually transient.")
		return nil, &r, nil
	}
	model := d.projectionModel()
	l, err := d.resolveMapLens(ctx, key, read, name, model)
	if err != nil {
		return nil, nil, err
	}
	if !l.usable() {
		r := errBusiness(op+": "+l.unavailableReason(),
			"Name a lens in force (describe_ontology lists them); a subspace lens needs its basis, which a node_stats compute without scheme fits.")
		return nil, &r, nil
	}
	settings := d.projectionSettings()
	block := func(model string, lensVersion int, note string) map[string]any {
		b := emptyProjectionBlock(model, len(ids))
		b["lens"], b["lens_version"], b["note"] = name, lensVersion, note
		return b
	}
	switch {
	case !settings.Enabled:
		return block("", 0, "the 3D map is off (memory.projection.enabled): no lens map is kept"), nil, nil
	case model == "" || !d.Store.SupportsVectors():
		return block("", 0, "no embedder or no vector store (that needs Postgres with pgvector): no lens map is kept"), nil, nil
	}
	cur, err := d.loadLensMap(ctx, key, name, model)
	if err != nil {
		return nil, nil, err
	}
	if cur == nil {
		b := block(model, l.versionOrZero(), "no map of this lens has been fitted yet; the projection sweeper fits it")
		b["method"] = settings.Method
		return b, nil, nil
	}
	unrestricted, err := d.unrestrictedDocList(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	docOfRoot := make(map[string]string, len(docs))
	var docIDs []string
	for _, doc := range docs {
		if doc.root != "" && unrestricted.readable(doc.id) {
			docOfRoot[doc.root] = doc.id
			docIDs = append(docIDs, doc.id)
		}
	}
	at := make(map[string][3]float64, len(docIDs))
	for start := 0; start < len(docIDs); start += projectionReadBatch {
		ph, args := inPlaceholders(docIDs[start:min(start+projectionReadBatch, len(docIDs))])
		res, err := d.query(ctx, key, `SELECT document_id, x, y, z FROM lens_projection WHERE lens = ? AND model = ? AND basis_version = ?
			AND document_id IN (`+ph+`)`, append([]any{name, model, cur.version}, args...)...)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range res.Rows {
			at[asStr(r[0])] = [3]float64{asF64(r[1]), asF64(r[2]), asF64(r[3])}
		}
	}
	xyz := make([]float64, 0, 3*len(ids))
	missing := []int{}
	for i, id := range ids {
		// A non-root chunk names no document, and "" has no place.
		p, ok := at[docOfRoot[id]]
		if !ok {
			missing = append(missing, i)
		}
		xyz = append(xyz, projection.Round4(p[0]), projection.Round4(p[1]), projection.Round4(p[2]))
	}
	return map[string]any{"model": model, "lens": name, "lens_version": cur.lensVersion, "basis_version": cur.version,
		"method": cur.method, "xyz": xyz, "missing": missing}, nil, nil
}

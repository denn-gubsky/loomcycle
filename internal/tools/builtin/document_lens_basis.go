package builtin

// document_lens_basis.go — the fitted basis of each subspace lens (RFC HU P4).
//
// A lens of the ontology's Lenses section (memory/ontology_lenses.go) is a
// declaration: anchor texts and, optionally, a scheme to exclude. Its BASIS is
// what projection.FitLens computes from them over the tenant's documents: the
// corpus mean, the orthonormal anchor directions with the excluded scheme's
// concept-centroid directions removed, and 1/σ per direction. It is kept here, in
// the tenant scope, per (lens, embed model, version), the way the 3D projection
// keeps chunk_projection_basis: a refit writes the next version and keeps the one
// before it, anything older is pruned.
//
// WHEN A LENS IS REFITTED (lensRefitReason): no basis of the current embed model;
// the declaration changed (kind, anchors or @excluding: lensDeclHash); the set of
// excluded concepts that give a centroid changed (lensExcludeHash: which concepts,
// not their members — member drift is the corpus rule's); or the corpus grew or
// shrank by lensRefitMinChange documents and by a tenth of the corpus the basis
// was fitted over. Small drift keeps the basis, so a placement or two does not
// re-version every lens and stale whatever is computed with it.
//
// THE CORPUS is the node statistics pass's: the document-level annotation vectors
// of the embed model of every document a node counts, which are only the
// documents every member of the tenant may read (RFC GM C8), metadata-only ones
// left out (C9). The stage takes the pass's plan and reads nothing more. At most
// lensCorpusMax of them are sampled (a fixed-seed reservoir over the sorted
// document ids, so the same corpus gives the same basis).
//
// THE EXCLUDED CENTROIDS are, per concept of the excluded scheme, the mean raw
// vector of its members as node_stats counts them (conceptMembership, rolled up),
// for every concept with at least one member vector, in concept-id order, at most
// lensExcludeMax of them (the largest first).
//
// The stage runs inside a full node statistics compute (NodeStatsPass, no scheme),
// before any node statistics are written; a lens that cannot be fitted is skipped
// with its reason, and only a store fault fails the pass.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/projection"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

const (
	// lensBasisHashVersion is the version of what lensDeclHash covers; bumping it
	// refits every lens.
	lensBasisHashVersion = "lens_basis/1"
	// lensCorpusMax bounds the corpus a fit reads: μ and σ of a few thousand
	// documents are as good as of all of them.
	lensCorpusMax = 5000
	// lensExcludeMax bounds the excluded centroids: the exclusion costs
	// O(m²·dimension) for m of them.
	lensExcludeMax = 512
	// lensRefitMinChange and lensRefitShare are the corpus drift rule: a refit once
	// the corpus size moved by both this many documents and this share of the
	// size the basis was fitted over.
	lensRefitMinChange = 50
	lensRefitShare     = 0.1
)

// lensBasisDDL is built per tier, like chunk_projection_basis: mean, dirs and scale
// are float32 little-endian, BLOB on sqlite and BYTEA on postgres. dirs holds k
// directions of dimension values one after another.
func lensBasisDDL(binType string) string {
	return `CREATE TABLE IF NOT EXISTS lens_basis (
		lens TEXT NOT NULL, model TEXT NOT NULL, version INTEGER NOT NULL,
		decl_sha256 TEXT NOT NULL, exclude_sha256 TEXT NOT NULL,
		dimension INTEGER NOT NULL, k INTEGER NOT NULL,
		mean ` + binType + ` NOT NULL, dirs ` + binType + ` NOT NULL, scale ` + binType + ` NOT NULL,
		corpus_n INTEGER NOT NULL, created_at BIGINT NOT NULL,
		PRIMARY KEY (lens, model, version))`
}

// storedLensBasis is a lens_basis row's header.
type storedLensBasis struct {
	version          int
	decl, exclude    string
	dimension, k     int
	corpusN          int
	mean, dirs, scal []byte
}

// LensBasisStatus is one lens in the stage's report.
type LensBasisStatus struct {
	Lens string `json:"lens"`
	// Status: fitted (a new version was saved), fresh (the stored one is kept) or
	// skipped (no basis could be fitted; Reason says why).
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Version int    `json:"version,omitempty"`
	K       int    `json:"k,omitempty"`
	CorpusN int    `json:"corpus_n,omitempty"`
}

// LensBasisReport is the lens stage's part of node_stats' answer.
type LensBasisReport struct {
	Lenses []LensBasisStatus `json:"lenses"`
	// Pruned names the lenses whose stored bases this stage deleted: lenses the
	// confirmed ontology no longer declares.
	Pruned []string `json:"pruned,omitempty"`
}

// lensDeclHash names what a lens declares that its basis rests on.
func lensDeclHash(l memrank.OntologyLens) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\nkind %s\nexcluding %s\n", lensBasisHashVersion, l.Kind, strings.ToLower(l.Excluding))
	for _, a := range l.Anchors {
		fmt.Fprintf(h, "anchor %q\n", a)
	}
	if l.Question != "" { // only an aspect lens has one; every other lens's hash is unchanged
		fmt.Fprintf(h, "question %q\n", l.Question)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// lensExcludeHash names the concepts whose centroids were excluded.
func lensExcludeHash(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return membersHash(ids)
}

// lensExcludedScheme is the scheme @excluding names, matched as the ontology reader
// matches it (by name, case aside, or by its mirror tag).
func lensExcludedScheme(read OntologyRead, name string) (memrank.OntologyScheme, bool) {
	for _, s := range read.Schemes {
		if strings.EqualFold(s.Name, name) || memrank.MirrorTag(s.Name, nil) == name {
			return s, true
		}
	}
	return memrank.OntologyScheme{}, false
}

// lensCorpus is the plan's member vectors, sampled to lensCorpusMax, and the full
// count.
func lensCorpus(p *nodeStatsPlan) ([][]float32, int) {
	ids := make([]string, 0, len(p.vecs))
	for id := range p.vecs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	r := projection.NewReservoir(lensCorpusMax)
	for _, id := range ids {
		r.Offer(p.vecs[id])
	}
	return r.Sample(), len(ids)
}

// lensExclusion is the excluded scheme's concept centroids and the ids of the
// concepts that gave one.
func lensExclusion(p *nodeStatsPlan, s memrank.OntologyScheme) ([][]float32, []string) {
	inScheme := map[string]bool{}
	for _, c := range s.Concepts {
		if c.ChunkID != "" {
			inScheme[c.ChunkID] = true
		}
	}
	type centroid struct {
		id  string
		n   int
		vec []float32
	}
	var cs []centroid
	for _, n := range p.nodes {
		if n.Kind != nodeKindConcept || !inScheme[n.ID] {
			continue
		}
		var sum []float64
		cnt := 0
		for _, m := range n.members {
			v, ok := p.vecs[m]
			if !ok {
				continue
			}
			if sum == nil {
				sum = make([]float64, len(v))
			}
			if len(v) != len(sum) {
				continue // a vector of another dimension: FitLens would refuse the whole fit
			}
			for j, x := range v {
				sum[j] += float64(x)
			}
			cnt++
		}
		if cnt == 0 {
			continue
		}
		vec := make([]float32, len(sum))
		for j, x := range sum {
			vec[j] = float32(x / float64(cnt))
		}
		cs = append(cs, centroid{id: n.ID, n: cnt, vec: vec})
	}
	if len(cs) > lensExcludeMax {
		sort.SliceStable(cs, func(i, j int) bool {
			if cs[i].n != cs[j].n {
				return cs[i].n > cs[j].n
			}
			return cs[i].id < cs[j].id
		})
		cs = cs[:lensExcludeMax]
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].id < cs[j].id })
	vecs := make([][]float32, len(cs))
	ids := make([]string, len(cs))
	for i, c := range cs {
		vecs[i], ids[i] = c.vec, c.id
	}
	return vecs, ids
}

// lensRefitReason is why a lens needs a new basis, "" when the stored one is kept.
func lensRefitReason(cur *storedLensBasis, decl, exclude string, corpusN int) string {
	switch {
	case cur == nil:
		return "no basis for the embed model"
	case cur.decl != decl:
		return "the lens's declaration changed"
	case cur.exclude != exclude:
		return "the excluded scheme's concepts changed"
	}
	diff := corpusN - cur.corpusN
	if diff < 0 {
		diff = -diff
	}
	if diff >= lensRefitMinChange && float64(diff) >= lensRefitShare*float64(cur.corpusN) {
		return fmt.Sprintf("the corpus moved from %d to %d documents", cur.corpusN, corpusN)
	}
	return ""
}

// refreshLensBases is the lens stage of a node statistics compute: fit a basis for
// every subspace lens in force whose stored one is missing or out of date. p is the
// pass's plan over every node (no scheme).
func (d *Document) refreshLensBases(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, p *nodeStatsPlan) (*LensBasisReport, error) {
	rep := &LensBasisReport{Lenses: []LensBasisStatus{}}
	var corpus [][]float32
	corpusN := -1
	for _, l := range read.Lenses {
		if !l.InForce || l.EntryStatus != "" || l.Kind != memrank.LensKindSubspace {
			continue // a raw lens is the identity; one out of force or retired has no basis
		}
		st := LensBasisStatus{Lens: l.Name}
		if !read.Confirmed {
			st.Status, st.Reason = "skipped", "the ontology is not confirmed"
			rep.Lenses = append(rep.Lenses, st)
			continue
		}
		if p.model == "" {
			st.Status, st.Reason = "skipped", p.note
			rep.Lenses = append(rep.Lenses, st)
			continue
		}
		if corpusN < 0 {
			corpus, corpusN = lensCorpus(p)
		}
		var exclude [][]float32
		var excludeIDs []string
		if l.Excluding != "" {
			s, ok := lensExcludedScheme(read, l.Excluding)
			if !ok {
				st.Status, st.Reason = "skipped", "@excluding "+l.Excluding+" names no scheme in force"
				rep.Lenses = append(rep.Lenses, st)
				continue
			}
			exclude, excludeIDs = lensExclusion(p, s)
		}
		decl, excl := lensDeclHash(l), lensExcludeHash(excludeIDs)
		cur, err := d.loadLensBasis(ctx, key, l.Name, p.model)
		if err != nil {
			return rep, err
		}
		reason := lensRefitReason(cur, decl, excl, corpusN)
		if reason == "" {
			st.Status, st.Version, st.K, st.CorpusN = "fresh", cur.version, cur.k, cur.corpusN
			rep.Lenses = append(rep.Lenses, st)
			continue
		}
		b, skip := d.fitLens(ctx, l, corpus, exclude)
		if skip != "" {
			st.Status, st.Reason = "skipped", skip
			rep.Lenses = append(rep.Lenses, st)
			continue
		}
		next := 1
		if cur != nil {
			next = cur.version + 1
		}
		row := storedLensBasis{version: next, decl: decl, exclude: excl, dimension: b.Dimension(), k: len(b.Dirs), corpusN: corpusN}
		row.mean, row.dirs, row.scal = b.Encode()
		saved, err := d.saveLensBasis(ctx, key, l.Name, p.model, row)
		if err != nil {
			return rep, err
		}
		if !saved {
			// Another pass saved this version (or a later one) first: its basis is
			// as current as ours.
			st.Status, st.Reason = "fresh", "another pass fitted it first"
		} else {
			st.Status, st.Reason, st.Version, st.K, st.CorpusN = "fitted", reason, next, row.k, corpusN
		}
		rep.Lenses = append(rep.Lenses, st)
	}
	pruned, err := d.pruneUndeclaredLenses(ctx, key, read, "lens_basis")
	if err != nil {
		return rep, err
	}
	rep.Pruned = pruned
	return rep, nil
}

// pruneUndeclaredLenses deletes, from each of tables (keyed by a lens column), the
// rows of every lens the ontology no longer declares, and names those lenses. A lens
// still declared keeps its rows whatever its state: one retired or out of force may
// come back, and its basis or map with it. The built-in raw lens is never pruned (its
// map is kept whether or not a lens of its name is declared). Only a complete read of
// a confirmed ontology prunes: a draft, or a read that lost a section, could name a
// lens in force as undeclared.
//
// A lens declared after read was taken, and fitted since, is pruned with the rest;
// the next pass fits it again. That race needs an add between the read and the
// delete, and costs one refit.
func (d *Document) pruneUndeclaredLenses(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, tables ...string) ([]string, error) {
	if !read.Confirmed || read.partial {
		return nil, nil
	}
	keep := []string{lensMapRaw}
	for _, l := range read.Lenses {
		keep = append(keep, l.Name)
	}
	ph, args := inPlaceholders(keep)
	gone := map[string]bool{}
	for _, table := range tables {
		res, err := d.query(ctx, key, `SELECT DISTINCT lens FROM `+table+` WHERE lens NOT IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		if len(res.Rows) == 0 {
			continue
		}
		for _, r := range res.Rows {
			gone[asStr(r[0])] = true
		}
		if err := d.exec(ctx, key, `DELETE FROM `+table+` WHERE lens NOT IN (`+ph+`)`, args...); err != nil {
			return nil, err
		}
	}
	if len(gone) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(gone))
	for name := range gone {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// fitLens embeds l's anchors and fits its basis; a non-empty string is why it could
// not (the embedder failed, the dimensions disagree, no direction survives).
func (d *Document) fitLens(ctx context.Context, l memrank.OntologyLens, corpus, exclude [][]float32) (projection.LensBasis, string) {
	if len(corpus) < 2 {
		return projection.LensBasis{}, fmt.Sprintf("the corpus has %d document vectors of the embed model; a lens needs 2", len(corpus))
	}
	anchors, err := d.Embedder.Embed(ctx, l.Anchors)
	if err == nil && len(anchors) != len(l.Anchors) {
		err = fmt.Errorf("the embedder returned %d vectors for %d anchors", len(anchors), len(l.Anchors))
	}
	if err != nil {
		return projection.LensBasis{}, "embedding the anchors: " + err.Error()
	}
	b, err := projection.FitLens(anchors, corpus, exclude)
	switch {
	case errors.Is(err, projection.ErrNoLensDirections):
		return b, "no anchor direction survives the exclusion and the corpus spread"
	case err != nil:
		return b, err.Error()
	}
	return b, ""
}

// loadLensBasis reads lens's latest basis of model, nil when it has none.
func (d *Document) loadLensBasis(ctx context.Context, key sqlmem.ScopeKey, lens, model string) (*storedLensBasis, error) {
	res, err := d.query(ctx, key, `SELECT version, decl_sha256, exclude_sha256, dimension, k, corpus_n, mean, dirs, scale
		FROM lens_basis WHERE lens = ? AND model = ? ORDER BY version DESC LIMIT 1`, lens, model)
	if err != nil || len(res.Rows) == 0 {
		return nil, err
	}
	r := res.Rows[0]
	return &storedLensBasis{version: asInt(r[0]), decl: asStr(r[1]), exclude: asStr(r[2]), dimension: asInt(r[3]), k: asInt(r[4]),
		corpusN: asInt(r[5]), mean: asBytes(r[6]), dirs: asBytes(r[7]), scal: asBytes(r[8])}, nil
}

// saveLensBasis writes row as lens's newest version of model and prunes all but the
// version before it. It reports false, having written nothing, when the version is
// taken or a later one is stored — saveBasis's arbitration, for the same reasons.
func (d *Document) saveLensBasis(ctx context.Context, key sqlmem.ScopeKey, lens, model string, row storedLensBasis) (bool, error) {
	saved := false
	err := d.withSqlTxn(ctx, key, func(txnID string) error {
		res, err := d.queryTxn(ctx, txnID, `SELECT 1 FROM lens_basis WHERE lens = ? AND model = ? AND version > ? LIMIT 1`, lens, model, row.version)
		if err != nil || len(res.Rows) > 0 {
			return err
		}
		ins, err := d.docSQL().ExecTxn(ctx, txnID, d.docSQL().Rebind(`INSERT INTO lens_basis
			(lens, model, version, decl_sha256, exclude_sha256, dimension, k, mean, dirs, scale, corpus_n, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (lens, model, version) DO NOTHING`),
			[]any{lens, model, row.version, row.decl, row.exclude, row.dimension, row.k, row.mean, row.dirs, row.scal,
				row.corpusN, time.Now().UnixNano()}, 0)
		if err != nil || ins.RowsAffected == 0 {
			return err
		}
		saved = true
		return d.execTxn(ctx, txnID, `DELETE FROM lens_basis WHERE lens = ? AND model = ? AND version < ?`, lens, model, row.version-1)
	})
	return saved && err == nil, err
}

// LensBasis is the tenant's latest basis of lens for the current embed model, and
// its version. ok is false when there is none: no embedder, no document tables, or
// the lens was never fitted. Reading never provisions the tables.
func (d *Document) LensBasis(ctx context.Context, lens string) (projection.LensBasis, int, bool, error) {
	model := d.projectionModel()
	if model == "" || d.SqlMem == nil {
		return projection.LensBasis{}, 0, false, nil
	}
	tenant := sqlScopeTenant(ctx)
	key := sqlmem.ScopeKey{Tenant: tenant, Scope: "tenant", ScopeID: tenant}
	if !d.tableHasColumn(ctx, key, "lens_basis", "lens") {
		return projection.LensBasis{}, 0, false, nil
	}
	cur, err := d.loadLensBasis(ctx, key, lens, model)
	if err != nil || cur == nil {
		return projection.LensBasis{}, 0, false, err
	}
	b, err := projection.DecodeLensBasis(cur.dimension, cur.k, cur.mean, cur.dirs, cur.scal)
	if err != nil {
		return projection.LensBasis{}, 0, false, fmt.Errorf("lens_basis %s %s v%d: %w", lens, model, cur.version, err)
	}
	return b, cur.version, true, nil
}

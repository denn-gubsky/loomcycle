package builtin

// document_node_stats_lens.go — node statistics in the scheme's lens (RFC HU P4).
//
// A scheme whose @lens names a subspace lens is compared in that lens: every
// vector its concepts' statistics use — the members' (so the centroid, the
// spread, the exemplars), the siblings' centroids, the misfit, split and assign
// comparisons, the shift series and classify's candidates — is L(v), the lens
// basis applied to the raw annotation vector (projection.LensBasis.Apply). A
// scheme's sibling concepts are of the same scheme, so of the same lens. A scheme
// with no @lens, one naming a raw lens, and every document class are compared raw,
// exactly as before lenses: their rows and inputs hashes do not change.
//
// NO RAW FALLBACK. A scheme whose @lens cannot be used — the lens unknown, out of
// force or retired, the scheme's @lens an issue of its own, or a subspace lens with
// no basis fitted for the embed model — is not computed: its nodes are reported
// with a lens_unavailable reason and left as stored, and the other modes leave the
// scheme out with an issue. Raw numbers under a lens's name would be read as the
// lens's. A full compute fits a missing basis first (document_lens_basis.go), so
// this is a scheme whose lens cannot be fitted, or a pass narrowed to a scheme
// before any full one.
//
// STALENESS. A lensed node's inputs hash adds "lens <name> v<version>" (or
// "lens <name> unavailable"), so a refit — a new basis version — stales the
// scheme's nodes, and the stored row's lens and lens_version columns say what it
// was computed in (staleReason: lens_changed). A raw node hashes no lens line.
//
// Each call resolves each lens once (schemeLenses) and maps each document's vector
// through it at most once (planLens.vector).

import (
	"context"
	"fmt"
	"strings"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/memory/nodestats"
	"github.com/denn-gubsky/loomcycle/internal/projection"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

const (
	// lensUnavailablePrefix starts the reason a node in an unusable lens is not
	// computed; lensChangedPrefix the reason a row computed in another lens (or
	// another basis version of it) is stale.
	lensUnavailablePrefix = "lens_unavailable: "
	lensChangedPrefix     = "lens_changed: "
)

// planLens is one subspace lens as a call compares in it. A nil *planLens is raw
// space: every method treats it so.
type planLens struct {
	name    string
	version int
	basis   projection.LensBasis
	// unavailable says why the lens cannot be used; "" when basis holds it.
	unavailable string
	// vecs caches L(v) by document id; a nil entry is a document whose L(v) is
	// unusable (another dimension, or zero: nothing of it in the lens's span).
	vecs map[string]nodestats.Vector
}

// nodeLens is the lens n is compared in; nil (raw) for a class or a scheme with
// no subspace lens.
func (p *nodeStatsPlan) nodeLens(n statNode) *planLens {
	if n.Kind != nodeKindConcept {
		return nil
	}
	return p.lenses[n.scheme]
}

// schemeLens is the lens scheme's concepts are compared in; nil (raw) when none.
func (p *nodeStatsPlan) schemeLens(scheme string) *planLens {
	return p.lenses[scheme]
}

func (l *planLens) nameOrRaw() string {
	if l == nil {
		return ""
	}
	return l.name
}

func (l *planLens) versionOrZero() int {
	if l == nil {
		return 0
	}
	return l.version
}

// usable reports whether the lens can be compared in (raw always can).
func (l *planLens) usable() bool { return l == nil || l.unavailable == "" }

// hashLine is the line a node's inputs hash adds for its lens; "" for raw space.
func (l *planLens) hashLine() string {
	switch {
	case l == nil:
		return ""
	case l.unavailable != "":
		return "lens " + l.name + " unavailable"
	}
	return fmt.Sprintf("lens %s v%d", l.name, l.version)
}

func (l *planLens) unavailableReason() string {
	return lensUnavailablePrefix + l.name + " (" + l.unavailable + ")"
}

// lensLabel names a lens and version as a reason reads it.
func lensLabel(name string, version int) string {
	if name == "" {
		return "raw space"
	}
	return fmt.Sprintf("lens %s v%d", name, version)
}

// lensChangedReason is a stale row's reason when it was computed in another lens
// or basis version than now.
func lensChangedReason(was string, wasVersion int, now *planLens) string {
	return lensChangedPrefix + "computed in " + lensLabel(was, wasVersion) + ", now " + lensLabel(now.nameOrRaw(), now.versionOrZero())
}

// vector is document id's vector of vecs as this lens compares it: the raw vector
// in raw space, L(v) in a usable lens. ok is false when there is none — no raw
// vector, an unavailable lens (never the raw vector in its place), or an unusable
// L(v).
func (l *planLens) vector(id string, vecs map[string]nodestats.Vector) (nodestats.Vector, bool) {
	v, ok := vecs[id]
	if !ok || l == nil {
		return v, ok
	}
	if l.unavailable != "" {
		return nil, false
	}
	if lv, seen := l.vecs[id]; seen {
		return lv, lv != nil
	}
	lv, ok := l.project(v)
	if l.vecs == nil {
		l.vecs = map[string]nodestats.Vector{}
	}
	if !ok {
		lv = nil
	}
	l.vecs[id] = lv
	return lv, ok
}

// project is L(v), uncached: for a vector that is no document's (a concept's
// definition vector). ok is false in an unavailable lens or for an unusable L(v).
func (l *planLens) project(v nodestats.Vector) (nodestats.Vector, bool) {
	if l == nil {
		return v, len(v) > 0
	}
	if l.unavailable != "" {
		return nil, false
	}
	out, err := l.basis.Apply(v)
	if err != nil {
		return nil, false
	}
	for _, x := range out {
		if x != 0 {
			return nodestats.Vector(out), true
		}
	}
	// Nothing of v lies in the lens's span: the lens cannot tell it from the
	// corpus mean, and a zero vector has no direction to compare.
	return nil, false
}

// lensIssues is one issue per scheme of the plan (only scheme's, when set) whose
// lens is unavailable, in scheme order: the modes that leave such a scheme out
// say so.
func (p *nodeStatsPlan) lensIssues(read OntologyRead, scheme string) []string {
	var out []string
	for _, s := range read.Schemes {
		if scheme != "" && s.Name != scheme {
			continue
		}
		if l := p.lenses[s.Name]; !l.usable() {
			out = append(out, fmt.Sprintf("the concepts of %s were not compared: %s", s.Name, l.unavailableReason()))
		}
	}
	return out
}

// schemeLenses resolves the lens of every scheme of read that names one, each lens
// once: the scheme's entry is a usable lens with its current basis of model, or an
// unavailable one with why. A scheme with no @lens, or naming a raw lens, has no
// entry. Nil where the vector stage does not run (model "") or the ontology is not
// confirmed: nothing is compared there. Only a store fault is an error.
func (d *Document) schemeLenses(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, model string) (map[string]*planLens, error) {
	if model == "" || !read.Confirmed {
		return nil, nil
	}
	var out map[string]*planLens
	byName := map[string]*planLens{}
	put := func(scheme string, l *planLens) {
		if out == nil {
			out = map[string]*planLens{}
		}
		out[scheme] = l
	}
	for _, s := range read.Schemes {
		if s.Lens == "" {
			continue
		}
		// A failed @lens is a scheme issue (memrank.CheckLensReferences); one of them,
		// excluding the scheme itself, is the scheme's own, so it is not cached by name.
		if why := schemeLensIssue(s); why != "" {
			put(s.Name, &planLens{name: s.Lens, unavailable: why})
			continue
		}
		l, ok := byName[s.Lens]
		if !ok {
			var err error
			if l, err = d.resolveLens(ctx, key, read, s.Lens, model); err != nil {
				return nil, err
			}
			byName[s.Lens] = l
		}
		if l != nil {
			put(s.Name, l)
		}
	}
	return out, nil
}

// schemeLensIssue is the scheme's issue with its @lens, "" when it has none.
func schemeLensIssue(s memrank.OntologyScheme) string {
	for _, is := range s.Issues {
		if strings.HasPrefix(is, "@lens ") {
			return is
		}
	}
	return ""
}

// resolveLens is the lens named name: nil for a raw lens, else its basis of model
// or why it has none.
func (d *Document) resolveLens(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, name, model string) (*planLens, error) {
	var lens *memrank.OntologyLens
	for i := range read.Lenses {
		if read.Lenses[i].Name == name {
			lens = &read.Lenses[i] // the first of the name, as the reader resolves it
			break
		}
	}
	out := &planLens{name: name}
	switch {
	case lens == nil:
		out.unavailable = "no lens of the Lenses section is named so"
	case lens.EntryStatus != "":
		out.unavailable = "the lens is retired"
	case !lens.InForce:
		out.unavailable = "the lens is not in force"
	case lens.Kind == memrank.LensKindRaw:
		return nil, nil
	case lens.Kind == memrank.LensKindAspect:
		// RFC HU P7: an aspect lens's vectors are the embedded answers to its question,
		// and nothing writes them yet. Refused, never compared raw instead.
		out.unavailable = "the aspect lens has no aspect briefs yet"
	case lens.Kind != memrank.LensKindSubspace:
		out.unavailable = "the lens's kind " + lens.Kind + " is not one node_stats compares in"
	}
	if out.unavailable != "" {
		return out, nil
	}
	cur, err := d.loadLensBasis(ctx, key, name, model)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		out.unavailable = "no basis is fitted for the embed model yet; a node_stats compute without scheme fits it"
		return out, nil
	}
	b, err := projection.DecodeLensBasis(cur.dimension, cur.k, cur.mean, cur.dirs, cur.scal)
	if err != nil {
		out.unavailable = fmt.Sprintf("its stored basis v%d cannot be read: %v", cur.version, err)
		return out, nil
	}
	out.version, out.basis = cur.version, b
	return out, nil
}

// migrateNodeStatsLens adds node_stats.lens and lens_version to a table made before
// lenses: every existing row was computed raw, which NULL says.
func (d *Document) migrateNodeStatsLens(ctx context.Context, key sqlmem.ScopeKey) error {
	if !d.tableHasColumn(ctx, key, "node_stats", "lens") {
		if err := d.exec(ctx, key, `ALTER TABLE node_stats ADD COLUMN lens TEXT`); err != nil {
			return err
		}
	}
	if !d.tableHasColumn(ctx, key, "node_stats", "lens_version") {
		return d.exec(ctx, key, `ALTER TABLE node_stats ADD COLUMN lens_version INTEGER`)
	}
	return nil
}

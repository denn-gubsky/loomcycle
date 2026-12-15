package builtin

// document_scheme_draft_link.go — a whole-scheme proposal's link back to the op=cluster
// draft it was drawn from (RFC HU P6, PR3).
//
// THE LINK. header.lens names the lens the draft was clustered in, header.draft the
// draft's path under /taxonomies/.drafts, and each concept's cluster the draft cluster
// chunk it was drawn from. memrank's Check holds the link's shape (a cluster needs a
// draft, a draft needs a cluster, one concept per cluster, @origin generated); this file
// holds what only the store can answer, both when the proposal is filed and again when
// an operator accepts it: the draft is a live document named under the drafts folder,
// each cluster is a live chunk of it with a taxonomy_draft_clusters row, and the lens is
// the draft's own and a lens in force. Only the rows' existence is checked, never their
// members: what PR4's placement job reads from them is its own to check.
//
// WHERE AN ACCEPT KEEPS IT. In the accepted chunks' FIELDS, not as directives: the
// scheme entry gets draft_link {path, document_id} and each concept draft_cluster
// <chunk id>. A new @draft or @cluster directive would join knownDirectives, and the
// Instances section reads every known directive name as no relation kind (as @lens
// took "lens" from it); fields are inert to the ontology reader, survive an edit of the
// entry's body, and are where the proposal's own data already travelled. The document
// id is kept beside the path because a Path name can be re-pointed at another document.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

const (
	// schemeDraftLinkField is the accepted scheme entry's link to its draft.
	schemeDraftLinkField = "draft_link"
	// conceptDraftClusterField is an accepted concept's draft cluster chunk id.
	conceptDraftClusterField = "draft_cluster"
)

// schemeDraftLink is what an accept keeps on the scheme entry (schemeDraftLinkField).
type schemeDraftLink struct {
	Path       string `json:"path"`
	DocumentID string `json:"document_id"`
}

// draftLinkRefusal is a draft link the store refuses: what is wrong, and the fix.
type draftLinkRefusal struct{ msg, fix string }

func (r *draftLinkRefusal) Error() string { return r.msg }

// checkSchemeDraftLink checks p's lens and draft link against the ontology read and the
// store. It answers the resolved link (nil when p names no draft), or a refusal, or a
// store fault. p has passed Check.
func (d *Document) checkSchemeDraftLink(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead,
	p memrank.SchemeProposal) (*schemeDraftLink, *draftLinkRefusal, error) {
	h := p.Header
	if h.Lens != "" {
		if why := lensNotInForce(read, h.Lens); why != "" {
			return nil, &draftLinkRefusal{"header.lens " + strconv.Quote(h.Lens) + " " + why,
				"Name a lens describe_ontology lists in force, or omit header.lens."}, nil
		}
	}
	if h.Draft == "" {
		return nil, nil, nil
	}
	fixDraft := "Pass header.draft as the path op=cluster answered (path ls " + clusterDraftsPath + " lists the drafts)."
	canonical, err := normalizePath(h.Draft)
	parent, name, _ := splitPath(canonical)
	if err != nil || name == "" || parent != dirPrefix(clusterDraftsPath) {
		return nil, &draftLinkRefusal{"header.draft " + strconv.Quote(h.Draft) + " is not a draft's path: a draft is named directly under " +
			clusterDraftsPath, fixDraft}, nil
	}
	row, err := d.Store.DirentGet(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), parent, name)
	var nf *store.ErrNotFound
	if err != nil && !asNotFound(err, &nf) {
		return nil, nil, err
	}
	var ref struct {
		DocumentID string `json:"document_id"`
	}
	if err == nil && row.Kind == "document" {
		_ = json.Unmarshal(row.ResourceRef, &ref)
	}
	if ref.DocumentID == "" {
		return nil, &draftLinkRefusal{"header.draft: no draft at " + canonical, fixDraft}, nil
	}
	// The draft's live clusters: a row whose chunk was deleted, or whose document was,
	// is no cluster of it.
	res, err := d.query(ctx, key, `SELECT t.chunk_id, t.lens FROM taxonomy_draft_clusters t
		JOIN chunks c ON c.id = t.chunk_id AND c.deleted_at IS NULL AND c.document_id = t.document_id
		JOIN documents doc ON doc.id = t.document_id AND doc.deleted_at IS NULL
		WHERE t.document_id = ?`, ref.DocumentID)
	if err != nil {
		return nil, nil, err
	}
	if res.Truncated {
		return nil, nil, fmt.Errorf("the clusters of %s were cut short", canonical)
	}
	if len(res.Rows) == 0 {
		return nil, &draftLinkRefusal{"header.draft: " + canonical + " holds no clusters; it is no draft op=cluster wrote, or it was deleted",
			fixDraft}, nil
	}
	clusters := make(map[string]bool, len(res.Rows))
	draftLens := ""
	for _, r := range res.Rows {
		clusters[asStr(r[0])] = true
		draftLens = asStr(r[1]) // one op=cluster call writes every row with its one lens
	}
	if h.Lens != draftLens {
		return nil, &draftLinkRefusal{fmt.Sprintf("header.lens %s is not the lens %s the draft %s was clustered in",
			strconv.Quote(h.Lens), strconv.Quote(draftLens), canonical), "Pass header.lens " + strconv.Quote(draftLens) + "."}, nil
	}
	var bad *draftLinkRefusal
	var walk func(cs []memrank.ProposedConcept)
	walk = func(cs []memrank.ProposedConcept) {
		for _, c := range cs {
			if bad != nil {
				return
			}
			if c.Cluster != "" && !clusters[c.Cluster] {
				bad = &draftLinkRefusal{fmt.Sprintf("concept %s: cluster %s is not a cluster of the draft %s",
					strconv.Quote(c.Name), c.Cluster, canonical), "Pass the cluster's chunk_id from op=cluster's answer, or drop it."}
				return
			}
			walk(c.Children)
		}
	}
	walk(p.Concepts)
	if bad != nil {
		return nil, bad, nil
	}
	return &schemeDraftLink{Path: canonical, DocumentID: ref.DocumentID}, nil, nil
}

// lensNotInForce is why name names no lens in force, "" when it does: the first lens of
// the name (a later one is out of force), live and with no issue.
func lensNotInForce(read OntologyRead, name string) string {
	for _, l := range read.Lenses {
		if l.Name != name {
			continue
		}
		switch {
		case l.EntryStatus != "":
			return "names a retired lens"
		case !l.InForce:
			return "names a lens that is not in force"
		}
		return ""
	}
	return "is not a lens of the Lenses section"
}

// withField is fields with key set to v, every other key kept.
func withField(fields json.RawMessage, key string, v any) json.RawMessage {
	m := map[string]json.RawMessage{}
	if len(fields) > 0 {
		_ = json.Unmarshal(fields, &m)
	}
	m[key], _ = json.Marshal(v)
	out, _ := json.Marshal(m)
	return out
}
